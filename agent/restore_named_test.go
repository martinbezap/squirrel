package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/store"
	squirrelsync "github.com/mbertschler/squirrel/sync"
)

func (p *droppedPair) restoreNamed(paths ...string) (squirrelsync.Report, error) {
	return squirrelsync.RestoreFromNode(context.Background(), p.laptop, p.laptopVol, p.node,
		squirrelsync.RestoreOptions{InPlace: true, Paths: paths})
}

func requireAbsent(t *testing.T, abs string) {
	t.Helper()
	if _, err := os.Lstat(abs); !os.IsNotExist(err) {
		t.Errorf("%s is there (%v), want it absent", filepath.Base(abs), err)
	}
}

// desktopSends puts files on the hub which the laptop's index doesn't have.
func (p *droppedPair) desktopSends(t *testing.T, files map[string]string) {
	t.Helper()
	desktop := p.anotherSender(t, "desktop")
	desktop.laptopHas(t, files)
	desktop.pushOK(t)
}

func TestRestoreOfNamedPathsFromAMachine(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"a.txt": "alpha", "dir/b.txt": "beta", "other.txt": "gamma"})
	p.pushOK(t)
	remove(t, filepath.Join(p.laptopVol.Path, "a.txt"))
	remove(t, filepath.Join(p.laptopVol.Path, "dir", "b.txt"))
	remove(t, filepath.Join(p.laptopVol.Path, "other.txt"))

	rep, err := p.restoreNamed("a.txt", "dir")

	if err != nil || rep.Transfer.Transferred != 2 {
		t.Fatalf("restore = (%+v, %v), want two files", rep.Transfer, err)
	}
	requireContent(t, filepath.Join(p.laptopVol.Path, "a.txt"), "alpha")
	requireContent(t, filepath.Join(p.laptopVol.Path, "dir", "b.txt"), "beta")
	requireAbsent(t, filepath.Join(p.laptopVol.Path, "other.txt"))
}

func TestRestoreFromAMachineOfAPathThatMatchesNothingWritesNothing(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"a.txt": "alpha"})
	p.pushOK(t)
	remove(t, filepath.Join(p.laptopVol.Path, "a.txt"))

	rep, err := p.restoreNamed("a.txt", "no/such")

	if err == nil || len(rep.Transfer.FailedFiles) != 1 || !strings.Contains(rep.Transfer.FailedFiles[0].Message, `"no/such", so nothing was written`) {
		t.Fatalf("restore = (%+v, %v), want it refused", rep.Transfer, err)
	}
	requireAbsent(t, filepath.Join(p.laptopVol.Path, "a.txt"))
}

// A file that the machine lists and this index doesn't have is taken where the
// path names it, and left out below a named folder which has other files.
func TestRestoreFromAMachineTakesAFileNamedByItself(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"shared/mine.txt": "mine"})
	p.pushOK(t)
	remove(t, filepath.Join(p.laptopVol.Path, "shared", "mine.txt"))
	p.desktopSends(t, map[string]string{"theirs.txt": "theirs", "shared/of-theirs.txt": "more"})

	rep, err := p.restoreNamed("theirs.txt", "shared")

	if err != nil || rep.Transfer.Transferred != 2 {
		t.Fatalf("restore = (%+v, %v), want the file named by itself and the folder's own", rep.Transfer, err)
	}
	requireContent(t, filepath.Join(p.laptopVol.Path, "theirs.txt"), "theirs")
	requireAbsent(t, filepath.Join(p.laptopVol.Path, "shared", "of-theirs.txt"))
	warned := strings.Join(rep.Warnings, "\n")
	if !strings.Contains(warned, `1 file(s)`) || !strings.Contains(warned, `"shared/of-theirs.txt"`) || strings.Contains(warned, `"theirs.txt"`) {
		t.Errorf("warnings = %q, want the one file below the folder named", rep.Warnings)
	}
}

