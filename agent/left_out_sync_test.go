package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
	squirrelsync "github.com/mbertschler/squirrel/sync"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// TestSyncSendsOnlyWhatTheDiskHolds pins that a sync names no file to the hub
// whose indexed bytes this disk can't deliver, so the hub keeps its version,
// and that neither side counts such a run as a success.
func TestSyncSendsOnlyWhatTheDiskHolds(t *testing.T) {
	cases := map[string]struct {
		change func(t *testing.T, abs string)
		sent   bool
		empty  bool
	}{
		"deleted":               {change: remove},
		"an older copy":         {change: func(t *testing.T, abs string) { writeFile(t, abs, firstVersion) }},
		"other bytes, one size": {change: func(t *testing.T, abs string) { writeFile(t, abs, strings.ToUpper(secondVersion)) }},
		"a symbolic link": {change: func(t *testing.T, abs string) {
			elsewhere := filepath.Join(t.TempDir(), "elsewhere")
			writeFile(t, elsewhere, secondVersion)
			remove(t, abs)
			if err := os.Symlink(elsewhere, abs); err != nil {
				t.Fatal(err)
			}
		}},
		"only its time changed":                {sent: true, change: touch},
		"indexed empty, only its time changed": {empty: true, sent: true, change: touch},
		"indexed empty, has content now": {empty: true, change: func(t *testing.T, abs string) {
			writeFile(t, abs, "written after the index")
		}},
		"appended to": {sent: true, change: func(t *testing.T, abs string) { writeFile(t, abs, secondVersion+" and more") }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.send(t, firstVersion)
			indexed := secondVersion
			if tc.empty {
				indexed = ""
			}
			p.edit(t, indexed)
			tc.change(t, filepath.Join(p.laptopVol.Path, droppedPath))
			durable := p.durableOnHub(t)

			rep, err := p.push()
			if err != nil {
				t.Fatal(err)
			}
			if tc.sent {
				if rep.Status != store.RunStatusSuccess {
					t.Fatalf("sync = %q %+v, want success", rep.Status, rep.Transfer)
				}
				p.requireHubHolds(t, indexed)
				return
			}
			p.requireHubHolds(t, firstVersion)
			if rep.Status != store.RunStatusPartial || rep.AlreadyCorrect != 0 {
				t.Errorf("status %q with %d already correct, want partial and none", rep.Status, rep.AlreadyCorrect)
			}
			if rep.Transfer.Errors != 1 || len(rep.Transfer.FailedFiles) != 1 || rep.Transfer.FailedFiles[0].Object != droppedPath {
				t.Fatalf("transfer = %+v, want the one file named", rep.Transfer)
			}
			requireAdviceOnce(t, rep)
			if got := p.durableOnHub(t); !slices.Equal(got, durable) {
				t.Errorf("durable on the hub = %+v, want it unchanged at %+v", got, durable)
			}
			run, err := p.hub.GetRun(context.Background(), rep.NodeReceiverRunID)
			if err != nil || run.Status != store.RunStatusPartial {
				t.Errorf("the hub's run = (%q, %v), want partial", run.Status, err)
			}
		})
	}
}

// TestSyncGivesTheAdviceOnce pins that the commands which deal with left-out
// files come once per sync, however many files are left out.
func TestSyncGivesTheAdviceOnce(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	for _, rel := range []string{"one", "two"} {
		writeFile(t, filepath.Join(p.laptopVol.Path, rel), "indexed, never sent")
	}
	p.indexLaptop(t)
	for _, rel := range []string{"one", "two"} {
		remove(t, filepath.Join(p.laptopVol.Path, rel))
	}

	rep, err := p.push()
	if err != nil || rep.Transfer.Errors != 2 {
		t.Fatalf("sync = (%+v, %v), want two files left out", rep.Transfer, err)
	}
	requireAdviceOnce(t, rep)
	for _, f := range rep.Transfer.FailedFiles {
		if strings.Contains(f.Message, "squirrel") {
			t.Errorf("%s: message %q repeats the advice", f.Object, f.Message)
		}
	}
}

func requireAdviceOnce(t *testing.T, rep squirrelsync.Report) {
	t.Helper()
	all := strings.Join(rep.Warnings, "\n")
	for _, want := range []string{"`squirrel index pics`", "`squirrel restore pics --from hub --in-place`"} {
		if strings.Count(all, want) != 1 {
			t.Errorf("warnings = %q, want %s once", rep.Warnings, want)
		}
	}
}

// TestOffloadKeepsAFileTheSyncLeftOut pins that the records of this machine
// never count a left-out file as held by the hub, whatever the hub answers.
func TestOffloadKeepsAFileTheSyncLeftOut(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	abs := filepath.Join(p.laptopVol.Path, "docs", "later.txt")
	writeFile(t, abs, "written after the first sync")
	p.indexLaptop(t)
	away := filepath.Join(t.TempDir(), "away")
	if err := os.Rename(abs, away); err != nil {
		t.Fatal(err)
	}
	if rep, err := p.push(); err != nil || rep.Status != store.RunStatusPartial {
		t.Fatalf("sync = (%q, %v), want partial", rep.Status, err)
	}
	if err := os.Rename(away, abs); err != nil {
		t.Fatal(err)
	}

	rep, err := offload.Offload(context.Background(), p.laptop, p.laptopVol.Path, offload.Options{
		Name: p.laptopVol.Name, Paths: []string{"docs/later.txt"}, Require: []string{p.node.Name},
		Machines: map[string]offload.AskHeld{p.node.Name: func(_ context.Context, req syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
			answers := make([]syncproto.HeldAnswer, len(req.Files))
			for i := range answers {
				answers[i].Held = true
			}
			return answers, nil
		}},
	})
	if err != nil || len(rep.Results) != 1 || rep.Results[0].Outcome != offload.OutcomeNotDurable {
		t.Fatalf("offload = (%+v, %v), want the file kept as not durable", rep.Results, err)
	}
	if _, err := os.Lstat(abs); err != nil {
		t.Fatalf("offload deleted the file: %v", err)
	}
}

// TestSyncRefusesAFolderWithoutItsMarker pins that a folder which may not be
// the volume's sends nothing to a machine.
func TestSyncRefusesAFolderWithoutItsMarker(t *testing.T) {
	cases := map[string]func(t *testing.T, root string){
		"missing": func(t *testing.T, root string) { remove(t, volmark.Path(root)) },
		"of another volume": func(t *testing.T, root string) {
			if err := volmark.Write(root, volmark.Marker{Volume: "music"}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.send(t, firstVersion)
			p.edit(t, secondVersion)
			spoil(t, p.laptopVol.Path)

			rep, err := p.push()
			if err == nil || !strings.Contains(err.Error(), "marker") || rep.NodeReceiverRunID != 0 {
				t.Fatalf("sync = (%+v, %v), want it refused over the marker", rep, err)
			}
			p.requireHubHolds(t, firstVersion)
		})
	}
}

func (p *droppedPair) durableOnHub(t *testing.T) []store.DestinationRunID {
	t.Helper()
	ctx := context.Background()
	v, err := p.laptop.GetVolumeByName(ctx, p.laptopVol.Name)
	if err != nil {
		t.Fatal(err)
	}
	components, err := p.laptop.ListDestinationRunIDs(ctx, v.ID, p.node.Name)
	if err != nil {
		t.Fatal(err)
	}
	return components
}

func writeFile(t *testing.T, abs, content string) {
	t.Helper()
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
