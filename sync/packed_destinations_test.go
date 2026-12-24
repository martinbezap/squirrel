package sync

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// packedDestinations is volume "pics" pushed to several destinations on local
// disk, each with its own root: packed with its own pack_threshold, or
// content-addressed where the threshold is empty.
type packedDestinations struct {
	*nativeContentFixture
	cfg   *config.Config
	roots map[string]string
}

func setupPackedDestinations(t *testing.T, thresholds map[string]string) packedDestinations {
	t.Helper()
	dir := t.TempDir()
	p := packedDestinations{
		nativeContentFixture: &nativeContentFixture{src: filepath.Join(dir, "src")},
		roots:                map[string]string{},
	}
	if err := os.Mkdir(p.src, 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("[volumes.pics]\npath = %q\nsync_to = [", p.src)
	for name := range thresholds {
		body += fmt.Sprintf("%q,", name)
	}
	body += "]\n"
	for name, threshold := range thresholds {
		p.roots[name] = filepath.Join(dir, name)
		if err := os.Mkdir(p.roots[name], 0o755); err != nil {
			t.Fatal(err)
		}
		layout := fmt.Sprintf("layout = \"packed\"\npack_threshold = %q", threshold)
		if threshold == "" {
			layout = "layout = \"content-addressed\""
		}
		body += fmt.Sprintf("\n[destinations.%s]\ntype = \"local\"\nroot = %q\n%s\n", name, p.roots[name], layout)
	}
	p.cfg = loadTestConfig(t, filepath.Join(dir, "config.toml"), body)
	s, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	p.store = s
	return p
}

func loadTestConfig(t *testing.T, path, body string) *config.Config {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func (p packedDestinations) syncTo(t *testing.T, destination string) Report {
	t.Helper()
	return p.push(t, p.cfg.Volumes["pics"], destination, Options{Init: true})
}

func (p packedDestinations) push(t *testing.T, volume *config.Volume, destination string, opts Options) Report {
	t.Helper()
	pair := Pair{Volume: volume, Destination: p.cfg.Destinations[destination]}
	rep, err := RunPair(context.Background(), p.store, Tools{}, pair, opts)
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("sync %s to %s: status=%q err=%v warnings=%v", volume.Name, destination, rep.Status, err, rep.Warnings)
	}
	return rep
}

// requireSent checks what a sync sent: the files its run counts as changed,
// which decide whether the run history folds it away as a no-op.
func (p packedDestinations) requireSent(t *testing.T, rep Report, changed int64) {
	t.Helper()
	run, err := p.store.GetRun(context.Background(), rep.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if run.ChangedCount.Int64 != changed || run.NoOp() != (changed == 0) {
		t.Fatalf("run %d: changed=%d noop=%v, want changed=%d", run.ID, run.ChangedCount.Int64, run.NoOp(), changed)
	}
}

// requireVector checks that the durability vector of "pics" on destination
// has advanced.
func (p packedDestinations) requireVector(t *testing.T, destination string) {
	t.Helper()
	ctx := context.Background()
	vol, err := p.store.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	vector, err := p.store.ListDestinationRunIDs(ctx, vol.ID, destination)
	if err != nil || len(vector) == 0 {
		t.Fatalf("durability vector of %s = %v, %v; want it advanced", destination, vector, err)
	}
}

// recordedState counts what the index records about destination "one".
func (p packedDestinations) recordedState(t *testing.T) store.DestinationResetCounts {
	t.Helper()
	counts, err := p.store.CountDestinationRecordedState(context.Background(), "one")
	if err != nil {
		t.Fatalf("CountDestinationRecordedState: %v", err)
	}
	return counts
}

func (p packedDestinations) rootFiles(t *testing.T, destination string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(p.roots[destination], func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// requireRestore restores "pics" from destination into an empty directory and
// compares every wanted file's bytes.
func (p packedDestinations) requireRestore(t *testing.T, destination string, want map[string]string) {
	t.Helper()
	target := t.TempDir()
	rep, err := Restore(context.Background(), p.store, nil, p.cfg.Volumes["pics"], p.cfg.Destinations[destination], RestoreOptions{ToPath: target})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("restore from %s: status=%q err=%v failed=%+v", destination, rep.Status, err, rep.Transfer.FailedFiles)
	}
	for name, content := range want {
		if got := mustReadRestored(t, target, name); got != content {
			t.Fatalf("restore from %s: %s = %q, want %q", destination, name, got, content)
		}
	}
}

func (p packedDestinations) writeAndIndex(t *testing.T, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p.write(t, name, content)
	}
	p.index(t)
}

// replaceRootWithEmpty swaps the destination's root for a new, empty one.
func (p packedDestinations) replaceRootWithEmpty(t *testing.T, destination string) {
	t.Helper()
	if err := os.RemoveAll(p.roots[destination]); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p.roots[destination], 0o755); err != nil {
		t.Fatal(err)
	}
}

func (p packedDestinations) reset(t *testing.T, destination string) {
	t.Helper()
	if _, _, err := p.store.ResetDestination(context.Background(), destination); err != nil {
		t.Fatalf("ResetDestination %s: %v", destination, err)
	}
}

var smallFiles = map[string]string{"a.txt": "alpha", "dir/b.txt": "beta"}

// TestPackedTwoDestinations: each packed destination receives its own copy of
// every small file, restores on its own, and is sent nothing a second time.
func TestPackedTwoDestinations(t *testing.T) {
	p := setupPackedDestinations(t, map[string]string{"one": "1MiB", "two": "1MiB"})
	p.writeAndIndex(t, smallFiles)
	p.syncTo(t, "one")
	p.syncTo(t, "two")
	for _, destination := range []string{"one", "two"} {
		p.requireRestore(t, destination, smallFiles)
		if rep := p.syncTo(t, destination); rep.Transfer.Transferred != 0 {
			t.Fatalf("second sync to %s transferred %d, want 0", destination, rep.Transfer.Transferred)
		}
	}
}

// TestPackedResetOntoEmptyRoot: a reset destination restores from a root that
// still holds its data, and after the root was replaced by an empty one, the
// next sync sends every small file again.
func TestPackedResetOntoEmptyRoot(t *testing.T) {
	p := setupPackedDestinations(t, map[string]string{"one": "1MiB"})
	p.writeAndIndex(t, smallFiles)
	p.syncTo(t, "one")
	p.reset(t, "one")
	p.requireRestore(t, "one", smallFiles)
	p.replaceRootWithEmpty(t, "one")
	p.reset(t, "one")
	p.syncTo(t, "one")
	p.requireRestore(t, "one", smallFiles)
}

// TestPackedDestinationsWithDifferentPacks: the volume changes between the
// syncs, so the destinations bundle their content differently. Each restores
// the present files, also after its upload records were reset.
func TestPackedDestinationsWithDifferentPacks(t *testing.T) {
	p := setupPackedDestinations(t, map[string]string{"one": "1MiB", "two": "1MiB"})
	p.writeAndIndex(t, map[string]string{"gone.txt": "gone", "kept.txt": "kept"})
	p.syncTo(t, "one")
	if err := os.Remove(filepath.Join(p.src, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	p.writeAndIndex(t, map[string]string{"added.txt": "added"})
	p.syncTo(t, "two")
	p.syncTo(t, "one")

	present := map[string]string{"kept.txt": "kept", "added.txt": "added"}
	for _, destination := range []string{"one", "two"} {
		p.requireRestore(t, destination, present)
	}
	for _, destination := range []string{"one", "two"} {
		p.reset(t, destination)
		p.requireRestore(t, destination, present)
	}
}

// TestPackedThresholdPerDestination: content that is an object on one
// destination and a pack member on the other restores from both.
func TestPackedThresholdPerDestination(t *testing.T) {
	p := setupPackedDestinations(t, map[string]string{"objects": "1B", "packs": "1MiB"})
	p.writeAndIndex(t, smallFiles)
	p.syncTo(t, "objects")
	p.syncTo(t, "packs")
	for _, destination := range []string{"objects", "packs"} {
		p.requireRestore(t, destination, smallFiles)
	}
}

// TestPackedRaisedThresholdKeepsObjects: content that landed as an object
// stays one after pack_threshold is raised above its size.
func TestPackedRaisedThresholdKeepsObjects(t *testing.T) {
	p := setupPackedDestinations(t, map[string]string{"one": "1B"})
	p.writeAndIndex(t, map[string]string{"a.txt": "alpha"})
	p.syncTo(t, "one")
	p.cfg.Destinations["one"].PackThreshold = 1 << 20
	p.writeAndIndex(t, map[string]string{"copy.txt": "alpha"})
	if rep := p.syncTo(t, "one"); rep.Transfer.Transferred != 0 || rep.Transfer.Checked != 1 {
		t.Fatalf("sync after raising pack_threshold: transferred=%d checked=%d, want 0/1", rep.Transfer.Transferred, rep.Transfer.Checked)
	}
	p.requireRestore(t, "one", map[string]string{"a.txt": "alpha", "copy.txt": "alpha"})
}

// TestPackedRecordedPackBeatsNewerPack: a restore reads the pack recorded on
// its destination, also after another destination bundled the same content
// into a newer pack.
func TestPackedRecordedPackBeatsNewerPack(t *testing.T) {
	p := setupPackedDestinations(t, map[string]string{"one": "1MiB", "two": "1MiB"})
	p.writeAndIndex(t, smallFiles)
	p.syncTo(t, "one")
	p.syncTo(t, "two")
	p.writeAndIndex(t, map[string]string{"added.txt": "added"})
	p.replaceRootWithEmpty(t, "one")
	p.reset(t, "one")
	p.syncTo(t, "one")
	p.syncTo(t, "two")
	p.requireRestore(t, "two", smallFiles)
}

// TestRestoreAfterResetIgnoresAnotherDestinationsPacks: a reset destination
// that stores every content as an object restores those objects while
// another destination holds the same content in a pack.
func TestRestoreAfterResetIgnoresAnotherDestinationsPacks(t *testing.T) {
	p := setupPackedDestinations(t, map[string]string{"objects": "1B", "packs": "1MiB"})
	p.writeAndIndex(t, smallFiles)
	p.syncTo(t, "objects")
	p.syncTo(t, "packs")
	p.reset(t, "objects")
	p.requireRestore(t, "objects", smallFiles)
}

// largeAndSmallFiles lands as one object and one pack on a destination with
// a pack_threshold of 16B.
var largeAndSmallFiles = map[string]string{
	"big.bin":   strings.Repeat("B", 64),
	"a.txt":     "alpha",
	"dir/b.txt": "beta",
}

// TestPackedSendsWhatTheDestinationLacks: the last successful sync covers
// files the destination neither holds nor has a record of, and the volume
// is unchanged. The next sync sends them.
func TestPackedSendsWhatTheDestinationLacks(t *testing.T) {
	p := setupPackedDestinations(t, map[string]string{"one": "16B"})
	p.writeAndIndex(t, largeAndSmallFiles)
	p.syncTo(t, "one")
	p.reset(t, "one")
	for _, file := range p.rootFiles(t, "one") {
		dir := filepath.Base(filepath.Dir(file))
		if dir == ObjectsDirName || dir == PacksDirName && !strings.HasPrefix(filepath.Base(file), packMapPrefix) {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
		}
	}

	p.requireSent(t, p.syncTo(t, "one"), 3)
	p.requireRestore(t, "one", largeAndSmallFiles)
	p.requireVector(t, "one")

	rep := p.syncTo(t, "one")
	if rep.Transfer.Transferred != 0 {
		t.Fatalf("third sync transferred %d, want 0", rep.Transfer.Transferred)
	}
	p.requireSent(t, rep, 0)
}

// TestPackedResetWithKeptRoot: after a reset of a destination whose root
// kept its files, a dry run reports every file and writes nothing, and the
// next sync records them all again, counting a newly indexed one once.
func TestPackedResetWithKeptRoot(t *testing.T) {
	p := setupPackedDestinations(t, map[string]string{"one": "16B"})
	p.writeAndIndex(t, largeAndSmallFiles)
	p.syncTo(t, "one")
	before := p.recordedState(t)
	p.reset(t, "one")

	root := p.rootFiles(t, "one")
	rep := p.push(t, p.cfg.Volumes["pics"], "one", Options{DryRun: true})
	if rep.Transfer.Transferred != 1 || rep.PackPreview.Contents != 2 {
		t.Fatalf("dry run: objects=%d packed contents=%d, want 1 and 2", rep.Transfer.Transferred, rep.PackPreview.Contents)
	}
	if after := p.rootFiles(t, "one"); !slices.Equal(after, root) || !p.recordedState(t).Empty() {
		t.Fatalf("dry run wrote: root %v, was %v; recorded %+v", after, root, p.recordedState(t))
	}

	p.writeAndIndex(t, map[string]string{"new.txt": "new"})
	p.requireSent(t, p.syncTo(t, "one"), 4)
	after := p.recordedState(t)
	if after.RemoteObjects != before.RemoteObjects || after.RemotePacks != before.RemotePacks {
		t.Fatalf("recorded after the sync = %+v, before the reset %+v", after, before)
	}
	p.requireVector(t, "one")
	p.requireRestore(t, "one", largeAndSmallFiles)
	p.requireRestore(t, "one", map[string]string{"new.txt": "new"})
}

// TestPackedMissingFilesStayPerVolume: two volumes share a destination that
// lacks the records of both, and a sync sends the files of its own volume.
func TestPackedMissingFilesStayPerVolume(t *testing.T) {
	p := setupPackedDestinations(t, map[string]string{"one": "1MiB"})
	p.writeAndIndex(t, smallFiles)
	docs := *p.cfg.Volumes["pics"]
	docs.Name, docs.Path = "docs", t.TempDir()
	if err := os.WriteFile(filepath.Join(docs.Path, "note.txt"), []byte("note"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := index.Index(context.Background(), p.store, docs.Path, index.Options{Name: docs.Name}); err != nil {
		t.Fatalf("index docs: %v", err)
	}
	p.syncTo(t, "one")
	p.push(t, &docs, "one", Options{Init: true})
	p.reset(t, "one")

	p.requireSent(t, p.syncTo(t, "one"), 2)
	p.requireSent(t, p.push(t, &docs, "one", Options{Init: true}), 1)
}
