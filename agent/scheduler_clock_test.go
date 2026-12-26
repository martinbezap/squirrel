package agent

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// tickAtClock ticks, waits for the syncs and hooks, and dates what the tick
// recorded as a clock that reads the fixture's time would have.
func tickAtClock(t *testing.T, f *schedulerFixture, sch *scheduler) {
	t.Helper()
	db, err := sql.Open("sqlite", f.store.Path())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	tables := []string{"runs", "hook_runs"}
	last := make([]int64, len(tables))
	for i, table := range tables {
		if err := db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM ` + table).Scan(&last[i]); err != nil {
			t.Fatalf("last of %s: %v", table, err)
		}
	}
	sch.tick(context.Background())
	sch.dispatch.wait()
	sch.hooks.wait()
	for i, table := range tables {
		if _, err := db.Exec(`UPDATE `+table+` SET started_at_ns = ?1, ended_at_ns = ?1 WHERE id > ?2`, f.clock.Now().UnixNano(), last[i]); err != nil {
			t.Fatalf("date the new %s: %v", table, err)
		}
	}
}

func countRuns(t *testing.T, s *store.Store, kind string) int {
	t.Helper()
	runs, err := s.ListRuns(context.Background(), store.ListRunsOpts{})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	n := 0
	for _, r := range runs {
		if r.Kind == kind {
			n++
		}
	}
	return n
}

// A clock that was ahead leaves an index and a sync in the future. The agent
// runs one more of each then, and counts the interval from that one.
func TestSchedulerIndexAndSyncAfterTheClockWasAhead(t *testing.T) {
	const every = time.Hour
	volumes := map[string]*config.Volume{
		store.RunKindIndex: {Name: "docs", IndexEvery: every},
		store.RunKindSync:  {Name: "docs", SyncTo: []string{"disk"}, SyncEvery: every},
	}
	for kind, vol := range volumes {
		for _, ahead := range []time.Duration{time.Minute, 30 * 24 * time.Hour} {
			for _, restart := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, %s ahead, restarted %t", kind, ahead, restart), func(t *testing.T) {
					v := *vol
					f := newSchedulerFixture(t, &v)
					sch := f.scheduler()
					f.clock.Add(ahead)
					tickAtClock(t, f, sch)
					f.clock.Add(-ahead)
					if restart {
						sch = f.scheduler()
					}
					for _, step := range []struct {
						later time.Duration
						want  int
					}{{time.Second, 2}, {time.Second, 2}, {every - time.Minute, 2}, {2 * time.Minute, 3}} {
						f.clock.Add(step.later)
						tickAtClock(t, f, sch)
						if got := countRuns(t, f.store, kind); got != step.want {
							t.Fatalf("after %s more: %d %s runs, want %d", step.later, got, kind, step.want)
						}
					}
				})
			}
		}
	}
}

// An interval hook recorded in the future is one the clock was ahead for. The
// hook fires once more, and then on its interval.
func TestSchedulerIntervalHookAfterTheClockWasAhead(t *testing.T) {
	const every = time.Hour
	f := newSchedulerFixture(t, &config.Volume{
		Name: "v",
		Hook: &config.VolumeHook{Command: []string{"sh", "-c", "exit 0"}, Timeout: 5 * time.Second, Interval: every},
	})
	sch := f.scheduler()

	const ahead = 30 * 24 * time.Hour
	f.clock.Add(ahead)
	tickAtClock(t, f, sch)
	f.clock.Add(-ahead)

	for _, step := range []struct {
		later time.Duration
		want  int
	}{{time.Second, 2}, {time.Second, 2}, {time.Second, 2}, {every - time.Minute, 2}, {2 * time.Minute, 3}} {
		f.clock.Add(step.later)
		tickAtClock(t, f, sch)
		assertIntervalHookCount(t, f, step.want)
	}
}

// Go's monotonic clock can stop while a machine sleeps, so the agent keeps the
// time of a durability pull without that reading and counts on the calendar.
func TestSchedulerDurabilityPullCountsTheTimeAsleep(t *testing.T) {
	f := newSchedulerFixture(t, &config.Volume{Name: "docs"})
	sch := f.scheduler()
	sch.pullEvery = map[string]time.Duration{"hub": time.Hour}
	sch.durabilityPull = func(context.Context, *config.Volume, string) DurabilityPullReport {
		return DurabilityPullReport{Status: store.RunStatusSuccess}
	}
	sch.tick(context.Background())
	if at := sch.lastPull[pullKey("docs", "hub")]; at.IsZero() || at != at.Round(0) {
		t.Errorf("the pull is timed at %v, want a time without a monotonic reading", at)
	}
}

// A pull dated later than now, after a clock that was ahead, is waited out.
func TestSchedulerDurabilityPullAfterTheClockWasAhead(t *testing.T) {
	f := newSchedulerFixture(t, &config.Volume{Name: "docs"})
	sch := f.scheduler()
	sch.pullEvery = map[string]time.Duration{"hub": time.Hour}
	pulls := 0
	sch.durabilityPull = func(context.Context, *config.Volume, string) DurabilityPullReport {
		pulls++
		return DurabilityPullReport{Status: store.RunStatusSuccess}
	}
	ctx := context.Background()
	const ahead = 30 * 24 * time.Hour
	f.clock.Add(ahead)
	sch.tick(ctx)
	f.clock.Add(-ahead)
	for _, want := range []int{2, 2} {
		f.clock.Add(time.Second)
		sch.tick(ctx)
		if pulls != want {
			t.Fatalf("%d pulls, want %d", pulls, want)
		}
	}
}
