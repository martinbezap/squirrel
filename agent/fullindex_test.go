package agent

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// newFullIndexFixture gives each volume a file a.txt and no cadence of its own,
// under an [agent] full_index_every.
func newFullIndexFixture(t *testing.T, every time.Duration, names ...string) *schedulerFixture {
	t.Helper()
	vols := make([]*config.Volume, len(names))
	for i, name := range names {
		vols[i] = &config.Volume{Name: name}
	}
	f := newSchedulerFixture(t, vols...)
	f.srv.live.Store(&config.Config{
		Volumes: f.srv.live.Get().Volumes,
		Agent:   &config.Agent{FullIndexEvery: every},
	})
	f.seedFile()
	return f
}

// fullIndexRuns counts the index runs that read every file, by volume.
func fullIndexRuns(t *testing.T, s *store.Store) map[string]int {
	t.Helper()
	runs, err := s.ListRuns(context.Background(), store.ListRunsOpts{})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	out := map[string]int{}
	for _, r := range runs {
		if r.Kind != store.RunKindIndex || r.Shallow.Bool {
			continue
		}
		v, err := s.GetVolumeByID(context.Background(), r.VolumeID.Int64)
		if err != nil {
			t.Fatalf("GetVolumeByID: %v", err)
		}
		out[v.Name]++
	}
	return out
}

func TestFullIndexFindsContentChangedBehindSizeAndTime(t *testing.T) {
	f := newFullIndexFixture(t, 100*time.Hour, "pics")
	sch := f.scheduler()
	vol := f.srv.live.Get().Volumes["pics"]
	file := filepath.Join(vol.Path, "a.txt")
	tickAtClock(t, f, sch)
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}

	f.clock.Add(99 * time.Hour)
	tickAtClock(t, f, sch)
	if got := fullIndexRuns(t, f.store)["pics"]; got != 1 {
		t.Fatalf("full indexes before the cadence = %d, want 1", got)
	}

	f.clock.Add(2 * time.Hour)
	tickAtClock(t, f, sch)
	v, err := f.store.GetVolumeByName(context.Background(), "pics")
	if err != nil {
		t.Fatal(err)
	}
	history, err := f.store.ListHistoryByPath(context.Background(), v.ID, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := fullIndexRuns(t, f.store)["pics"]; got != 2 || len(history) != 2 {
		t.Fatalf("full indexes = %d and versions of a.txt = %d, want 2 and 2", got, len(history))
	}
	if !f.containsLogLine("scheduler.finished", "kind=index", "modified=1") {
		t.Fatalf("the log doesn't count the changed file:\n%s", f.logBuf.String())
	}
}

func TestFullIndexIsOffByDefault(t *testing.T) {
	f := newFullIndexFixture(t, 0, "pics")

	tickAtClock(t, f, f.scheduler())

	if got := countRuns(t, f.store, store.RunKindIndex); got != 0 {
		t.Fatalf("index runs = %d, want 0", got)
	}
}

