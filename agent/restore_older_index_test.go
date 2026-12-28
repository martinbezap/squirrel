package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	squirrelsync "github.com/mbertschler/squirrel/sync"
)

// TestRestoreAfterAnOlderIndexTakesTheNewerVersions pins that a file which went
// back to earlier content, and two swapped files, come back in the version of
// the sync that the installed index has lost.
func TestRestoreAfterAnOlderIndexTakesTheNewerVersions(t *testing.T) {
	p := newDroppedPair(t)
	p.indexAndPush(t, map[string]string{"text": "draft A"})
	p.indexAndPush(t, map[string]string{"text": "draft B, a mistake", "x": "content X", "y": "content Y"})
	older := p.backUpIndex(t)
	p.indexAndPush(t, map[string]string{"text": "draft A", "x": "content Y", "y": "content X"})
	p.installOlderIndex(t, older)
	for _, rel := range []string{"text", "x", "y"} {
		remove(t, filepath.Join(p.laptopVol.Path, rel))
	}

	rep, err := p.restoreFromHub()

	if err != nil || rep.Transfer.Errors != 0 || len(rep.Warnings) != 0 {
		t.Fatalf("restore = (%+v, %q, %v), want all three files back without a warning", rep.Transfer, rep.Warnings, err)
	}
	requireContent(t, filepath.Join(p.laptopVol.Path, "text"), "draft A")
	requireContent(t, filepath.Join(p.laptopVol.Path, "x"), "content Y")
	requireContent(t, filepath.Join(p.laptopVol.Path, "y"), "content X")
}

// TestRestoreAfterAnOlderIndexKeepsAnEditIndexedSince pins that a version
// indexed after the installation stays the wanted one.
func TestRestoreAfterAnOlderIndexKeepsAnEditIndexedSince(t *testing.T) {
	p := newDroppedPair(t)
	p.indexAndPush(t, map[string]string{"text": "draft 0"})
	p.indexAndPush(t, map[string]string{"text": "draft A"})
	older := p.backUpIndex(t)
	p.indexAndPush(t, map[string]string{"text": "draft B, lost with the index"})
	p.installOlderIndex(t, older)
	text := filepath.Join(p.laptopVol.Path, "text")
	writeFile(t, text, "draft 0")
	p.indexLaptop(t)
	remove(t, text)

	rep, err := p.restoreFromHub()

	if err != nil {
		t.Fatalf("restore = (%+v, %v)", rep.Transfer, err)
	}
	requireContent(t, text, "draft 0")
	requireOtherOnHubWarning(t, rep)
}

// TestRestoreWithAnIndexBuiltAnewKeepsAnEdit pins that an index which has no
// sync to the hub from before an install has lost none, although the hub names
// runs which it doesn't have.
func TestRestoreWithAnIndexBuiltAnewKeepsAnEdit(t *testing.T) {
	for name, installItsBackup := range map[string]bool{"as it is": false, "installed from its own backup": true} {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			for _, draft := range []string{"draft 0", "draft 1", "draft 2", "draft 3"} {
				p.indexAndPush(t, map[string]string{"text": draft})
			}
			p.laptop = openNamedStore(t, "laptop")
			p.indexLaptop(t)
			drive := &config.Destination{Name: "drive", Type: "local", Root: t.TempDir(), Layout: config.LayoutMirror}
			if _, err := squirrelsync.RunPair(context.Background(), p.laptop, nil,
				squirrelsync.Pair{Volume: p.laptopVol, Destination: drive}, squirrelsync.Options{Init: true}); err != nil {
				t.Fatalf("sync to the drive: %v", err)
			}
			text := filepath.Join(p.laptopVol.Path, "text")
			writeFile(t, text, "draft 4, the newest")
			p.indexLaptop(t)
			if installItsBackup {
				p.installOlderIndex(t, p.backUpIndex(t))
			}

			rep, err := p.restoreFromHub()

			if err != nil {
				t.Fatalf("restore = (%+v, %v)", rep.Transfer, err)
			}
			requireContent(t, text, "draft 4, the newest")
			requireOtherOnHubWarning(t, rep)
		})
	}
}

// TestRestoreAfterAnOlderIndexBringsBackAFileIndexedAsMissing pins that an index
// run which records the file as gone leaves the lost version wanted, and so does
// a sync which follows the install.
func TestRestoreAfterAnOlderIndexBringsBackAFileIndexedAsMissing(t *testing.T) {
	p := newDroppedPair(t)
	p.indexAndPush(t, map[string]string{"text": "draft A", "keep": "kept"})
	older := p.backUpIndex(t)
	p.indexAndPush(t, map[string]string{"text": "draft B, the newest"})
	p.installOlderIndex(t, older)
	text := filepath.Join(p.laptopVol.Path, "text")
	remove(t, text)
	p.indexLaptop(t)
	p.pushOK(t)

	rep, err := p.restoreFromHub()

	if err != nil || len(rep.Warnings) != 0 {
		t.Fatalf("restore = (%+v, %q, %v), want the file back without a warning", rep.Transfer, rep.Warnings, err)
	}
	requireContent(t, text, "draft B, the newest")
}

