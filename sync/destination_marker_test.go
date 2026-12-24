package sync

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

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
