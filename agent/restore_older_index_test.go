package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
	squirrelsync "github.com/mbertschler/squirrel/sync"
)

// TestRestoreAfterAnOlderIndexNamesWhatTheMachineHoldsElse pins that a file
// which went back to earlier content, and two swapped files, are wanted in the
// index's version, and that the restore names them. The swapped files come back
// that way; the machine can't send the undone one.
func TestRestoreAfterAnOlderIndexNamesWhatTheMachineHoldsElse(t *testing.T) {
	p := newDroppedPair(t)
	p.indexAndPush(t, map[string]string{"text": "draft A"})
	p.indexAndPush(t, map[string]string{"text": "draft B, a mistake", "x": "content X", "y": "content Y"})
	older := p.backUpIndex(t)
	p.indexAndPush(t, map[string]string{"text": "draft A", "x": "content Y", "y": "content X"})
	p.installIndex(t, older)
	for _, rel := range []string{"text", "x", "y"} {
		remove(t, filepath.Join(p.laptopVol.Path, rel))
	}

	rep, err := p.restoreFromHub()
	if err == nil || rep.Transfer.Errors != 1 || rep.Transfer.FailedFiles[0].Object != "text" {
		t.Fatalf("restore = (%+v, %v), want the undone file named as failed", rep.Transfer, err)
	}
	requireOtherOnHubWarning(t, rep, `3 path(s)`, `"text", "x", "y"`)
	requireContent(t, filepath.Join(p.laptopVol.Path, "x"), "content X")
	requireContent(t, filepath.Join(p.laptopVol.Path, "y"), "content Y")
	if got, err := os.ReadFile(filepath.Join(p.laptopVol.Path, "text")); err == nil {
		t.Errorf("the restore put %q back, another version than the one indexed", got)
	}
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
	requireOtherOnHubWarning(t, rep, `1 path(s)`, `"text"`)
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

func requireOtherOnHubWarning(t *testing.T, rep squirrelsync.Report, count, names string) {
	t.Helper()
	all := strings.Join(rep.Warnings, "\n")
	for _, want := range []string{"hub holds other content", count, names, "this index's version was taken", "on the disk of hub"} {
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

func (p *droppedPair) restoreFromHub() (squirrelsync.Report, error) {
	return squirrelsync.RestoreFromNode(context.Background(), p.laptop, p.laptopVol, p.node,
		squirrelsync.RestoreOptions{InPlace: true})
}
