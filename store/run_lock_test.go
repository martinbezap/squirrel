package store

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"
)

// gates are the run starts which refuse beside another run of the folder.
var gates = map[string]func(context.Context, *Store, int64) (int64, *Run, error){
	"sync": func(ctx context.Context, s *Store, volumeID int64) (int64, *Run, error) {
		return s.BeginSyncRunIfClear(ctx, SyncRunSpec{VolumeID: volumeID, Destination: "usb"})
	},
	"index": func(ctx context.Context, s *Store, volumeID int64) (int64, *Run, error) {
		return s.BeginIndexRunIfClear(ctx, volumeID, true)
	},
	"offload": func(ctx context.Context, s *Store, volumeID int64) (int64, *Run, error) {
		return s.BeginOffloadRunIfClear(ctx, volumeID)
	},
	"delete": func(ctx context.Context, s *Store, volumeID int64) (int64, *Run, error) {
		return s.BeginDeleteRunIfClear(ctx, volumeID)
	},
}

// TestADeadRunBlocksNoStart: every start goes on past the run of a process that
// is gone, which it ends as aborted, and waits for one that works.
func TestADeadRunBlocksNoStart(t *testing.T) {
	for blocked, blocker := range map[string]string{"sync": "index", "index": "offload", "offload": "sync", "delete": "delete"} {
		t.Run(blocked, func(t *testing.T) {
			s := openTestStore(t)
			ctx := context.Background()
			volumeID := makeVolume(t, s, "/v")
			other := openOtherStore(t, s)
			first, _, err := gates[blocker](ctx, other, volumeID)
			if err != nil {
				t.Fatalf("begin %s: %v", blocker, err)
			}

			id, refused, err := gates[blocked](ctx, s, volumeID)
			if err != nil || id != 0 || refused == nil || refused.ID != first {
				t.Fatalf("beside a working run: id=%d blocker=%+v err=%v", id, refused, err)
			}
			if err := other.Close(); err != nil {
				t.Fatal(err)
			}
			id, refused, err = gates[blocked](ctx, s, volumeID)
			if err != nil || refused != nil || id == 0 {
				t.Fatalf("past a dead run: id=%d blocker=%+v err=%v", id, refused, err)
			}
			dead, err := s.GetRun(ctx, first)
			if err != nil {
				t.Fatal(err)
			}
			if dead.Status != RunStatusAborted || dead.Error.String != blockerGoneReason {
				t.Errorf("dead run = %s %q, want aborted with the reason", dead.Status, dead.Error.String)
			}
			if n := countTransition(t, s, first, TransitionAbort); n != 1 {
				t.Errorf("abort entries of the dead run = %d, want 1", n)
			}
		})
	}
}

