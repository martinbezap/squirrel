package agent

import (
	"context"
	"database/sql"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

const week = 7 * 24 * time.Hour

// requiredDestinationFixture is a volume that requires "disk" for offload,
// with no verify_every anywhere, and a scheduler that counts its checks.
func requiredDestinationFixture(t *testing.T) (*schedulerFixture, *atomic.Int32) {
	t.Helper()
	f := newSchedulerFixture(t, &config.Volume{Name: "docs", OffloadRequires: []string{"disk"}})
	next := *f.srv.live.Get()
	next.Destinations = map[string]*config.Destination{"disk": {Name: "disk", Type: "local", Format: config.FormatMirror}}
	f.srv.live.Store(&next)
	return f, &atomic.Int32{}
}

// restarted is a scheduler as an agent that just started has it.
func restarted(f *schedulerFixture, checks *atomic.Int32) *scheduler {
	sch := f.scheduler()
	sch.verifyRun = func(context.Context, string) VerifyRunReport {
		checks.Add(1)
		return VerifyRunReport{RunID: 1, Status: store.RunStatusSuccess}
	}
	return sch
}

func recordVerify(t *testing.T, s *store.Store, status, counts string) {
	t.Helper()
	ctx := context.Background()
	id, err := s.BeginRemoteVerifyRun(ctx)
	if err != nil {
		t.Fatalf("BeginRemoteVerifyRun: %v", err)
	}
	if err := s.AppendRunAudit(ctx, store.RunAuditEntry{
		RunID: id, Transition: store.TransitionVerifyDestination, Note: "destination=disk " + counts,
	}); err != nil {
		t.Fatalf("AppendRunAudit: %v", err)
	}
	if err := s.FinishRun(ctx, id, status, "boom", 1); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
}

// recordIndexRestore records a push of the fixture's volume to "disk", a copy
// there, and then an install of the index from a snapshot.
func recordIndexRestore(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	writeAll(t, root, map[string]string{"a.txt": "alpha"})
	indexed, err := index.Index(ctx, s, root, index.Options{Name: "docs"})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	volume, err := s.GetVolumeByName(ctx, "docs")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	rows, err := s.LoadVolumeIndex(ctx, volume.ID)
	if err != nil {
		t.Fatalf("LoadVolumeIndex: %v", err)
	}
	if err := s.InsertRemoteObject(ctx, store.RemoteObject{
		ContentID: rows["a.txt"].ContentID, Destination: "disk", UploadedRunID: indexed.RunID,
	}); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
	push, err := s.BeginRun(ctx, store.RunKindSync, volume.ID, "disk")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := s.FinishRun(ctx, push, store.RunStatusSuccess, "", 1); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	install, err := s.BeginRemoteVerifyRun(ctx)
	if err != nil {
		t.Fatalf("BeginRemoteVerifyRun: %v", err)
	}
	if err := s.AppendRunAudit(ctx, store.RunAuditEntry{
		RunID: install, Transition: store.TransitionRecoverIndex, Note: "snapshot=x.db",
	}); err != nil {
		t.Fatalf("AppendRunAudit: %v", err)
	}
	if err := s.FinishRun(ctx, install, store.RunStatusSuccess, "", 0); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
}

const everything = "objects=1 verified=1 unchecked=0 paths=0"

func TestSchedulerVerifiesARequiredDestinationWeekly(t *testing.T) {
	f, checks := requiredDestinationFixture(t)
	sch := restarted(f, checks)
	ctx := context.Background()
	for _, step := range []struct {
		later time.Duration
		want  int32
	}{{0, 1}, {week - time.Hour, 1}, {2 * time.Hour, 2}} {
		f.clock.Add(step.later)
		tickAndCheck(ctx, sch)
		if got := checks.Load(); got != step.want {
			t.Fatalf("after %s more: %d checks, want %d", step.later, got, step.want)
		}
	}
}

// An agent that starts takes the last successful check from the index, unless something stands against the destination.
func TestSchedulerVerifyAfterARestart(t *testing.T) {
	clean := func(t *testing.T, s *store.Store) { recordVerify(t, s, store.RunStatusSuccess, everything) }
	cases := []struct {
		name  string
		make  func(t *testing.T, s *store.Store)
		since time.Duration
		want  int32
	}{
		{"checked a day ago", clean, 24 * time.Hour, 0},
		{"checked eight days ago", clean, 8 * 24 * time.Hour, 1},
		{"never checked", func(*testing.T, *store.Store) {}, 0, 1},
		{"failed since the check", func(t *testing.T, s *store.Store) {
			clean(t, s)
			recordVerify(t, s, store.RunStatusFailed, "unchecked=1")
		}, time.Hour, 1},
		{"an incomplete check", func(t *testing.T, s *store.Store) {
			recordVerify(t, s, store.RunStatusSuccess, "objects=2 verified=1 unchecked=1")
		}, time.Hour, 1},
		{"index restored since the check", func(t *testing.T, s *store.Store) {
			clean(t, s)
			recordIndexRestore(t, s)
		}, time.Hour, 1},
		{"reset since the check", func(t *testing.T, s *store.Store) {
			clean(t, s)
			if _, _, err := s.ResetDestination(context.Background(), "disk"); err != nil {
				t.Fatalf("ResetDestination: %v", err)
			}
		}, time.Hour, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, checks := requiredDestinationFixture(t)
			tc.make(t, f.store)
			f.clock.Add(tc.since)
			tickAndCheck(context.Background(), restarted(f, checks))
			if got := checks.Load(); got != tc.want {
				t.Errorf("checks = %d, want %d", got, tc.want)
			}
		})
	}
}