func TestRestoreFromAMachineBringsBackAnIndexedDeletionNamedByItself(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"a.txt": "alpha", "b.txt": "beta"})
	p.pushOK(t)
	remove(t, filepath.Join(p.laptopVol.Path, "a.txt"))
	p.indexLaptop(t)

	rep, err := p.restoreNamed("a.txt")

	if err != nil || rep.Transfer.Transferred != 1 {
		t.Fatalf("restore = (%+v, %v), want the deleted file back", rep.Transfer, err)
	}
	requireContent(t, filepath.Join(p.laptopVol.Path, "a.txt"), "alpha")
}

func TestRestoreFromAMachineOfAFolderWithOnlyLeftOutFilesWritesNothing(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"a.txt": "alpha", "dir/b.txt": "beta"})
	p.pushOK(t)
	remove(t, filepath.Join(p.laptopVol.Path, "a.txt"))
	remove(t, filepath.Join(p.laptopVol.Path, "dir", "b.txt"))
	p.indexLaptop(t)

	rep, err := p.restoreNamed("a.txt", "dir")

	want := `at "dir", so nothing was written; if it is a folder whose files were deleted, name each file to bring it back`
	if err == nil || len(rep.Transfer.FailedFiles) != 1 || !strings.Contains(rep.Transfer.FailedFiles[0].Message, want) {
		t.Fatalf("restore = (%+v, %v), want it refused", rep.Transfer, err)
	}
	requireAbsent(t, filepath.Join(p.laptopVol.Path, "a.txt"))
}

// A restore of named paths on a rebuilt machine leaves its run numbers low, so
// its syncs stay refused until the whole folder is back.
func TestRestoreOfNamedPathsOnARebuiltMachineKeepsItsSyncRefused(t *testing.T) {
	p := newDroppedPair(t)
	p.indexAndPush(t, map[string]string{"a.txt": "alpha", "b.txt": "beta"})
	p.laptop = openNamedStore(t, "laptop")
	p.laptopVol.Path = t.TempDir()

	rep, err := squirrelsync.RestoreFromNode(context.Background(), p.laptop, p.laptopVol, p.node,
		squirrelsync.RestoreOptions{ToPath: t.TempDir(), Paths: []string{"a.txt"}})

	if err != nil || rep.RunID >= time.Now().Unix() {
		t.Fatalf("restore = (run %d, %v), want an ordinary run number", rep.RunID, err)
	}
}

// TestRestoreFromAMachineToAFolderNeverReplacesAFile pins that --to fails the
// path where another file is, in the dry run too, and restores the rest.
func TestRestoreFromAMachineToAFolderNeverReplacesAFile(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"a.txt": "alpha", "b.txt": "beta"})
	p.pushOK(t)
	target := t.TempDir()
	writeFile(t, filepath.Join(target, "a.txt"), "newer notes")

	for _, dryRun := range []bool{true, false} {
		rep, err := squirrelsync.RestoreFromNode(context.Background(), p.laptop, p.laptopVol, p.node,
			squirrelsync.RestoreOptions{ToPath: target, DryRun: dryRun})

		if err == nil || rep.Transfer.Transferred != 1 || len(rep.Transfer.FailedFiles) != 1 || rep.Transfer.FailedFiles[0].Object != "a.txt" {
			t.Fatalf("restore with dry run %v = (%+v, %v), want a.txt alone failed", dryRun, rep.Transfer, err)
		}
		requireContent(t, filepath.Join(target, "a.txt"), "newer notes")
	}
	requireContent(t, filepath.Join(target, "b.txt"), "beta")
}