// TestAProcessKeepsEveryKindOfRunAliveUntilItEndsIt: a run of every kind is
// alive from its start, and no longer once it has ended or its process is gone.
func TestAProcessKeepsEveryKindOfRunAliveUntilItEndsIt(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	volumeID := makeVolume(t, s, "/v")
	peer, err := s.GetOrCreatePeerNode(ctx, "hub", "https://hub", true)
	if err != nil {
		t.Fatal(err)
	}
	starts := map[string]func(*Store) (int64, error){
		"index": func(s *Store) (int64, error) { return s.BeginIndexRun(ctx, volumeID, true) },
		"push":  func(s *Store) (int64, error) { return s.BeginRun(ctx, RunKindSync, volumeID, "usb") },
		"refused": func(s *Store) (int64, error) {
			return s.BeginRefusedSyncRun(ctx, SyncRunSpec{VolumeID: volumeID, Destination: "nas"})
		},
		"received": func(s *Store) (int64, error) { return s.BeginPeerSyncRun(ctx, volumeID, peer.ID, 1, "hub") },
		"restore":  func(s *Store) (int64, error) { return s.BeginRestoreRun(ctx, volumeID, "usb", false) },
		"check":    func(s *Store) (int64, error) { return s.BeginRemoteVerifyRun(ctx) },
		"pull":     func(s *Store) (int64, error) { return s.BeginDurabilityPullRun(ctx) },
	}
	for name, start := range starts {
		t.Run(name, func(t *testing.T) {
			for _, ends := range []bool{true, false} {
				other := openOtherStore(t, s)
				id, err := start(other)
				if err != nil {
					t.Fatal(err)
				}
				run, err := s.GetRun(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if !s.RunAlive(run) || !other.RunAlive(run) {
					t.Fatal("a run is not alive beside its process")
				}
				if ends {
					err = other.FinishRun(ctx, id, RunStatusSuccess, "", 0)
				} else {
					err = other.Close()
				}
				if err != nil {
					t.Fatal(err)
				}
				if s.RunAlive(run) {
					t.Errorf("alive after its run ended (%v) or its process did", ends)
				}
			}
		})
	}
}

// TestALivingRunIsNeverReaped: runs start and end while other processes end the
// dead ones, and none of those that work is taken for dead.
func TestALivingRunIsNeverReaped(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	volumeID := makeVolume(t, s, "/v")
	reaper := openOtherStore(t, s)

	done := make(chan struct{})
	var wg sync.WaitGroup
	var reaped []int64
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			r, err := reaper.AbortDeadRuns(ctx, "reaped")
			if err != nil {
				t.Error(err)
				return
			}
			reaped = append(reaped, r.Aborted...)
			if _, err := reaper.HasLiveRun(ctx, RunKindSync, volumeID, "usb"); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for range 50 {
		id, err := s.BeginRun(ctx, RunKindSync, volumeID, "usb")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishRun(ctx, id, RunStatusSuccess, "", 0); err != nil {
			t.Fatal(err)
		}
	}
	close(done)
	wg.Wait()
	if len(reaped) != 0 {
		t.Errorf("reaped working runs %v", reaped)
	}
}

// TestADeadRunStaysDeadBesideALaterOne: runs of a kind that work side by side
// share a lock, so a start ends the dead ones before it takes that lock.
func TestADeadRunStaysDeadBesideALaterOne(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	other := openOtherStore(t, s)
	dead, err := other.BeginRemoteVerifyRun(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := s.BeginRemoteVerifyRun(ctx); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := s.ListRuns(ctx, ListRunsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		want := RunStatusRunning
		if r.ID == dead {
			want = RunStatusAborted
		}
		if r.Status != want {
			t.Errorf("run %d = %s, want %s", r.ID, r.Status, want)
		}
	}
}

// TestARunIsSeenOnlyWithItsLock: a start waits out a probe of its lock, and
// nobody sees its row before it holds that lock.
func TestARunIsSeenOnlyWithItsLock(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	volumeID := makeVolume(t, s, "/v")
	other := openOtherStore(t, s)
	name := runLockName(Run{Kind: RunKindIndex, VolumeID: sql.NullInt64{Int64: volumeID, Valid: true}})
	probe, held, err := other.lockBeside(name, false)
	if err != nil || held {
		t.Fatalf("lockBeside: held=%v err=%v", held, err)
	}

	started := make(chan error, 1)
	go func() {
		_, err := s.BeginIndexRun(ctx, volumeID, true)
		started <- err
	}()
	time.Sleep(50 * time.Millisecond)
	runs, err := other.ListRuns(ctx, ListRunsOpts{})
	if err != nil || len(runs) != 0 {
		t.Errorf("runs seen before the lock is held = %+v, err %v", runs, err)
	}
	_ = probe.Close()
	if err := <-started; err != nil {
		t.Errorf("start beside a probe: %v", err)
	}
}

// TestADeadRunIsShownAborted: a listing gives the run of a process that is gone
// the status aborted, and leaves it running in the index.
func TestADeadRunIsShownAborted(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	volumeID := makeVolume(t, s, "/v")
	other := openOtherStore(t, s)
	id, _, err := other.BeginSyncRunIfClear(ctx, SyncRunSpec{VolumeID: volumeID, Destination: "usb"})
	if err != nil {
		t.Fatal(err)
	}
	wantListed := func(want string) {
		t.Helper()
		listed, err := s.ListRuns(ctx, ListRunsOpts{})
		if err != nil {
			t.Fatal(err)
		}
		pushes, err := s.UnfinishedPushes(ctx, volumeID, "usb", PushToDestination, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, runs := range [][]Run{listed, pushes} {
			if len(runs) != 1 || runs[0].Status != want {
				t.Errorf("listed = %+v, want one run %s", runs, want)
			}
		}
	}

	wantListed(RunStatusRunning)
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	wantListed(RunStatusAborted)
	if r, err := s.GetRun(ctx, id); err != nil || r.Status != RunStatusRunning {
		t.Errorf("run in the index = %s, err %v, want it untouched", r.Status, err)
	}
}

// TestOneAgentPerIndex: the second agent is refused until the first has ended.
func TestOneAgentPerIndex(t *testing.T) {
	path := openTestStore(t).Path()
	first, err := LockAgent(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LockAgent(path); !errors.Is(err, ErrAgentRunning) {
		t.Fatalf("a second agent = %v, want %v", err, ErrAgentRunning)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := LockAgent(path)
	if err != nil {
		t.Fatalf("after the first agent ended: %v", err)
	}
	_ = second.Close()
}
