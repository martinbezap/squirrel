package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// TestMarkerMismatchAlwaysRefuses: a marker naming a different volume is
// refused with or without --init, and is never overwritten — the marker is
// the only trail distinguishing the two volumes.
func TestMarkerMismatchAlwaysRefuses(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, b, "8B")
			marker := f.atDestination("pics", volmark.MarkerName)
			if err := volmark.Write(f.atDestination("pics"), volmark.Marker{Volume: "other"}); err != nil {
				t.Fatal(err)
			}
			f.write(t, "a.txt", "alpha")
			f.index(t)
			for _, init := range []bool{false, true} {
				_, err := f.push(t, Options{Init: init})
				if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), `names volume "other"`) {
					t.Fatalf("init=%v: push = %v, want a mismatch refusal", init, err)
				}
			}
			data, err := os.ReadFile(marker)
			if err != nil {
				t.Fatal(err)
			}
			if m, _ := volmark.Parse(data); m.Volume != "other" {
				t.Fatalf("mismatched marker was overwritten: now names %q", m.Volume)
			}
			f.wantRefusedRuns(t, 2)
		})
	}
}

// TestMarkerReadErrorRefusesWithoutWriting: a marker read that fails for any
// reason but absence refuses the push even under --init, so a reachability
// blip is never taken for a fresh root.
func TestMarkerReadErrorRefusesWithoutWriting(t *testing.T) {
	for _, present := range []bool{true, false} {
		name := "marker present"
		if !present {
			name = "marker absent"
		}
		t.Run(name, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, "8B")
			marker := f.atDestination("pics", volmark.MarkerName)
			if !present {
				if err := os.Remove(marker); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := os.ReadFile(marker)
			f.write(t, "a.txt", "alpha")
			f.index(t)

			_, err := f.pushViaWith(t, Options{Init: true}, func(tr transport) transport {
				return refusingTransport{transport: tr, refuse: func(op, name string) bool {
					return op == "get" && strings.HasSuffix(name, volmark.MarkerName)
				}}
			})
			if !errors.Is(err, errRefusedCall) || strings.Contains(err.Error(), "--init") {
				t.Fatalf("push = %v, want the read failure", err)
			}
			after, err := os.ReadFile(marker)
			if present && (err != nil || string(after) != string(before)) {
				t.Fatalf("marker = %q, %v; want it unchanged", after, err)
			}
			if !present && !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("a failed read bootstrapped a marker: %v", err)
			}
			if _, err := os.Stat(f.objectPath("alpha")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("the refused push wrote content: %v", err)
			}
		})
	}
}

// nodeMarker is the pics marker on the destination as node would have
// written it.
func (f *nativeContentFixture) nodeMarker(t *testing.T, node string) {
	t.Helper()
	if err := volmark.Write(f.atDestination("pics"), volmark.Marker{Volume: "pics", Node: node}); err != nil {
		t.Fatal(err)
	}
}

// TestPackedPushRefusesAnotherNodesVolume: one node pushes a volume to a
// packed destination, with or without --init, and the refusal names both
// nodes and the way out. Restore and verify go on.
func TestPackedPushRefusesAnotherNodesVolume(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, b, "8B")
			f.write(t, "a.txt", "alpha")
			f.index(t)
			f.mustPush(t)
			f.nodeMarker(t, "other-node")
			if rep, err := f.restore(t, RestoreOptions{ToPath: t.TempDir()}); err != nil || rep.Status != store.RunStatusSuccess {
				t.Fatalf("restore: status=%q err=%v", rep.Status, err)
			}
			if _, err := VerifyRemote(context.Background(), f.store, f.pair.Destination); err != nil {
				t.Fatalf("verify: %v", err)
			}

			f.write(t, "b.txt", "beta")
			f.index(t)
			self, err := f.store.GetSelfNode(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			before := f.entriesAtDestination(t)

			for _, init := range []bool{false, true} {
				rep, err := f.push(t, Options{Init: init})
				if !errors.Is(err, ErrRefused) || rep.Status != store.RunStatusRefused {
					t.Fatalf("init=%v: push = status=%q err=%v, want a refusal", init, rep.Status, err)
				}
				if run, err := f.store.GetRun(context.Background(), rep.RunID); err != nil || run.Status != store.RunStatusRefused {
					t.Fatalf("init=%v: recorded run = %+v, %v; want it refused", init, run, err)
				}
				for _, part := range []string{`node "other-node"`, fmt.Sprintf("node %q", self.Name), "squirrel restore --whole-computer --from vault", "index snapshot", "root of its own"} {
					if !strings.Contains(err.Error(), part) {
						t.Fatalf("refusal = %q, want it to hold %q", err, part)
					}
				}
			}
			if after := f.entriesAtDestination(t); !slices.Equal(after, before) {
				t.Fatalf("the refused push changed the root: %v, was %v", after, before)
			}
		})
	}
}

// TestPushPassesAMarkerItsNodeMayWrite: a packed push passes its own node's
// marker and one that names no node, and a mirror checks none.
func TestPushPassesAMarkerItsNodeMayWrite(t *testing.T) {
	packed := setupNativeContentFixture(t, localContent, "8B")
	self, err := packed.store.GetSelfNode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for i, node := range []string{self.Name, ""} {
		packed.nodeMarker(t, node)
		packed.write(t, "a.txt", strings.Repeat("a", i+1))
		packed.index(t)
		packed.mustPush(t)
	}

	mirror := setupMirrorFixture(t)
	if err := volmark.Write(filepath.Join(mirror.dst, "pics"), volmark.Marker{Volume: "pics", Node: "other-node"}); err != nil {
		t.Fatal(err)
	}
	mirror.write(t, "a.txt", "alpha")
	mirror.index(t)
	mirror.mustPush(t)
}
