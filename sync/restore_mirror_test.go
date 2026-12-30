package sync

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

func (f *mirrorFixture) restore(t *testing.T, s *store.Store, opts RestoreOptions) (Report, error) {
	t.Helper()
	return Restore(context.Background(), s, f.pair.Volume, f.pair.Destination, opts)
}

// scratchFile reads rel under a restore target, "" when it is absent.
func scratchFile(t *testing.T, dir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestMirrorRestoreFromTheIndex: with an index, a native mirror restore
// fetches each present path through the transport, checks
// it against the indexed hash, and leaves a path that already holds its
// bytes alone. A mirrored file whose bytes no longer match the index is
// refused, never placed.
func TestMirrorRestoreFromTheIndex(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupMirrorFixtureOn(t, b)
			f.write(t, "a.txt", "alpha")
			f.write(t, "2024/cat.jpg", "meow")
			f.write(t, "b.txt", "beta")
			f.index(t)
			f.mustPush(t)

			scratch := t.TempDir()
			if err := os.WriteFile(filepath.Join(scratch, "a.txt"), []byte("alpha"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f.dest("b.txt"), []byte("BETA"), 0o644); err != nil {
				t.Fatal(err)
			}
			rep, err := f.restore(t, f.store, RestoreOptions{ToPath: scratch})
			if err == nil || rep.Transfer.Errors != 1 || rep.Transfer.FailedFiles[0].Object != "b.txt" {
				t.Fatalf("restore = %v, failures %+v; want b.txt refused", err, rep.Transfer.FailedFiles)
			}
			if rep.Transfer.Transferred != 1 || rep.AlreadyCorrect != 1 {
				t.Fatalf("counters = %+v already_correct=%d, want cat.jpg fetched and a.txt left alone", rep.Transfer, rep.AlreadyCorrect)
			}
			if scratchFile(t, scratch, "2024/cat.jpg") != "meow" || scratchFile(t, scratch, "b.txt") != "" {
				t.Fatal("restore placed the wrong bytes")
			}
		})
	}
}

// TestMirrorRestoreOnAFreshMachine: with no index, a restore walks the
// mirrored tree, leaves squirrel's reserved entries out, checks every file
// a receipt names against it, and restores the rest unchecked, counting
// them in a warning. A file that contradicts its receipt is refused.
func TestMirrorRestoreOnAFreshMachine(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupMirrorFixtureOn(t, b)
			f.write(t, "a.txt", "v1")
			f.write(t, "2024/cat.jpg", "meow")
			f.write(t, "c.txt", "gamma")
			f.index(t)
			f.mustPush(t)
			f.write(t, "a.txt", "v2")
			f.index(t)
			f.mustPush(t)
			if err := os.WriteFile(f.dest("foreign.txt"), []byte("not squirrel's"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f.dest("c.txt"), []byte("GAMMA"), 0o644); err != nil {
				t.Fatal(err)
			}

			fresh, err := store.Open(filepath.Join(t.TempDir(), "fresh.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { fresh.Close() })
			scratch := t.TempDir()
			rep, err := f.restore(t, fresh, RestoreOptions{ToPath: scratch})
			if err == nil || rep.Transfer.Errors != 1 || rep.Transfer.FailedFiles[0].Object != "c.txt" {
				t.Fatalf("restore = %v, failures %+v; want c.txt refused", err, rep.Transfer.FailedFiles)
			}
			for rel, want := range map[string]string{"a.txt": "v2", "2024/cat.jpg": "meow", "foreign.txt": "not squirrel's", "c.txt": ""} {
				if got := scratchFile(t, scratch, rel); got != want {
					t.Fatalf("%s = %q, want %q", rel, got, want)
				}
			}
			entries, _ := os.ReadDir(scratch)
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".squirrel") {
					t.Fatalf("restore brought back squirrel's own %s", e.Name())
				}
			}
			if !warned(rep, "1 file(s)") || !warned(rep, "restored unchecked") {
				t.Fatalf("warnings = %v, want the one unchecked file counted", rep.Warnings)
			}
		})
	}
}

