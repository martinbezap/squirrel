package agent

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
	squirrelsync "github.com/mbertschler/squirrel/sync"
)

const newPath = "docs/new.txt"

// TestSyncSucceedsForAGoneFileTheHubHas pins that a file which is gone from
// disk, and which the last successful sync carried, is named and left to the
// hub, and that the run still proves the files it sent.
func TestSyncSucceedsForAGoneFileTheHubHas(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.writeAndIndex(t, newPath, "new")
	remove(t, p.onLaptop(droppedPath))

	rep, err := p.push()
	requireGoneNamed(t, rep, err)
	if rep.AlreadyCorrect != 0 {
		t.Errorf("already correct = %d, want the gone file not counted", rep.AlreadyCorrect)
	}
	p.requireHubHolds(t, firstVersion)
	if got := p.offloadOne(t, newPath, false); got != offload.OutcomeOffloaded {
		t.Errorf("offload of the new file = %v, want it freed", got)
	}
}

// TestSyncSucceedsForAGoneFileAfterAPartialIndex pins the same, sync after
// sync, where a folder that can't be read keeps every index partial, so the
// gone file is never marked as missing.
func TestSyncSucceedsForAGoneFileAfterAPartialIndex(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	locked := p.onLaptop("locked")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	remove(t, p.onLaptop(droppedPath))

	for _, added := range []string{newPath, "docs/newer.txt"} {
		writeFile(t, p.onLaptop(added), added)
		rep, err := index.Index(context.Background(), p.laptop, p.laptopVol.Path, index.Options{Name: p.laptopVol.Name})
		if err != nil || rep.Errors == 0 {
			t.Fatalf("index = (%+v, %v), want it partial", rep, err)
		}
		pushed, err := p.push()
		requireGoneNamed(t, pushed, err)
	}
	p.requireHubHolds(t, firstVersion)
}

// TestOffloadKeepsANewFileThatWasAwayDuringASync pins that a file no sync
// carried keeps the run partial, is not offloaded once it is back, and goes to
// the hub with the next sync.
func TestOffloadKeepsANewFileThatWasAwayDuringASync(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.writeAndIndex(t, newPath, "new")
	away := filepath.Join(t.TempDir(), "away")
	if err := os.Rename(p.onLaptop(newPath), away); err != nil {
		t.Fatal(err)
	}
	if rep, err := p.push(); err != nil || rep.Status != store.RunStatusPartial {
		t.Fatalf("sync = (%q, %v), want partial", rep.Status, err)
	}
	if err := os.Rename(away, p.onLaptop(newPath)); err != nil {
		t.Fatal(err)
	}

	for _, trustLastSync := range []bool{false, true} {
		if got := p.offloadOne(t, newPath, trustLastSync); got != offload.OutcomeNotDurable {
			t.Errorf("offload trusting the last sync %v = %v, want the file kept as not durable", trustLastSync, got)
		}
	}
	p.pushOK(t)
	requireContent(t, filepath.Join(p.hubVol.Path, newPath), "new")
}

// TestOnlyASuccessfulSyncCarriesAFile pins that a later run which ended any
// other way says nothing about what the hub has.
func TestOnlyASuccessfulSyncCarriesAFile(t *testing.T) {
	cases := map[string]string{
		store.RunStatusSuccess: store.RunStatusSuccess,
		store.RunStatusPartial: store.RunStatusPartial,
		store.RunStatusFailed:  store.RunStatusPartial,
		store.RunStatusAborted: store.RunStatusPartial,
	}
	for ended, want := range cases {
		t.Run(ended, func(t *testing.T) {
			p := newDroppedPair(t)
			p.send(t, firstVersion)
			p.writeAndIndex(t, newPath, "new")
			p.recordSync(t, ended)
			remove(t, p.onLaptop(newPath))

			if rep, err := p.push(); err != nil || rep.Status != want {
				t.Errorf("sync = (%q %q, %v), want %s", rep.Status, rep.Warnings, err, want)
			}
		})
	}
}

// TestSyncStaysPartialForAGoneFileThatChangedSince pins that a row which
// changed after the last successful sync is not counted as carried by it.
func TestSyncStaysPartialForAGoneFileThatChangedSince(t *testing.T) {
	cases := map[string]func(t *testing.T, p *droppedPair){
		"marked missing and back": func(t *testing.T, p *droppedPair) {
			remove(t, p.onLaptop(droppedPath))
			p.indexLaptop(t)
			p.edit(t, firstVersion)
		},
		"other content": func(t *testing.T, p *droppedPair) {
			p.edit(t, secondVersion)
		},
		"back to an earlier version": func(t *testing.T, p *droppedPair) {
			p.send(t, secondVersion)
			p.edit(t, firstVersion)
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.send(t, firstVersion)
			change(t, p)
			p.writeAndIndex(t, newPath, "new")
			remove(t, p.onLaptop(droppedPath))

			rep, err := p.push()
			requireGoneFailed(t, rep, err)
		})
	}
}

