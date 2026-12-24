package sync

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// entriesAtDestination lists every file and directory under the destination
// root.
func (f *nativeContentFixture) entriesAtDestination(t *testing.T) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(f.dst, func(p string, _ fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil && p != f.dst {
			out = append(out, strings.TrimPrefix(p, f.dst+string(filepath.Separator)))
		}
		return err
	})
	if err != nil {
		t.Fatalf("walk destination: %v", err)
	}
	return out
}

// TestPushRefusesWipedRootWithUploadRecords: a root wiped without a
// `squirrel destination reset` and re-marked looks like a fresh start, but
// the upload records still claim its content. Starting over would skip
// every recorded object, write a segment mapping paths onto bytes that are
// gone, and close the run as success, so the push refuses instead. A reset
// clears the records and lifts the refusal.
func TestPushRefusesWipedRootWithUploadRecords(t *testing.T) {
	for _, threshold := range []string{"1B", "1MiB"} {
		t.Run(threshold, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, threshold)
			f.write(t, "a.txt", "alpha")
			f.index(t)
			f.mustPush(t)

			if err := os.RemoveAll(f.dst); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(f.atDestination("pics"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := volmark.Write(f.atDestination("pics"), volmark.Marker{Volume: "pics"}); err != nil {
				t.Fatal(err)
			}
			markersOnly := f.entriesAtDestination(t)

			rep, err := f.push(t, Options{})
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "destination reset") {
				t.Fatalf("push to a wiped root: err = %v, want a refusal naming `destination reset`", err)
			}
			if rep.Status != store.RunStatusRefused {
				t.Fatalf("Status = %q, want refused", rep.Status)
			}
			if after := f.entriesAtDestination(t); !slices.Equal(after, markersOnly) {
				t.Fatalf("the refused push wrote to the root: %v, want only the markers %v", after, markersOnly)
			}

			if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
				t.Fatalf("ResetDestination: %v", err)
			}
			if rep := f.mustPush(t); rep.Transfer.Transferred == 0 && threshold == "1B" {
				t.Fatalf("push after reset transferred nothing: %+v", rep.Transfer)
			}
		})
	}
}

// twoVolumes is the volumes "pics" and "docs" on one destination, "one", of
// the given layout. Each volume holds two files too large to share a pack.
type twoVolumes struct {
	store *store.Store
	dest  *config.Destination
	vols  map[string]*config.Volume
	files map[string]map[string]string
}

func setupTwoVolumes(t *testing.T, layout string) twoVolumes {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "one")
	body := fmt.Sprintf("[destinations.one]\ntype = \"local\"\nroot = %q\nlayout = %q\n", root, layout)
	if layout == config.LayoutPacked {
		body += "pack_threshold = \"1MiB\"\npack_size = \"64KiB\"\n"
	}
	names := []string{"pics", "docs"}
	for _, name := range names {
		src := filepath.Join(dir, "src-"+name)
		if err := os.Mkdir(src, 0o755); err != nil {
			t.Fatal(err)
		}
		body += fmt.Sprintf("\n[volumes.%s]\npath = %q\nsync_to = [\"one\"]\n", name, src)
	}
	cfg := loadTestConfig(t, filepath.Join(dir, "config.toml"), body)
	s, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	v := twoVolumes{store: s, dest: cfg.Destinations["one"], vols: cfg.Volumes, files: map[string]map[string]string{}}
	for i, name := range names {
		v.files[name] = map[string]string{"a.bin": incompressible(int64(2*i + 1)), "b.bin": incompressible(int64(2*i + 2))}
		for rel, content := range v.files[name] {
			if err := os.WriteFile(filepath.Join(v.vols[name].Path, rel), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := index.Index(context.Background(), s, v.vols[name].Path, index.Options{Name: name}); err != nil {
			t.Fatalf("index %s: %v", name, err)
		}
	}
	return v
}

// incompressible is 200 KiB zstd can't shrink, the same for the same seed.
func incompressible(seed int64) string {
	var key [32]byte
	binary.LittleEndian.PutUint64(key[:], uint64(seed))
	out := make([]byte, 200<<10)
	_, _ = rand.NewChaCha8(key).Read(out)
	return string(out)
}

// push runs one --init push of volume through wrap's transport, nil for
// none.
func (v twoVolumes) push(t *testing.T, volume string, wrap func(transport) transport) (Report, error) {
	t.Helper()
	h, err := HandlerFor(v.store, nil, Pair{Volume: v.vols[volume], Destination: v.dest})
	if err != nil {
		t.Fatalf("HandlerFor: %v", err)
	}
	var root *destinationRoot
	switch h := h.(type) {
	case *packedHandler:
		root = h.art.destinationRoot
	case *mirrorHandler:
		root = h.destinationRoot
	}
	if wrap != nil {
		root.openTransport = func(ctx context.Context, d *config.Destination) (transport, error) {
			raw, err := openDestinationTransport(ctx, d)
			if err != nil {
				return nil, err
			}
			return wrap(raw), nil
		}
	}
	return h.Push(context.Background(), Options{Init: true})
}

func (v twoVolumes) mustPush(t *testing.T, volume string) Report {
	t.Helper()
	rep, err := v.push(t, volume, nil)
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("sync %s: status=%q err=%v warnings=%v", volume, rep.Status, err, rep.Warnings)
	}
	return rep
}

