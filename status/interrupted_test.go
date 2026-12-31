package status

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/store/storetest"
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

// begin records a push to usb by this process, which works on it.
func (p pushedOnce) begin() int64 {
	p.t.Helper()
	return p.beginOn(p.s)
}

// beginKilled records a push to usb by a process that is gone before it ends it.
func (p pushedOnce) beginKilled() {
	p.t.Helper()
	other, err := store.Open(p.s.Path())
	if err != nil {
		p.t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = other.Close() }()
	p.beginOn(other)
}

func (p pushedOnce) beginOn(s *store.Store) int64 {
	p.t.Helper()
	id, blocker, err := s.BeginSyncRunIfClear(context.Background(), store.SyncRunSpec{VolumeID: p.volumeID, Destination: "usb"})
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

func (p pushedOnce) want(level Level, state, line string) {
	p.t.Helper()
	tg, got := p.target()
	if got != level || StateLabel(tg) != state || InterruptedLabel("photos", tg) != line {
		p.t.Errorf("level = %v, state %q, line %q; want %v, %q, %q",
			got, StateLabel(tg), InterruptedLabel("photos", tg), level, state, line)
	}
}

const nextSync = "usb: a sync was interrupted before it finished: run `squirrel sync photos --to usb`"

func TestAPushThatNeverFinishedHoldsTheTargetAtAmber(t *testing.T) {
	p := newPushedOnce(t)
	p.beginKilled()
	p.want(LevelWarn, "interrupted", nextSync)

	if _, err := p.s.AbortDeadRuns(context.Background(), "the agent started"); err != nil {
		t.Fatalf("AbortDeadRuns: %v", err)
	}
	p.want(LevelWarn, "interrupted", nextSync)

	recordSuccessfulSync(t, p.s, p.volumeID, "usb")
	p.want(LevelOK, "ok", "")
}

func TestAPushAtWorkChangesNothing(t *testing.T) {
	p := newPushedOnce(t)
	p.begin()
	p.want(LevelOK, "ok", "")
}

// A push that runs after an aborted one leaves the target amber until it has
// succeeded.
func TestAnAbortedPushStandsWhileTheNextOneRuns(t *testing.T) {
	p := newPushedOnce(t)
	p.begin()
	if err := storetest.EndRunningRuns(context.Background(), p.s); err != nil {
		t.Fatalf("EndRunningRuns: %v", err)
	}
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
	p.beginKilled()
	p.want(LevelCritical, "failed", nextSync)
}

// A lock that can't be asked for leaves a running push counting as at work.
func TestARunningPushCountsAsWorkingWhereTheLockCantBeTaken(t *testing.T) {
	p := newPushedOnce(t)
	p.beginKilled()
	database, err := filepath.EvalSymlinks(p.s.Path())
	if err != nil {
		t.Fatal(err)
	}
	locks, err := filepath.Glob(database + ".run-*.lock")
	if err != nil || len(locks) == 0 {
		t.Fatalf("run locks: %v, %v", locks, err)
	}
	for _, lock := range locks {
		if err := os.Remove(lock); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(t.TempDir(), "missing", "lock"), lock); err != nil {
			t.Fatal(err)
		}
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
	other, err := store.Open(p.s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := other.BeginSyncRunIfClear(context.Background(), store.SyncRunSpec{
		VolumeID: p.volumeID, Destination: "usb", PeerNodeID: sql.NullInt64{Int64: peer.ID, Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	p.want(LevelOK, "ok", "")
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	p.want(LevelWarn, "interrupted", nextSync)
}