// A check the index records as recent runs again a week after it ran, and
// what other passes record in between waits for that.
func TestSchedulerVerifyKeepsTheRecordedWeek(t *testing.T) {
	f, checks := requiredDestinationFixture(t)
	recordVerify(t, f.store, store.RunStatusSuccess, everything)
	f.clock.Add(6 * 24 * time.Hour)
	sch := restarted(f, checks)
	ctx := context.Background()
	tickAndCheck(ctx, sch)
	recordVerify(t, f.store, store.RunStatusFailed, "unchecked=1")
	tickAndCheck(ctx, sch)
	if got := checks.Load(); got != 0 {
		t.Fatalf("checks = %d within the week, want 0", got)
	}
	f.clock.Add(25 * time.Hour)
	tickAndCheck(ctx, sch)
	if got := checks.Load(); got != 1 {
		t.Fatalf("checks = %d after the week, want 1", got)
	}
}

// A successful check by hand counts too: the next one of the agent's is a week
// after it.
func TestSchedulerVerifyCountsACheckByHand(t *testing.T) {
	cases := []struct {
		name   string
		status string        // of the agent's own check
		before time.Duration // how long before the check by hand it ran
		again  time.Duration // what the agent waits after it
	}{
		{"after a failed check of the agent's", store.RunStatusFailed, time.Hour, 24 * time.Hour},
		{"the day before the weekly one", store.RunStatusSuccess, 6 * 24 * time.Hour, week},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, checks := requiredDestinationFixture(t)
			sch := restarted(f, checks)
			sch.verifyRun = func(context.Context, string) VerifyRunReport {
				checks.Add(1)
				return VerifyRunReport{RunID: 1, Status: tc.status}
			}
			ctx := context.Background()
			f.clock.Add(-tc.before)
			tickAndCheck(ctx, sch)
			if tc.status == store.RunStatusFailed {
				recordVerify(t, f.store, tc.status, "unchecked=1")
			}
			recordVerify(t, f.store, store.RunStatusSuccess, everything)

			for _, step := range []struct {
				later time.Duration
				want  int32
			}{{tc.again + time.Minute, 1}, {week - tc.again + tc.before, 2}} {
				f.clock.Add(step.later)
				tickAndCheck(ctx, sch)
				if got := checks.Load(); got != step.want {
					t.Fatalf("after %s more: %d checks of the agent's, want %d", step.later, got, step.want)
				}
			}
		})
	}
}

// Go's monotonic clock can stop while a machine sleeps, so the agent keeps the
// time of a check without that reading and counts the cadence on the calendar.
func TestSchedulerVerifyCountsTheTimeAsleep(t *testing.T) {
	f, checks := requiredDestinationFixture(t)
	sch := restarted(f, checks)
	ctx := context.Background()
	tickAndCheck(ctx, sch)
	sch.tick(ctx)
	if at := sch.lastVerify["disk"].at; at.IsZero() || at != at.Round(0) {
		t.Errorf("the check is timed at %v, want a time without a monotonic reading", at)
	}
}

// A clock that was ahead leaves a check in the future, in the index and in
// memory. The agent runs one check then, and counts the week from that one.
func TestSchedulerVerifyAfterTheClockWasAhead(t *testing.T) {
	for _, ahead := range []time.Duration{time.Hour, 30 * 24 * time.Hour, 730 * 24 * time.Hour} {
		for _, restart := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s ahead, restarted %t", ahead, restart), func(t *testing.T) {
				f, checks := requiredDestinationFixture(t)
				ctx := context.Background()
				sch := restarted(f, checks)
				sch.verifyRun = func(context.Context, string) VerifyRunReport {
					checks.Add(1)
					recordVerify(t, f.store, store.RunStatusSuccess, everything)
					dateLastRun(t, f.store, f.clock.Now())
					return VerifyRunReport{RunID: 1, Status: store.RunStatusSuccess}
				}
				f.clock.Add(ahead)
				tickAndCheck(ctx, sch)
				f.clock.Add(-ahead)
				if restart {
					run := sch.verifyRun
					sch = restarted(f, checks)
					sch.verifyRun = run
				}
				for _, step := range []struct {
					later time.Duration
					want  int32
				}{{time.Minute, 2}, {time.Minute, 2}, {week - time.Hour, 2}, {2 * time.Hour, 3}} {
					f.clock.Add(step.later)
					tickAndCheck(ctx, sch)
					if got := checks.Load(); got != step.want {
						t.Fatalf("after %s more: %d checks, want %d", step.later, got, step.want)
					}
				}
			})
		}
	}
}

func dateLastRun(t *testing.T, s *store.Store, at time.Time) {
	t.Helper()
	db, err := sql.Open("sqlite", s.Path())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE runs SET started_at_ns = ?1, ended_at_ns = ?1 WHERE id = (SELECT MAX(id) FROM runs)`, at.UnixNano()); err != nil {
		t.Fatalf("date the last run: %v", err)
	}
}
