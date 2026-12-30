//go:build unix

package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/store"
	squirrelsync "github.com/mbertschler/squirrel/sync"
	"github.com/mbertschler/squirrel/syncproto"
)

// laptopSwaps removes gone from the laptop, writes files there and indexes.
func (p *droppedPair) laptopSwaps(t *testing.T, gone string, files map[string]string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(p.laptopVol.Path, gone)); err != nil {
		t.Fatal(err)
	}
	p.laptopHas(t, files)
}

// requireRowsStandThere asserts that every file the hub lists as present is a
// regular file at its path, with the listed content.
func (p *droppedPair) requireRowsStandThere(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	paths, err := p.hub.ListPresentPathsUnder(ctx, p.hubVolumeID(t))
	if err != nil {
		t.Fatal(err)
	}
	for rel := range paths {
		row, err := p.hub.GetByPath(ctx, p.hubVolumeID(t), rel)
		if err != nil {
			t.Fatal(err)
		}
		abs := filepath.Join(p.hubVol.Path, rel)
		info, statErr := os.Lstat(abs)
		content, readErr := os.ReadFile(abs)
		sum := blake3.Sum256(content)
		if statErr != nil || !info.Mode().IsRegular() || readErr != nil || !bytesEqual(row.Blake3, sum[:]) {
			t.Errorf("the hub lists %s, which holds (%q, %v, %v)", rel, content, statErr, readErr)
		}
	}
}

func (p *droppedPair) requireMovedToHistory(t *testing.T, rel, content string) {
	t.Helper()
	moved, err := filepath.Glob(filepath.Join(p.hubVol.Path, HistoryDirName, "run-*", rel))
	if err != nil {
		t.Fatal(err)
	}
	for _, abs := range moved {
		if got, err := os.ReadFile(abs); err == nil && string(got) == content {
			return
		}
	}
	t.Errorf("%s with %q is in none of %v", rel, content, moved)
}

func (p *droppedPair) requireNothingToDo(t *testing.T) {
	t.Helper()
	rep := p.pushOK(t)
	if rep.Transfer.Transferred != 0 || rep.Transfer.Errors != 0 || len(rep.NodeConflicts) != 0 {
		t.Errorf("the next sync = %+v %+v, want nothing to do", rep.Transfer, rep.NodeConflicts)
	}
}

func TestAFileAndAFolderTakeEachOthersPlace(t *testing.T) {
	folder := map[string]string{"a/x.txt": "file x", "a/deep/y.txt": "file y"}
	file := map[string]string{"a": "one file"}
	for name, swap := range map[string]struct{ before, after map[string]string }{
		"a folder for a file": {before: file, after: folder},
		"a file for a folder": {before: folder, after: file},
	} {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.laptopHas(t, swap.before)
			p.pushOK(t)
			p.laptopSwaps(t, "a", swap.after)

			rep := p.pushOK(t)

			if len(rep.NodeConflicts) != 0 {
				t.Errorf("conflicts = %+v, want none", rep.NodeConflicts)
			}
			for rel, content := range swap.after {
				p.requireSenders(t, rel, content)
			}
			for rel, content := range swap.before {
				p.requireMovedToHistory(t, rel, content)
			}
			p.requireRowsStandThere(t)
			p.requireNothingToDo(t)
		})
	}
}

// TestAFileForAFolderWithFilesOfOthersGetsItsOwnName: the folder stays for what
// somebody else put there, and the laptop's file lands beside it.
func TestAFileForAFolderWithFilesOfOthersGetsItsOwnName(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"a/x.txt": "file x"})
	p.pushOK(t)
	writeTree(t, p.hubVol.Path, "a/own.txt", "written on the hub")
	p.indexHub(t)
	p.laptopSwaps(t, "a", map[string]string{"a": "now a file"})

	rep, err := p.push()

	if err != nil || len(rep.NodeConflicts) != 1 || !syncproto.IsConflictNameOf(rep.NodeConflicts[0].KeptAs, "a") {
		t.Fatalf("sync = (%+v, %v), want a named conflict name of a", rep.NodeConflicts, err)
	}
	p.requireSenders(t, rep.NodeConflicts[0].KeptAs, "now a file")
	p.requireSenders(t, "a/own.txt", "written on the hub")
	p.requireSenders(t, "a/x.txt", "file x")
	p.requireRowsStandThere(t)
}

// TestWhatNobodyListedIsMovedToTheHistory: a folder takes the place of a file
// with an edit the hub hasn't listed, which is kept with its true content.
func TestWhatNobodyListedIsMovedToTheHistory(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"a/x.txt": "file x", "b": "file b"})
	p.pushOK(t)
	writeTree(t, p.hubVol.Path, "a/stray.txt", "never indexed")
	writeTree(t, p.hubVol.Path, "b", "b edited on the hub")
	p.laptopSwaps(t, "a", map[string]string{"a": "now a file"})
	p.laptopSwaps(t, "b", map[string]string{"b/z.txt": "now a folder"})

	p.pushOK(t)

	p.requireSenders(t, "a", "now a file")
	p.requireSenders(t, "b/z.txt", "now a folder")
	p.requireMovedToHistory(t, "a/x.txt", "file x")
	p.requireMovedToHistory(t, "a/stray.txt", "never indexed")
	p.requireMovedToHistory(t, "b", "b edited on the hub")
	p.requireRowsStandThere(t)
}

