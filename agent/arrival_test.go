//go:build unix

package agent

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

func (f *preStageFixture) requireUnlisted(t *testing.T, rel string) {
	t.Helper()
	if row, err := f.store.GetByPath(context.Background(), f.volID, rel); !store.IsNotFound(err) {
		t.Errorf("%s is listed as (%s, %v), want no row", rel, row.Status, err)
	}
}

// TestAFileIsListedAsItLands pins that an uploaded file and a copy of content
// this machine had are listed before the sync ends.
func TestAFileIsListedAsItLands(t *testing.T) {
	f := newPreStageFixture(t)
	f.seedIndexedFile(t, context.Background(), "own.txt", []byte("held already"))
	runID := f.begin(t)
	req := syncproto.PlanRequest{ReceiverRunID: runID, Entries: []syncproto.IndexEntry{
		planEntry("copy.txt", "held already"), planEntry("new.txt", "new"),
	}}
	if code, body := call(t, f.srv, "/v1/sync/plan", req); code != http.StatusOK {
		t.Fatalf("plan = %d (%s)", code, body)
	}
	if _, err := f.store.GetByPath(context.Background(), f.volID, "copy.txt"); err != nil {
		t.Errorf("the copy is not listed: %v", err)
	}
	f.requireUnlisted(t, "new.txt")
	if code, body := putContent(t, f.srv, runID, blakeHex([]byte("new")), []byte("new")); code != http.StatusOK {
		t.Fatalf("upload = %d (%s)", code, body)
	}
	if row, err := f.store.GetByPath(context.Background(), f.volID, "new.txt"); err != nil || row.FirstSeenRunID != runID {
		t.Errorf("the upload is listed as (%+v, %v), want it delivered by run %d", row, err, runID)
	}
}

// TestAVerifiedLossTakesTheRowOut pins that a file which arrived and is gone or
// changed when it is verified, or which the sender reports failed, leaves no row
// that says the sender's bytes are there.
func TestAVerifiedLossTakesTheRowOut(t *testing.T) {
	ends := map[string]func(t *testing.T, f *preStageFixture, runID int64){
		"at verify": func(t *testing.T, f *preStageFixture, runID int64) {
			req := syncproto.VerifyRequest{ReceiverRunID: runID}
			if code, body := call(t, f.srv, "/v1/sync/verify", req); code != http.StatusOK {
				t.Fatalf("verify = %d (%s)", code, body)
			}
		},
		"named as failed at close": func(t *testing.T, f *preStageFixture, runID int64) {
			req := syncproto.CloseRequest{ReceiverRunID: runID, Status: store.RunStatusPartial, FailedPaths: []string{landedPath}}
			if code, body := call(t, f.srv, "/v1/sync/close", req); code != http.StatusOK {
				t.Fatalf("close = %d (%s)", code, body)
			}
		},
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			f := newPreStageFixture(t)
			runID, abs := f.arrive(t, plannedMtimeNs)
			remove(t, abs)

			end(t, f, runID)

			f.requireUnlisted(t, landedPath)
		})
	}
}

// TestAnEditOfARenameFromADroppedSyncReplaces pins that a file which the hub
// copied for a rename, in a sync which dropped, is listed as the sender's: an
// index of the hub leaves it so, and the sender's next edit replaces it.
func TestAnEditOfARenameFromADroppedSyncReplaces(t *testing.T) {
	const renamed = "docs/renamed.txt"
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	if err := os.Rename(filepath.Join(p.laptopVol.Path, droppedPath), filepath.Join(p.laptopVol.Path, renamed)); err != nil {
		t.Fatal(err)
	}
	p.indexLaptop(t)
	p.loseVerify.Store(true)
	if _, err := p.push(); err == nil {
		t.Fatal("the sync went through a lost connection")
	}
	p.indexHub(t)
	p.laptopHas(t, map[string]string{renamed: secondVersion})

	rep := p.pushOK(t)

	if len(rep.NodeConflicts)+len(rep.NodeContested) != 0 {
		t.Errorf("the edit = %+v %+v, want no conflict", rep.NodeConflicts, rep.NodeContested)
	}
	p.requireSenders(t, renamed, secondVersion)
}