// TestMirrorRestoreToAFolderKeepsAFileOfUnknownContent: a file no receipt names
// has no known hash, so whatever is at its path stays.
func TestMirrorRestoreToAFolderKeepsAFileOfUnknownContent(t *testing.T) {
	f := setupMirrorFixtureOn(t, localBackend)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	writeFile(t, f.dest("foreign.txt"), "not squirrel's")
	fresh, err := store.Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	scratch := t.TempDir()
	writeFile(t, filepath.Join(scratch, "foreign.txt"), "my own notes")

	rep, err := f.restore(t, fresh, RestoreOptions{ToPath: scratch})

	if err == nil || rep.Transfer.Errors != 1 || rep.Transfer.FailedFiles[0].Object != "foreign.txt" {
		t.Fatalf("restore = %v, failures %+v; want foreign.txt refused", err, rep.Transfer.FailedFiles)
	}
	if got := scratchFile(t, scratch, "foreign.txt"); got != "my own notes" {
		t.Fatalf("foreign.txt = %q, want it left", got)
	}
}

// TestMirrorRestoreWithoutAHashCanBeRepeated: with no index and no receipt, a
// file with the content of the mirror's is already correct, and one with other
// content stays.
func TestMirrorRestoreWithoutAHashCanBeRepeated(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupMirrorFixtureOn(t, b)
			f.write(t, "a.txt", "alpha")
			f.write(t, "2024/cat.jpg", "meow")
			f.index(t)
			f.mustPush(t)
			if err := os.RemoveAll(f.dest(IndexDirName)); err != nil {
				t.Fatal(err)
			}
			fresh, err := store.Open(filepath.Join(t.TempDir(), "fresh.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = fresh.Close() })
			scratch := t.TempDir()
			if _, err := f.restore(t, fresh, RestoreOptions{ToPath: scratch}); err != nil {
				t.Fatalf("first restore = %v", err)
			}

			for _, opts := range []RestoreOptions{
				{ToPath: scratch, DryRun: true}, {ToPath: scratch}, {InPlace: true, DryRun: true}, {InPlace: true},
			} {
				rep, err := f.restore(t, fresh, opts)
				if err != nil || rep.AlreadyCorrect != 2 || rep.Transfer.Transferred != 0 {
					t.Fatalf("restore %+v = %v, counters %+v; want both files already correct", opts, err, rep.Transfer)
				}
			}

			writeFile(t, filepath.Join(scratch, "a.txt"), "ALPHA")
			writeFile(t, filepath.Join(scratch, "2024", "cat.jpg"), "my own notes")
			for _, dryRun := range []bool{true, false} {
				rep, err := f.restore(t, fresh, RestoreOptions{ToPath: scratch, DryRun: dryRun})
				if err == nil || rep.Transfer.Errors != 2 || rep.Transfer.Transferred+rep.Transfer.Checked != 0 {
					t.Fatalf("restore with dry run %v = %v, counters %+v; want both files named", dryRun, err, rep.Transfer)
				}
			}
			if a, cat := scratchFile(t, scratch, "a.txt"), scratchFile(t, scratch, "2024/cat.jpg"); a != "ALPHA" || cat != "my own notes" {
				t.Fatalf("the files hold %q and %q, want them left", a, cat)
			}
		})
	}
}

// TestMirrorRestoreInPlacePreservesWhatItReplaces: an in-place restore
// moves every file it replaces into the run's restore history, and
// leaves a file that already holds its indexed bytes where it is.
func TestMirrorRestoreInPlacePreservesWhatItReplaces(t *testing.T) {
	f := setupMirrorFixtureOn(t, localBackend)
	f.write(t, "a.txt", "alpha")
	f.write(t, "b.txt", "beta")
	f.index(t)
	f.mustPush(t)
	f.write(t, "b.txt", "local edit")

	rep, err := f.restore(t, f.store, RestoreOptions{InPlace: true})
	if err != nil || rep.Transfer.Transferred != 1 || rep.AlreadyCorrect != 1 {
		t.Fatalf("restore = %v, counters %+v already_correct=%d; want b.txt replaced and a.txt left alone", err, rep.Transfer, rep.AlreadyCorrect)
	}
	if scratchFile(t, f.src, "b.txt") != "beta" {
		t.Fatal("b.txt was not restored")
	}
	history := filepath.Join(RestoreHistoryDirName, "run-"+strconv.FormatInt(rep.RunID, 10), "b.txt")
	if got := scratchFile(t, f.src, history); got != "local edit" {
		t.Fatalf("restore history holds %q, want the replaced local edit", got)
	}
}