// Without InPlace a restore of named paths brings back what is gone and keeps
// an edited file, and the dry run says the same.
func TestRestoreOfNamedPathsFromAMachineWithoutInPlace(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"a.txt": "alpha", "dir/b.txt": "beta", "dir/c.txt": "gamma", "gone/d.txt": "delta", "other.txt": "epsilon"})
	p.pushOK(t)
	in := func(rel string) string { return filepath.Join(p.laptopVol.Path, filepath.FromSlash(rel)) }
	for _, rel := range []string{"a.txt", "dir/c.txt", "gone/d.txt"} {
		remove(t, in(rel))
	}
	remove(t, in("gone"))
	writeFile(t, in("dir/b.txt"), "an edit")
	writeFile(t, in("other.txt"), "another edit")

	for _, dryRun := range []bool{true, false} {
		rep, err := squirrelsync.RestoreFromNode(context.Background(), p.laptop, p.laptopVol, p.node,
			squirrelsync.RestoreOptions{DryRun: dryRun, Paths: []string{"a.txt", "dir", "gone"}})

		if err == nil || rep.Transfer.Transferred != 3 || len(rep.Transfer.FailedFiles) != 1 || rep.Transfer.FailedFiles[0].Object != "dir/b.txt" {
			t.Fatalf("restore with dry run %v = (%+v, %v), want three files and dir/b.txt failed", dryRun, rep.Transfer, err)
		}
		if got := rep.Transfer.FailedFiles[0].Message; !strings.Contains(got, "--in-place") {
			t.Errorf("message = %q, want --in-place named", got)
		}
	}
	requireContent(t, in("a.txt"), "alpha")
	requireContent(t, in("dir/c.txt"), "gamma")
	requireContent(t, in("gone/d.txt"), "delta")
	requireContent(t, in("dir/b.txt"), "an edit")
	requireContent(t, in("other.txt"), "another edit")
}

func TestRestoreFromAMachineLeavesOutTheSideFileOfANewerDatabase(t *testing.T) {
	p := newDroppedPair(t)
	// A push leaves side files out, so copy.txt is how the hub gets the bytes of same.db-wal.
	p.laptopHas(t, map[string]string{"edited.db": "old rows", "edited.db-wal": "old changes", "same.db": "same rows", "same.db-wal": "same changes", "copy.txt": "same changes"})
	p.pushOK(t)
	in := func(rel string) string { return filepath.Join(p.laptopVol.Path, rel) }
	remove(t, in("edited.db-wal"))
	p.markOffloaded(t, "same.db-wal")
	writeFile(t, in("edited.db"), "newer rows")

	rep, err := squirrelsync.RestoreFromNode(context.Background(), p.laptop, p.laptopVol, p.node,
		squirrelsync.RestoreOptions{Paths: []string{"edited.db", "edited.db-wal", "same.db", "same.db-wal"}})

	if err == nil || rep.Transfer.Errors != 2 || rep.Transfer.Transferred != 1 || rep.AlreadyCorrect != 1 {
		t.Fatalf("restore = (%+v, %v), want edited.db and its side file failed", rep.Transfer, err)
	}
	requireContent(t, in("edited.db"), "newer rows")
	requireAbsent(t, in("edited.db-wal"))
	requireContent(t, in("same.db-wal"), "same changes")
}

// markOffloaded records the laptop's file as freed and takes it from its disk.
// A machine restores offloaded files first, and `squirrel offload` picks no side
// file.
func (p *droppedPair) markOffloaded(t *testing.T, rel string) {
	t.Helper()
	ctx := context.Background()
	v, err := p.laptop.GetVolumeByName(ctx, p.laptopVol.Name)
	if err != nil {
		t.Fatal(err)
	}
	row, err := p.laptop.GetByPath(ctx, v.ID, rel)
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := p.laptop.BeginOffloadRunIfClear(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(p.laptop.MarkOffloaded(ctx, v.ID, rel, row.ContentID, run),
		p.laptop.FinishRun(ctx, run, store.RunStatusSuccess, "", 1)); err != nil {
		t.Fatal(err)
	}
	remove(t, filepath.Join(p.laptopVol.Path, rel))
}