func TestFullIndexCountsAnyIndexThatReadEveryFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		shallow bool
		want    int
	}{
		{"a full one of the command line", false, 1},
		{"a shallow one", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFullIndexFixture(t, 100*time.Hour, "pics")
			vol := f.srv.live.Get().Volumes["pics"]
			if _, err := index.Index(context.Background(), f.store, vol.Path, index.Options{Name: vol.Name, Shallow: tc.shallow}); err != nil {
				t.Fatalf("Index: %v", err)
			}
			f.clock.Add(time.Minute)

			tickAtClock(t, f, f.scheduler())

			if got := countRuns(t, f.store, store.RunKindIndex); got != tc.want {
				t.Fatalf("index runs = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestFullIndexVolumesTakeTurns(t *testing.T) {
	f := newFullIndexFixture(t, 100*time.Hour, "docs", "pics")
	sch := f.scheduler()

	tickAtClock(t, f, sch)
	tickAtClock(t, f, sch)
	tickAtClock(t, f, sch)

	if got := fullIndexRuns(t, f.store); got["docs"] != 1 || got["pics"] != 1 {
		t.Fatalf("full indexes = %v, want one of each", got)
	}
}

func TestFullIndexTriesAFailedOneAgainAfterADay(t *testing.T) {
	f := newFullIndexFixture(t, 720*time.Hour, "pics")
	sch := f.scheduler()
	if err := os.RemoveAll(f.srv.live.Get().Volumes["pics"].Path); err != nil {
		t.Fatal(err)
	}
	tickAtClock(t, f, sch)

	for _, step := range []struct {
		after time.Duration
		want  int
	}{{23 * time.Hour, 1}, {2 * time.Hour, 2}} {
		f.clock.Add(step.after)
		tickAtClock(t, f, sch)
		if got := fullIndexRuns(t, f.store)["pics"]; got != step.want {
			t.Fatalf("full indexes %s later = %d, want %d", step.after, got, step.want)
		}
	}
}

func TestFullIndexWaitsForAFolderBeingReceived(t *testing.T) {
	f := newFullIndexFixture(t, 100*time.Hour, "pics")
	sch := f.scheduler()
	v, err := f.store.CreateVolume(context.Background(), "pics", f.srv.live.Get().Volumes["pics"].Path)
	if err != nil {
		t.Fatal(err)
	}
	if !f.srv.router.acquireVolumeLock(v.ID) {
		t.Fatal("acquire volume lock")
	}

	tickAtClock(t, f, sch)
	if got := countRuns(t, f.store, store.RunKindIndex); got != 0 {
		t.Fatalf("index runs beside a received sync = %d, want 0", got)
	}
	if !f.containsLogLine("scheduler.skipped", "pics") {
		t.Errorf("no skip logged:\n%s", f.logBuf)
	}

	f.srv.router.releaseVolumeLock(v.ID)
	tickAtClock(t, f, sch)
	if got := fullIndexRuns(t, f.store)["pics"]; got != 1 {
		t.Fatalf("full indexes after it = %d, want 1", got)
	}
}

func TestFullIndexWaitsForADispatchedSync(t *testing.T) {
	f := newFullIndexFixture(t, 100*time.Hour, "pics")
	vol := f.srv.live.Get().Volumes["pics"]
	vol.SyncTo, vol.SyncEvery = []string{"disk"}, time.Hour
	release := make(chan struct{})
	push := f.syncLog.runFn
	var pushed SyncRunReport
	f.syncLog.runFn = func(ctx context.Context, vol *config.Volume, destName string) SyncRunReport {
		<-release
		pushed = push(ctx, vol, destName)
		return pushed
	}
	sch := f.scheduler()

	sch.tick(context.Background())
	sch.waitForFullIndex()
	if got := fullIndexRuns(t, f.store)["pics"]; got != 0 {
		t.Fatalf("full indexes with a sync dispatched = %d, want 0", got)
	}
	close(release)
	sch.dispatch.wait()
	if pushed.Err != nil {
		t.Fatalf("the dispatched sync: %v", pushed.Err)
	}
	f.clock.Add(time.Minute)
	tickAtClock(t, f, sch)
	if got := fullIndexRuns(t, f.store)["pics"]; got != 1 {
		t.Fatalf("full indexes after the sync = %d, want 1", got)
	}
}

func TestFullIndexStartsAgainAfterACancelledOne(t *testing.T) {
	f := newFullIndexFixture(t, 100*time.Hour, "pics")
	ctx := context.Background()
	v, err := f.store.CreateVolume(ctx, "pics", f.srv.live.Get().Volumes["pics"].Path)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := f.store.BeginIndexRun(ctx, store.RunKindIndex, v.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.FinishRun(ctx, cancelled, store.RunStatusAborted, "", 0); err != nil {
		t.Fatal(err)
	}

	tickAtClock(t, f, f.scheduler())

	if got := fullIndexRuns(t, f.store)["pics"]; got != 2 {
		t.Fatalf("full indexes = %d, want the cancelled one and a new one", got)
	}
}

func TestFullIndexAfterTheClockWasAhead(t *testing.T) {
	f := newFullIndexFixture(t, 100*time.Hour, "pics")
	sch := f.scheduler()
	tickAtClock(t, f, sch)

	f.clock.Add(-48 * time.Hour)
	tickAtClock(t, f, sch)

	if got := fullIndexRuns(t, f.store)["pics"]; got != 2 {
		t.Fatalf("full indexes = %d, want 2", got)
	}
}

func TestServeRunsFullIndexesAndStops(t *testing.T) {
	f := newFullIndexFixture(t, time.Hour, "pics")
	f.srv.cfg.SchedulerTick = 5 * time.Millisecond
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.srv.Serve(ctx, ln) }()

	deadline := time.Now().Add(5 * time.Second)
	for fullIndexRuns(t, f.store)["pics"] == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
	if got := fullIndexRuns(t, f.store)["pics"]; got != 1 {
		t.Fatalf("full indexes = %d, want 1", got)
	}
}