// escapingListing lists one extra file whose name climbs out of its
// directory, as a hostile or broken server might.
type escapingListing struct{ transport }

func (e escapingListing) List(ctx context.Context, dir string) ([]entry, error) {
	entries, err := e.transport.List(ctx, dir)
	return append(entries, entry{name: "../escaped", kind: kindFile, size: 1}), err
}

// TestMirrorRestoreRefusesAnEscapingName: a walked name that is not a
// single path element stops the restore before anything lands outside
// the target.
func TestMirrorRestoreRefusesAnEscapingName(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	raw, err := openLocalTransport(f.dst)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	parent := t.TempDir()
	target := filepath.Join(parent, "target")
	mr := &mirrorRestore{store: f.store, vol: f.pair.Volume, dest: f.pair.Destination,
		tr: escapingListing{raw}, placer: restorePlacer{target: target, landed: map[string]string{}}}
	var rep Report
	if err := mr.restoreWalked(context.Background(), &rep); !errors.Is(err, errInvalidName) {
		t.Fatalf("walk over an escaping name = %v, want errInvalidName", err)
	}
	if _, err := os.Stat(filepath.Join(parent, "escaped")); !os.IsNotExist(err) {
		t.Fatalf("a file landed outside the target: %v", err)
	}
}

// TestMirrorRestoreSkipsABrokenReceiptWhole: a receipt that does not
// parse contributes nothing, not even its readable lines, so the files it
// names are checked against the receipts before it.
func TestMirrorRestoreSkipsABrokenReceiptWhole(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "v1")
	f.index(t)
	f.mustPush(t)
	f.write(t, "a.txt", "v2")
	f.index(t)
	second := f.mustPush(t)
	receipt := f.dest(IndexDirName + "/run-" + strconv.FormatInt(second.RunID, 10))
	file, err := os.OpenFile(receipt, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("{not json\n"); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	fresh, err := store.Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fresh.Close() })
	rep, err := f.restore(t, fresh, RestoreOptions{ToPath: t.TempDir()})
	if err == nil || rep.Transfer.Errors != 1 || !warned(rep, "could not be read") {
		t.Fatalf("restore = %v, errors=%d warnings=%v; want the broken receipt reported and a.txt checked against the older one", err, rep.Transfer.Errors, rep.Warnings)
	}
}

// offload removes rel's local file and records it offloaded.
func (f *mirrorFixture) offload(t *testing.T, rel string) {
	t.Helper()
	offloadFile(t, f.store, f.volumeID(t), f.src, rel)
}

func (f *mirrorFixture) restoreTo(t *testing.T, dir string) (Report, error) {
	t.Helper()
	return f.restore(t, f.store, RestoreOptions{ToPath: dir})
}

// TestMirrorRestoreTakesAnotherCopyOfTheContent: a path without its bytes
// is restored from any copy of the same content the mirror holds.
func TestMirrorRestoreTakesAnotherCopyOfTheContent(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupMirrorFixtureOn(t, b)
			f.write(t, "a.txt", "same")
			f.write(t, "b.txt", "same")
			f.index(t)
			f.mustPush(t)
			f.offload(t, "b.txt")
			if err := os.Remove(f.dest("b.txt")); err != nil {
				t.Fatal(err)
			}

			scratch := t.TempDir()
			if _, err := f.restoreTo(t, scratch); err != nil {
				t.Fatalf("restore: %v", err)
			}
			if got := scratchFile(t, scratch, "b.txt"); got != "same" {
				t.Fatalf("b.txt = %q, want it from a.txt's copy", got)
			}
		})
	}
}