// TestRestoreAfterAnOlderIndexToAFolderAsksTheVolumeForAMissingFile pins that
// --to asks the volume's folder whether a file recorded as missing is gone:
// another file at its path in the target is named, and the file which an earlier
// restore put there is already correct.
func TestRestoreAfterAnOlderIndexToAFolderAsksTheVolumeForAMissingFile(t *testing.T) {
	p := newDroppedPair(t)
	p.indexAndPush(t, map[string]string{"text": "draft A", "keep": "kept"})
	older := p.backUpIndex(t)
	p.indexAndPush(t, map[string]string{"text": "draft B, the newest"})
	p.installOlderIndex(t, older)
	remove(t, filepath.Join(p.laptopVol.Path, "text"))
	p.indexLaptop(t)
	target := t.TempDir()
	inTarget := filepath.Join(target, "text")
	writeFile(t, inTarget, "a file of its own")
	restore := func(dryRun bool) (squirrelsync.Report, error) {
		return squirrelsync.RestoreFromNode(context.Background(), p.laptop, p.laptopVol, p.node,
			squirrelsync.RestoreOptions{ToPath: target, DryRun: dryRun})
	}

	for _, dryRun := range []bool{true, false} {
		rep, err := restore(dryRun)
		if err == nil || rep.Status != store.RunStatusPartial || len(rep.Transfer.FailedFiles) != 1 || rep.Transfer.FailedFiles[0].Object != "text" {
			t.Fatalf("restore with dry run %v = (%q, %+v, %v), want partial with text failed", dryRun, rep.Status, rep.Transfer, err)
		}
		requireContent(t, inTarget, "a file of its own")
	}

	remove(t, inTarget)
	for range 2 {
		rep, err := restore(false)
		if err != nil || len(rep.Warnings) != 0 {
			t.Fatalf("restore = (%+v, %q, %v), want no warning", rep.Transfer, rep.Warnings, err)
		}
		requireContent(t, inTarget, "draft B, the newest")
	}
}

// TestRestoreAfterAnOlderIndexKeepsAFileWrittenAgain pins that a file which is
// on the disk again after an index run recorded it as missing is left as it is,
// whether that run was before the backup or after the install.
func TestRestoreAfterAnOlderIndexKeepsAFileWrittenAgain(t *testing.T) {
	for name, missingBeforeTheBackup := range map[string]bool{"recorded after the install": false, "recorded before the backup": true} {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.indexAndPush(t, map[string]string{"text": "draft A", "keep": "kept"})
			text := filepath.Join(p.laptopVol.Path, "text")
			if missingBeforeTheBackup {
				remove(t, text)
				p.indexLaptop(t)
			}
			older := p.backUpIndex(t)
			p.indexAndPush(t, map[string]string{"text": "draft B, lost with the index"})
			p.installOlderIndex(t, older)
			if !missingBeforeTheBackup {
				remove(t, text)
				p.indexLaptop(t)
			}
			writeFile(t, text, "draft C, not indexed yet")

			rep, err := p.restoreFromHub()

			if err != nil {
				t.Fatalf("restore = (%+v, %v)", rep.Transfer, err)
			}
			requireContent(t, text, "draft C, not indexed yet")
		})
	}
}

// TestRestoreAfterAnOlderIndexLeavesAMissingFileOut pins that a file recorded as
// missing doesn't come back in a version older than the one the index recorded
// last, or in one the index had seen. Naming it brings back the hub's version.
func TestRestoreAfterAnOlderIndexLeavesAMissingFileOut(t *testing.T) {
	for name, c := range map[string]struct {
		lost    []string
		written string
		named   string
	}{
		"written since the install":          {lost: []string{"draft B"}, written: "draft C", named: "draft B"},
		"back at content the index has seen": {lost: []string{"draft B", "draft A"}, named: "draft A"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.indexAndPush(t, map[string]string{"text": "draft A", "keep": "kept"})
			older := p.backUpIndex(t)
			for _, draft := range c.lost {
				p.indexAndPush(t, map[string]string{"text": draft})
			}
			p.installOlderIndex(t, older)
			text := filepath.Join(p.laptopVol.Path, "text")
			if c.written != "" {
				writeFile(t, text, c.written)
				p.indexLaptop(t)
			}
			remove(t, text)
			p.indexLaptop(t)

			rep, err := p.restoreFromHub()

			if err != nil {
				t.Fatalf("restore = (%+v, %v)", rep.Transfer, err)
			}
			requireAbsent(t, text)
			if warned := strings.Join(rep.Warnings, "\n"); !strings.Contains(warned, `doesn't have, such as "text"`) {
				t.Errorf("warnings = %q, want text named as left out", rep.Warnings)
			}
			if _, err := p.restoreNamed("text"); err != nil {
				t.Fatalf("restore of the name = %v", err)
			}
			requireContent(t, text, c.named)
		})
	}
}

