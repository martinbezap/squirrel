package status

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// pushedOnce is a volume with one finished push to the destination usb.
type pushedOnce struct {
	t        *testing.T
	s        *store.Store
	cfg      *config.Config
	volumeID int64
}

func newPushedOnce(t *testing.T) pushedOnce {
	t.Helper()
	s := setupStore(t)
	root, _ := indexTree(t, s, "photos")
	v, err := s.GetVolumeByName(context.Background(), "photos")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	recordSuccessfulSync(t, s, v.ID, "usb")
	cfg := cfgFor("photos", root, []string{"usb"}, nil, []string{"usb"}, nil)
	return pushedOnce{t: t, s: s, cfg: cfg, volumeID: v.ID}
}

// begin records a push to usb and leaves its run open.
func (p pushedOnce) begin() int64 {
	p.t.Helper()
	id, blocker, err := p.s.BeginSyncRunIfClear(context.Background(), store.SyncRunSpec{VolumeID: p.volumeID, Destination: "usb"})
	if err != nil || blocker != nil {
		p.t.Fatalf("BeginSyncRunIfClear: err=%v blocker=%+v", err, blocker)
	}
	return id
}

func (p pushedOnce) target() (TargetStatus, Level) {
	p.t.Helper()
	rep, err := Build(context.Background(), p.s, p.cfg)
	if err != nil {
		p.t.Fatalf("Build: %v", err)
	}
	return rep.Volumes[0].Targets[0], rep.Level()
}

// mark stands for a sync that works, as sync.RunPair marks one.
func (p pushedOnce) mark() io.Closer {
	p.t.Helper()
	working, err := p.s.ShareSyncing()
	if err != nil {
		p.t.Fatalf("ShareSyncing: %v", err)
	}
	p.t.Cleanup(func() { _ = working.Close() })
	return working
}

func (p pushedOnce) want(level Level, state, line string) {
	p.t.Helper()
	tg, got := p.target()
	if got != level || StateLabel(tg) != state || InterruptedLabel("photos", tg) != line {
		p.t.Errorf("level = %v, state %q, line %q; want %v, %q, %q",
			got, StateLabel(tg), InterruptedLabel("photos", tg), level, state, line)
	}
}

const nextSync = "usb: a sync was interrupted before it finished: run `squirrel sync photos --to usb`"

func failThenSync(runID int64) string {
	return fmt.Sprintf("usb: a sync was interrupted before it finished: run `squirrel runs fail %d`, then `squirrel sync photos --to usb`", runID)
}

func TestAPushThatNeverFinishedHoldsTheTargetAtAmber(t *testing.T) {
	p := newPushedOnce(t)
	open := p.begin()
	p.want(LevelWarn, "interrupted", failThenSync(open))

	if _, err := p.s.AbortRunningRuns(context.Background(), "killed"); err != nil {
		t.Fatalf("AbortRunningRuns: %v", err)
	}
	p.want(LevelWarn, "interrupted", nextSync)

	recordSuccessfulSync(t, p.s, p.volumeID, "usb")
	p.want(LevelOK, "ok", "")
}

func TestAPushAtWorkChangesNothing(t *testing.T) {
	p := newPushedOnce(t)
	working := p.mark()
	open := p.begin()
	p.want(LevelOK, "ok", "")

	if err := working.Close(); err != nil {
		t.Fatal(err)
	}
	p.want(LevelWarn, "interrupted", failThenSync(open))
}

// A push that runs after an aborted one leaves the target amber until it has
// succeeded.
func TestAnAbortedPushStandsWhileTheNextOneRuns(t *testing.T) {
	p := newPushedOnce(t)
	p.begin()
	if _, err := p.s.AbortRunningRuns(context.Background(), "killed"); err != nil {
		t.Fatalf("AbortRunningRuns: %v", err)
	}
	p.mark()
	next := p.begin()
	p.want(LevelWarn, "interrupted", nextSync)

	if err := p.s.FinishRun(context.Background(), next, store.RunStatusSuccess, "", 3); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	p.want(LevelOK, "ok", "")
}

func TestAFailedPushKeepsItsWordAheadOfAnInterruptedOne(t *testing.T) {
	p := newPushedOnce(t)
	if err := p.s.FinishRun(context.Background(), p.begin(), store.RunStatusFailed, "disk full", 0); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	open := p.begin()
	p.want(LevelCritical, "failed", failThenSync(open))
}

// A probe that can't be made leaves a running push counting as at work.
func TestARunningPushCountsAsWorkingWhereTheLockCantBeTaken(t *testing.T) {
	p := newPushedOnce(t)
	p.begin()
	database, err := filepath.EvalSymlinks(p.s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing", "lock"), database+".syncing.lock"); err != nil {
		t.Fatal(err)
	}
	p.want(LevelOK, "ok", "")
}

func TestAnInboundPushLeftRunningIsNoInterruptedPushOfThisNode(t *testing.T) {
	p := newPushedOnce(t)
	peer, err := p.s.GetOrCreateOriginNode(context.Background(), "usb")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.s.BeginPeerSyncRun(context.Background(), p.volumeID, peer.ID, 1, "usb"); err != nil {
		t.Fatal(err)
	}
	p.want(LevelOK, "ok", "")
}

func TestAnInterruptedPushToAMachineCounts(t *testing.T) {
	p := newPushedOnce(t)
	p.cfg = cfgFor("photos", p.cfg.Volumes["photos"].Path, []string{"usb"}, nil, nil, []string{"usb"})
	recordPeerSync(t, p.s, p.volumeID, "usb")
	peer, err := p.s.GetOrCreateOriginNode(context.Background(), "usb")
	if err != nil {
		t.Fatal(err)
	}
	open, _, err := p.s.BeginSyncRunIfClear(context.Background(), store.SyncRunSpec{
		VolumeID: p.volumeID, Destination: "usb", PeerNodeID: sql.NullInt64{Int64: peer.ID, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	p.want(LevelWarn, "interrupted", failThenSync(open))
}