// TestMirrorRestoreOfAFileUnderAFolderThatBecameAFile: the offloaded file
// comes out of the history and takes the name; the file that replaced its
// folder is refused.
func TestMirrorRestoreOfAFileUnderAFolderThatBecameAFile(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "d/x.txt", "inside")
	f.index(t)
	f.mustPush(t)
	f.offload(t, "d/x.txt")
	if err := os.Remove(filepath.Join(f.src, "d")); err != nil {
		t.Fatal(err)
	}
	f.write(t, "d", "now a file")
	f.index(t)
	f.mustPush(t)

	scratch := t.TempDir()
	rep, err := f.restoreTo(t, scratch)
	if err == nil || rep.Transfer.Errors != 1 || rep.Transfer.FailedFiles[0].Object != "d" {
		t.Fatalf("restore = %v, failures %+v; want d alone refused", err, rep.Transfer.FailedFiles)
	}
	if got := scratchFile(t, scratch, "d/x.txt"); got != "inside" {
		t.Fatalf("d/x.txt = %q, want the offloaded bytes", got)
	}
}

// TestMirrorRestoreKeepsTheOffloadedOfTwoNamesThatFoldTogether: a disk
// that ignores case holds one of the two names. The offloaded file gets it,
// and the restore says which one it could not write, also when run again.
func TestMirrorRestoreKeepsTheOffloadedOfTwoNamesThatFoldTogether(t *testing.T) {
	f := setupMirrorFixture(t)
	if !diskFolding(t, f.dst).caseless {
		t.Skip("this disk tells the two names apart")
	}
	f.write(t, "Photo.jpg", "old")
	f.index(t)
	f.mustPush(t)
	f.offload(t, "Photo.jpg")
	f.write(t, "photo.jpg", "new")
	f.index(t)
	f.mustPush(t)

	scratch := t.TempDir()
	for range 2 {
		rep, err := f.restoreTo(t, scratch)
		if err == nil || rep.Transfer.Errors != 1 || rep.Transfer.FailedFiles[0].Object != "photo.jpg" {
			t.Fatalf("restore = %v, failures %+v; want photo.jpg refused", err, rep.Transfer.FailedFiles)
		}
		if got := scratchFile(t, scratch, "Photo.jpg"); got != "old" {
			t.Fatalf("Photo.jpg = %q, want the offloaded bytes", got)
		}
	}
}

// TestMirrorRestoreLeavesAFileSavedWhileItPlaces pins that a restore doesn't
// reach for another copy, which would move the save aside, once a file was saved
// at the path it is about to fill.
func TestMirrorRestoreLeavesAFileSavedWhileItPlaces(t *testing.T) {
	ctx := context.Background()
	f := setupMirrorFixtureOn(t, localBackend)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	v, err := f.store.GetVolumeByName(ctx, f.pair.Volume.Name)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := f.store.ListRestorableContent(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	taken := &takenPath{}
	mr := &mirrorRestore{store: f.store, vol: f.pair.Volume, dest: f.pair.Destination, volID: v.ID, tr: taken,
		placer: newRestorePlacer(f.pair.Volume, restoreRun{id: 7, inPlace: true}, RestoreOptions{InPlace: true})}
	f.write(t, "a.txt", "an edit")
	var rep Report

	mr.restoreIndexed(ctx, &rep, rows)

	if taken.gets != 1 || rep.Transfer.Errors != 1 {
		t.Fatalf("%d fetches and %d failed files, want one of each", taken.gets, rep.Transfer.Errors)
	}
}

// takenPath is a transport whose every fetch ends as one does whose path was
// taken meanwhile.
type takenPath struct {
	transport
	gets int
}

func (p *takenPath) Get(context.Context, string) (io.ReadCloser, error) {
	p.gets++
	return nil, fs.ErrExist
}