// TestAnEditAfterAKilledHubAgentReplaces pins that the files which arrived
// before the hub's agent was killed are listed as the sender's, whatever an index
// finds afterwards.
func TestAnEditAfterAKilledHubAgentReplaces(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"a.txt": firstVersion, "b.txt": secondVersion})
	p.dropAfterUpload.Store(true)
	if _, err := p.push(); err == nil {
		t.Fatal("the sync went through a lost connection")
	}
	p.dropAfterUpload.Store(false)
	p.lost.Store(false)
	p.restartAgent(t)
	p.indexHub(t)
	p.pushOK(t)
	p.laptopHas(t, map[string]string{"a.txt": thirdVersion, "b.txt": thirdVersion + "!"})

	rep := p.pushOK(t)

	if len(rep.NodeConflicts)+len(rep.NodeContested) != 0 {
		t.Errorf("the edits = %+v %+v, want no conflict", rep.NodeConflicts, rep.NodeContested)
	}
	p.requireSenders(t, "a.txt", thirdVersion)
	p.requireSenders(t, "b.txt", thirdVersion+"!")
}

// TestAHubEditAfterAVerifiedArrivalStaysTheHubs pins that a file edited on the
// hub after it landed, found by verify, meets a conflict at the sender's next
// version although no later call of that sync put it aside.
func TestAHubEditAfterAVerifiedArrivalStaysTheHubs(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.edit(t, secondVersion)
	p.onHub(atVerify, func() {
		p.writeOnHub(t, hubEdit)
		p.loseVerify.Store(true)
	})
	if _, err := p.push(); err == nil {
		t.Fatal("the sync went through a lost connection")
	}

	p.requireConflict(t, p.send(t, thirdVersion), thirdVersion, hubEdit)
}

// TestAnUploadAfterItsRunEndedStaysOut pins that an upload whose run was ended
// from outside fails and leaves nothing at its path, listed or not.
func TestAnUploadAfterItsRunEndedStaysOut(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	runID := f.begin(t)
	f.plan(t, runID, "late.txt")
	if err := f.store.FinishRun(ctx, runID, store.RunStatusFailed, "ended by hand", 0); err != nil {
		t.Fatal(err)
	}

	code, body := putContent(t, f.srv, runID, blakeHex([]byte("late.txt")), []byte("late.txt"))

	if code != http.StatusInternalServerError {
		t.Errorf("upload = %d (%s), want 500", code, body)
	}
	if _, err := os.Lstat(filepath.Join(f.vol.Path, "late.txt")); !os.IsNotExist(err) {
		t.Errorf("the upload was put in place: %v", err)
	}
	f.requireUnlisted(t, "late.txt")
}

func TestACloseOfAnEndedRunLeavesTheWatermark(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	sess := f.newSession()
	if err := f.store.FinishRun(ctx, f.recvRun, store.RunStatusFailed, "ended by hand", 0); err != nil {
		t.Fatal(err)
	}
	before, beforeErr := f.store.GetPeerSyncState(ctx, f.volID, f.peerID)

	if _, err := f.router.closeSession(ctx, sess, store.RunStatusSuccess, nil); err == nil {
		t.Error("the close of an ended run succeeded")
	}
	after, afterErr := f.store.GetPeerSyncState(ctx, f.volID, f.peerID)
	if after.LastSharedRunID != before.LastSharedRunID || store.IsNotFound(afterErr) != store.IsNotFound(beforeErr) {
		t.Errorf("watermark = %v (%v), want it unchanged from %v (%v)", after.LastSharedRunID, afterErr, before.LastSharedRunID, beforeErr)
	}
}