func TestAPathWhichCannotBeWrittenFailsAlone(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"held.txt": "content the hub holds"})
	p.pushOK(t)
	// "link" leads to a file, "full" keeps a symlink, "direct" is a symlink.
	writeTree(t, p.hubVol.Path, "target.txt", "target")
	for _, link := range []string{"link", "full/inner/pointer", "direct.txt"} {
		abs := filepath.Join(p.hubVol.Path, link)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(p.hubVol.Path, "target.txt"), abs); err != nil {
			t.Fatal(err)
		}
	}
	writeTree(t, p.hubVol.Path, "full/inner/movable.txt", "movable")
	p.laptopHas(t, map[string]string{
		"link/new.txt": "shared content", "plain.txt": "shared content",
		"full": "a file", "direct.txt": "target", "link/copy.txt": "content the hub holds",
	})

	rep, err := p.push()

	if err != nil || rep.Status != store.RunStatusPartial {
		t.Fatalf("sync = (%q, %v), want partial", rep.Status, err)
	}
	failed := failedObjects(rep)
	if want := []string{"direct.txt", "full", "link/copy.txt", "link/new.txt"}; !slices.Equal(failed, want) {
		t.Errorf("failed = %v, want %v", failed, want)
	}
	for _, f := range rep.Transfer.FailedFiles {
		if !strings.Contains(f.Message, "cannot be written") {
			t.Errorf("%s failed with %q, want the reason", f.Object, f.Message)
		}
	}
	p.requireSenders(t, "plain.txt", "shared content")
	for _, link := range []string{"link", "full/inner/pointer", "direct.txt"} {
		if info, err := os.Lstat(filepath.Join(p.hubVol.Path, link)); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s = (%v, %v), want the symlink left there", link, info, err)
		}
	}
	p.requireMovedToHistory(t, "full/inner/movable.txt", "movable")
	p.requireRowsStandThere(t)
}

// A folder the hub may not write to makes every step of the plan fail for the
// paths in it.
func TestAFileSystemErrorInThePlanCostsOnlyItsPath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a read-only folder")
	}
	held := map[string]string{"docs/superseded.txt": "one", "docs/conflict.txt": "two", "plain.txt": "content the hub holds"}
	changed := map[string]string{
		"docs/superseded.txt": "one, edited", "docs/conflict.txt": "two, edited",
		"docs/copy.txt": "content the hub holds", "docs/transfer.txt": "new to the hub",
	}
	for name, other := range map[string]map[string]string{
		"other paths arrive": {"elsewhere.txt": "arrives"},
		"every path fails":   {},
	} {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.laptopHas(t, held)
			p.pushOK(t)
			writeTree(t, p.hubVol.Path, "docs/conflict.txt", "edited on the hub")
			p.indexHub(t)
			writeTree(t, p.hubVol.Path, "docs/transfer.txt", "never indexed")
			docs := filepath.Join(p.hubVol.Path, "docs")
			if err := os.Chmod(docs, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(docs, 0o755) })
			p.laptopHas(t, changed)
			p.laptopHas(t, other)

			rep, err := p.push()

			if err != nil || rep.Status != store.RunStatusPartial {
				t.Fatalf("sync = (%q, %v), want partial", rep.Status, err)
			}
			if c := rep.NodeConflicts; len(c) != 2 || c[0].Renamed || c[1].Renamed {
				t.Fatalf("conflicts = %+v, want two whose files stay", c)
			}
			want := []string{rep.NodeConflicts[0].KeptAs, "docs/copy.txt", "docs/superseded.txt", rep.NodeConflicts[1].KeptAs}
			if failed := failedObjects(rep); !slices.Equal(failed, want) {
				t.Errorf("failed = %v, want %v", failed, want)
			}
			requireContent(t, filepath.Join(p.laptopVol.Path, "docs/conflict.txt"), "two, edited")
			requireContent(t, filepath.Join(p.laptopVol.Path, "docs/transfer.txt"), "new to the hub")
			for rel, content := range other {
				p.requireSenders(t, rel, content)
			}
			p.requireSenders(t, "docs/superseded.txt", "one")
			p.requireRowsStandThere(t)
			requireContent(t, filepath.Join(p.hubVol.Path, "docs/conflict.txt"), "edited on the hub")
			requireContent(t, filepath.Join(p.hubVol.Path, "docs/transfer.txt"), "never indexed")
		})
	}
}

func failedObjects(rep squirrelsync.Report) []string {
	var failed []string
	for _, f := range rep.Transfer.FailedFiles {
		failed = append(failed, f.Object)
	}
	slices.Sort(failed)
	return failed
}

// TestACaseOnlyRenameIsNothingInTheWay meets a case-insensitive file system
// where the test runs on one, as on macOS.
func TestACaseOnlyRenameIsNothingInTheWay(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"Trip/Photo.txt": "a photo", "Trip/Other.txt": "another"})
	p.pushOK(t)
	p.laptopSwaps(t, "Trip", map[string]string{"trip/photo.txt": "a photo", "trip/other.txt": "another, edited"})

	rep := p.pushOK(t)

	if len(rep.NodeConflicts) != 0 {
		t.Errorf("conflicts = %+v, want none", rep.NodeConflicts)
	}
	p.requireSenders(t, "trip/photo.txt", "a photo")
	p.requireSenders(t, "trip/other.txt", "another, edited")
	p.requireNothingToDo(t)
}

func TestASyncIntoALinkThatLeadsNowhereSaysSo(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"a.txt": "new to the hub"})
	if err := os.Remove(p.hubVol.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "unmounted"), p.hubVol.Path); err != nil {
		t.Fatal(err)
	}

	rep, err := p.push()

	if err != nil || len(rep.Transfer.FailedFiles) != 1 {
		t.Fatalf("sync = (%+v, %v), want one failed file", rep.Transfer.FailedFiles, err)
	}
	if message := rep.Transfer.FailedFiles[0].Message; !strings.Contains(message, "a link leads nowhere") {
		t.Errorf("a.txt failed with %q, want the link named", message)
	}
}