// TestSyncStaysPartialForAGoneFileCommittedDuringThePush pins that a row which
// a run still open at the start of the last push recorded is not counted as
// carried by it.
func TestSyncStaysPartialForAGoneFileCommittedDuringThePush(t *testing.T) {
	ctx := context.Background()
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	volID := p.laptopVolumeID(t)
	desktop, err := p.laptop.GetOrCreatePeerNode(ctx, "desktop", "https://desktop.invalid", true)
	if err != nil {
		t.Fatal(err)
	}
	received, err := p.laptop.BeginPeerSyncRun(ctx, volID, desktop.ID, 1, "desktop")
	if err != nil {
		t.Fatal(err)
	}
	p.pushOK(t)
	sum := blake3.Sum256([]byte("new"))
	row := store.FileRow{VolumeID: volID, Path: newPath, Blake3: sum[:], SizeBytes: 3, MtimeNs: store.NowNs(),
		Status: store.StatusPresent, FirstSeenRunID: received, LastSeenRunID: received, IndexedAtNs: store.NowNs()}
	if err := p.laptop.Upsert(ctx, row, nil); err != nil {
		t.Fatal(err)
	}
	if err := p.laptop.FinishRun(ctx, received, store.RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}

	rep, err := p.push()
	if err != nil || rep.Status != store.RunStatusPartial {
		t.Fatalf("sync = (%q %q, %v), want partial", rep.Status, rep.Warnings, err)
	}
}

// TestSyncStaysPartialForAGoneFileAfterAnOlderIndex pins that an index which
// was installed from an older copy, and so has no proof about the hub, never
// counts a file as carried: the hub may hold a newer version.
func TestSyncStaysPartialForAGoneFileAfterAnOlderIndex(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	snapshot := p.backUpIndex(t)
	p.send(t, secondVersion)
	installed := filepath.Join(t.TempDir(), "installed.db")
	if _, err := store.PrepareSnapshotInstall(context.Background(), snapshot, installed, "test"); err != nil {
		t.Fatal(err)
	}
	p.installIndex(t, installed)
	remove(t, p.onLaptop(droppedPath))

	rep, err := p.push()
	requireGoneFailed(t, rep, err)
	p.requireHubHolds(t, secondVersion)
}

func requireGoneNamed(t *testing.T, rep squirrelsync.Report, err error) {
	t.Helper()
	if err != nil || rep.Status != store.RunStatusSuccess || rep.Transfer.Errors != 0 {
		t.Fatalf("sync = (%q %+v, %v), want success", rep.Status, rep.Transfer, err)
	}
	requireAdviceOnce(t, rep)
	all := strings.Join(rep.Warnings, "\n")
	for _, want := range []string{"1 file(s)", `"` + droppedPath + `"`} {
		if !strings.Contains(all, want) {
			t.Errorf("warnings = %q, want %s in them", rep.Warnings, want)
		}
	}
}

func requireGoneFailed(t *testing.T, rep squirrelsync.Report, err error) {
	t.Helper()
	if err != nil || rep.Status != store.RunStatusPartial {
		t.Fatalf("sync = (%q %q, %v), want partial", rep.Status, rep.Warnings, err)
	}
	if len(rep.Transfer.FailedFiles) != 1 || rep.Transfer.FailedFiles[0].Object != droppedPath {
		t.Fatalf("transfer = %+v, want the gone file named as failed", rep.Transfer)
	}
}

func (p *droppedPair) onLaptop(rel string) string {
	return filepath.Join(p.laptopVol.Path, rel)
}

func (p *droppedPair) writeAndIndex(t *testing.T, rel, content string) {
	t.Helper()
	writeFile(t, p.onLaptop(rel), content)
	p.indexLaptop(t)
}

func (p *droppedPair) laptopVolumeID(t *testing.T) int64 {
	t.Helper()
	v, err := p.laptop.GetVolumeByName(context.Background(), p.laptopVol.Name)
	if err != nil {
		t.Fatal(err)
	}
	return v.ID
}

// recordSync records a sync to the hub which ended with status and sent nothing.
func (p *droppedPair) recordSync(t *testing.T, status string) {
	t.Helper()
	ctx := context.Background()
	hub, err := p.laptop.GetNodeByName(ctx, p.node.Name)
	if err != nil {
		t.Fatal(err)
	}
	run, blocker, err := p.laptop.BeginSyncRunIfClear(ctx, store.SyncRunSpec{VolumeID: p.laptopVolumeID(t),
		Destination: p.node.Name, PeerNodeID: sql.NullInt64{Int64: hub.ID, Valid: true}})
	if err != nil || blocker != nil {
		t.Fatalf("begin sync = (%+v, %v)", blocker, err)
	}
	if err := p.laptop.FinishRun(ctx, run, status, "", 0); err != nil {
		t.Fatal(err)
	}
}

func (p *droppedPair) offloadOne(t *testing.T, rel string, trustLastSync bool) offload.Outcome {
	t.Helper()
	opts := offload.Options{Name: p.laptopVol.Name, Paths: []string{rel}, Require: []string{p.node.Name},
		Machines: map[string]offload.AskHeld{p.node.Name: squirrelsync.HeldAsker(p.node)}}
	if trustLastSync {
		opts.TrustLastSync = func([]offload.Unlooked) {}
	}
	rep, err := offload.Offload(context.Background(), p.laptop, p.laptopVol.Path, opts)
	if err != nil || len(rep.Results) != 1 {
		t.Fatalf("offload = (%+v, %v)", rep, err)
	}
	return rep.Results[0].Outcome
}
