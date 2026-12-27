package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mbertschler/squirrel/store"
	squirrelsync "github.com/mbertschler/squirrel/sync"
)

// TestRestoreAfterAnOlderIndexBringsTheNewerVersions pins that a file which
// went back to earlier content, and two swapped files, come back from a machine
// in the version it has, though the older index knows that content.
func TestRestoreAfterAnOlderIndexBringsTheNewerVersions(t *testing.T) {
	p := newDroppedPair(t)
	p.indexAndPush(t, map[string]string{"text": "draft A", "x": "content X", "y": "content Y"})
	p.indexAndPush(t, map[string]string{"text": "draft B, a mistake"})
	older := p.backUpIndex(t)
	newest := map[string]string{"text": "draft A", "x": "content Y", "y": "content X"}
	p.indexAndPush(t, newest)
	p.installIndex(t, older)
	for rel := range newest {
		remove(t, filepath.Join(p.laptopVol.Path, rel))
	}

	rep, err := p.restoreFromHub()
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("restore = (%+v, %v)", rep, err)
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("warnings = %q, want none: no file was on disk", rep.Warnings)
	}
	for rel, want := range newest {
		if got, err := os.ReadFile(filepath.Join(p.laptopVol.Path, rel)); err != nil || string(got) != want {
			t.Errorf("%s = (%q, %v), want %q", rel, got, err, want)
		}
	}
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