// TestRestoreAfterAnOlderIndexWarnsAboutAVersionFromElsewhere pins that a
// version which the hub's own index or another machine brought back is named,
// and the index's version is taken.
func TestRestoreAfterAnOlderIndexWarnsAboutAVersionFromElsewhere(t *testing.T) {
	for name, bringBack := range map[string]func(t *testing.T, p *droppedPair){
		"the hub's index": func(t *testing.T, p *droppedPair) {
			writeFile(t, filepath.Join(p.hubVol.Path, "text"), "draft A")
			p.indexHub(t)
		},
		"another machine": func(t *testing.T, p *droppedPair) {
			p.desktopSends(t, map[string]string{"text": "draft A"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.indexAndPush(t, map[string]string{"text": "draft A"})
			p.indexAndPush(t, map[string]string{"text": "draft B"})
			older := p.backUpIndex(t)
			p.indexAndPush(t, map[string]string{"text": "draft C, lost with the index"})
			bringBack(t, p)
			p.installOlderIndex(t, older)
			remove(t, filepath.Join(p.laptopVol.Path, "text"))

			rep, err := p.restoreFromHub()

			if err != nil {
				t.Fatalf("restore = (%+v, %v)", rep.Transfer, err)
			}
			requireContent(t, filepath.Join(p.laptopVol.Path, "text"), "draft B")
			requireOtherOnHubWarning(t, rep)
		})
	}
}

// TestRestoreAfterAnOlderIndexTakesAVersionTheHubSawGoAndReturn pins that the
// lost sync which first recorded a version counts, whoever set its status last.
func TestRestoreAfterAnOlderIndexTakesAVersionTheHubSawGoAndReturn(t *testing.T) {
	p := newDroppedPair(t)
	p.indexAndPush(t, map[string]string{"text": "draft A"})
	older := p.backUpIndex(t)
	p.indexAndPush(t, map[string]string{"text": "draft B, lost with the index"})
	onHub := filepath.Join(p.hubVol.Path, "text")
	remove(t, onHub)
	p.indexHub(t)
	writeFile(t, onHub, "draft B, lost with the index")
	p.indexHub(t)
	p.installOlderIndex(t, older)
	remove(t, filepath.Join(p.laptopVol.Path, "text"))

	rep, err := p.restoreFromHub()

	if err != nil || len(rep.Warnings) != 0 {
		t.Fatalf("restore = (%q, %v), want no warning", rep.Warnings, err)
	}
	requireContent(t, filepath.Join(p.laptopVol.Path, "text"), "draft B, lost with the index")
}

// TestRestoreKeepsTheVersionAnotherMachineReplaced pins that where the machine
// holds an older version which another sender put there, the restore leaves the
// newer one on disk and names the file.
func TestRestoreKeepsTheVersionAnotherMachineReplaced(t *testing.T) {
	p := newDroppedPair(t)
	p.indexAndPush(t, map[string]string{"text": "version 1"})
	p.indexAndPush(t, map[string]string{"text": "version 2"})
	desktop := p.anotherSender(t, "desktop")
	writeFile(t, filepath.Join(desktop.laptopVol.Path, "text"), "version 1")
	desktop.indexLaptop(t)
	if rep, err := desktop.push(); err != nil || len(rep.NodeConflicts) != 1 {
		t.Fatalf("sync of the desktop = (%+v, %v), want one conflict", rep, err)
	}
	requireContent(t, filepath.Join(p.hubVol.Path, "text"), "version 1")

	rep, err := p.restoreFromHub()
	if err != nil {
		t.Fatalf("restore = (%+v, %v)", rep, err)
	}
	requireContent(t, filepath.Join(p.laptopVol.Path, "text"), "version 2")
	requireOtherOnHubWarning(t, rep)
}

// TestRestoreKeepsAnEditTheMachineNeverGot pins that a version indexed after
// the last push stays the wanted one: the machine holds the one before it.
func TestRestoreKeepsAnEditTheMachineNeverGot(t *testing.T) {
	p := newDroppedPair(t)
	p.indexAndPush(t, map[string]string{"text": "draft A"})
	p.indexAndPush(t, map[string]string{"text": "draft B"})
	text := filepath.Join(p.laptopVol.Path, "text")
	writeFile(t, text, "draft A")
	p.indexLaptop(t)
	writeFile(t, text, "draft C, never pushed")
	p.indexLaptop(t)
	remove(t, text)

	rep, err := p.restoreFromHub()
	if err == nil || rep.Transfer.Errors != 1 {
		t.Fatalf("restore = (%+v, %v), want the one file named as failed", rep.Transfer, err)
	}
	if got, err := os.ReadFile(text); err == nil {
		t.Errorf("the restore put %q back, an older version than the one indexed", got)
	}
}

// TestRestoreKeepsAnOffloadedVersionTheMachineNeverGot pins the same for a
// file offloaded to another target before a sync could carry it: that sync sent
// no offloaded file.
func TestRestoreKeepsAnOffloadedVersionTheMachineNeverGot(t *testing.T) {
	ctx := context.Background()
	p := newDroppedPair(t)
	p.indexAndPush(t, map[string]string{"text": "draft A"})
	text := filepath.Join(p.laptopVol.Path, "text")
	writeFile(t, text, "draft B, only elsewhere")
	p.indexLaptop(t)
	v, err := p.laptop.GetVolumeByName(ctx, p.laptopVol.Name)
	if err != nil {
		t.Fatal(err)
	}
	row, err := p.laptop.GetByPath(ctx, v.ID, "text")
	if err != nil {
		t.Fatal(err)
	}
	offload, _, err := p.laptop.BeginOffloadRunIfClear(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.laptop.MarkOffloaded(ctx, v.ID, "text", row.ContentID, offload); err != nil {
		t.Fatal(err)
	}
	if err := p.laptop.FinishRun(ctx, offload, store.RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}
	remove(t, text)
	p.indexAndPush(t, map[string]string{"other": "another file"})

	if rep, err := p.restoreFromHub(); err == nil || rep.Transfer.Errors != 1 {
		t.Fatalf("restore = (%+v, %v), want the one file named as failed", rep.Transfer, err)
	}
	if got, err := os.ReadFile(text); err == nil {
		t.Errorf("the restore put %q back, an older version than the one indexed", got)
	}
}

// TestRestoreFromAMachineSaysWhatItReplaced pins the count of replaced files
// for a restore from a machine.
func TestRestoreFromAMachineSaysWhatItReplaced(t *testing.T) {
	p := newDroppedPair(t)
	p.indexAndPush(t, map[string]string{"text": "draft A"})
	text := filepath.Join(p.laptopVol.Path, "text")
	writeFile(t, text, "an edit nobody synced")

	rep, err := p.restoreFromHub()

	want := fmt.Sprintf("replaced 1 file(s) on disk; the old ones are in %s/run-%d/", RestoreHistoryDirName, rep.RunID)
	if err != nil || !slices.Contains(rep.Warnings, want) {
		t.Fatalf("restore = (%q, %v), want %q", rep.Warnings, err, want)
	}
}

// requireOtherOnHubWarning asserts the warning that names text as the one path
// where the hub holds other content.
func requireOtherOnHubWarning(t *testing.T, rep squirrelsync.Report) {
	t.Helper()
	all := strings.Join(rep.Warnings, "\n")
	for _, want := range []string{"hub holds other content", "1 path(s)", `"text"`, "this index's version was taken", "on the disk of hub"} {
		if !strings.Contains(all, want) {
			t.Errorf("warnings = %q, want %q in them", rep.Warnings, want)
		}
	}
}

func requireContent(t *testing.T, abs, want string) {
	t.Helper()
	if got, err := os.ReadFile(abs); err != nil || string(got) != want {
		t.Errorf("%s = (%q, %v), want %q", filepath.Base(abs), got, err, want)
	}
}

func (p *droppedPair) indexAndPush(t *testing.T, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		writeFile(t, filepath.Join(p.laptopVol.Path, rel), content)
	}
	p.indexLaptop(t)
	p.pushOK(t)
}

func (p *droppedPair) backUpIndex(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "backup.db")
	if err := p.laptop.Backup(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	return path
}

func (p *droppedPair) installIndex(t *testing.T, path string) {
	t.Helper()
	s, err := store.OpenWithOptions(path, store.OpenOptions{NodeName: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	p.laptop = s
}

// installOlderIndex makes the backup the laptop's index as `db restore` does.
func (p *droppedPair) installOlderIndex(t *testing.T, backup string) {
	t.Helper()
	installed := filepath.Join(t.TempDir(), "installed.db")
	if _, err := store.PrepareSnapshotInstall(context.Background(), backup, installed, "test"); err != nil {
		t.Fatal(err)
	}
	p.installIndex(t, installed)
}

func (p *droppedPair) restoreFromHub() (squirrelsync.Report, error) {
	return squirrelsync.RestoreFromNode(context.Background(), p.laptop, p.laptopVol, p.node,
		squirrelsync.RestoreOptions{InPlace: true})
}