func (v twoVolumes) resetAndWipe(t *testing.T) {
	t.Helper()
	if _, _, err := v.store.ResetDestination(context.Background(), "one"); err != nil {
		t.Fatalf("ResetDestination: %v", err)
	}
	if err := os.RemoveAll(v.dest.Root); err != nil {
		t.Fatal(err)
	}
}

func (v twoVolumes) requireRestore(t *testing.T, volume string) {
	t.Helper()
	target := t.TempDir()
	rep, err := Restore(context.Background(), v.store, v.vols[volume], v.dest, RestoreOptions{ToPath: target})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("restore %s: status=%q err=%v failed=%+v", volume, rep.Status, err, rep.Transfer.FailedFiles)
	}
	for rel, content := range v.files[volume] {
		if mustReadRestored(t, target, rel) != content {
			t.Fatalf("restore %s: %s differs", volume, rel)
		}
	}
}

// dyingAtSecondArtifact is a transport whose process dies with one file or
// pack landed.
func dyingAtSecondArtifact(tr transport) transport {
	landed := 0
	return &faultTransport{transport: tr, mode: crashBefore, crashAt: func(c transportCall) bool {
		if c.op != "rename" || path.Base(c.to) == volmark.MarkerName {
			return false
		}
		landed++
		return landed == 2
	}}
}

// TestPushAfterAResetOntoAWipedRoot: every volume of a reset destination
// whose root was wiped syncs again, in either order and also when its first
// push dies midway, naming every file in its segment and restoring it.
func TestPushAfterAResetOntoAWipedRoot(t *testing.T) {
	for _, layout := range []string{config.LayoutMirror, config.LayoutPacked} {
		for _, order := range [][]string{{"pics", "docs"}, {"docs", "pics"}} {
			for _, dies := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s first/dies=%t", layout, order[0], dies), func(t *testing.T) {
					v := setupTwoVolumes(t, layout)
					v.mustPush(t, "pics")
					v.mustPush(t, "docs")
					v.resetAndWipe(t)
					for _, volume := range order {
						if dies {
							if rep, err := v.push(t, volume, dyingAtSecondArtifact); err == nil || rep.Status != store.RunStatusFailed {
								t.Fatalf("dying push of %s: status=%q err=%v, want a failure", volume, rep.Status, err)
							}
						}
						rep := v.mustPush(t, volume)
						v.requireSegmentNames(t, volume, rep.RunID, len(v.files[volume]))
					}
					for _, volume := range order {
						v.requireRestore(t, volume)
					}
				})
			}
		}
	}
}

func (v twoVolumes) requireSegmentNames(t *testing.T, volume string, runID int64, files int) {
	t.Helper()
	name := filepath.Join(v.dest.Root, volume, IndexDirName, fmt.Sprintf("run-%d", runID))
	if v.dest.Layout == config.LayoutPacked {
		name = filepath.Join(v.dest.Root, volume, ManifestDirName, fmt.Sprintf("run-%d", runID))
	}
	if got := readJSONLines[ManifestEntry](t, name); len(got) != files {
		t.Fatalf("segment of run %d names %d files, want all %d", runID, len(got), files)
	}
}

// TestPushRefusesARootWipedSinceTheLastReset: a reset explains the missing
// landing evidence of the runs before it alone.
func TestPushRefusesARootWipedSinceTheLastReset(t *testing.T) {
	for _, layout := range []string{config.LayoutMirror, config.LayoutPacked} {
		t.Run(layout, func(t *testing.T) {
			v := setupTwoVolumes(t, layout)
			v.mustPush(t, "pics")
			v.resetAndWipe(t)
			v.mustPush(t, "pics")
			if err := os.RemoveAll(v.dest.Root); err != nil {
				t.Fatal(err)
			}
			if rep, err := v.push(t, "pics", nil); !errors.Is(err, ErrRefused) || rep.Status != store.RunStatusRefused {
				t.Fatalf("push to a root wiped after the reset: status=%q err=%v, want a refusal", rep.Status, err)
			}
		})
	}
}
