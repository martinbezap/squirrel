package agent

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	squirrelsync "github.com/mbertschler/squirrel/sync"
)

// A push refused before it starts counts for the cadence of the machine it was
// for.
func TestSchedulerRecordsOneRefusedPeerPushPerCadence(t *testing.T) {
	root := t.TempDir()
	keyFile := filepath.Join(root, "key.txt")
	if err := os.WriteFile(keyFile, []byte("AGE-SECRET-KEY-PQ-1EXAMPLE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newSchedulerFixture(t, &config.Volume{
		Name: "home", Path: root, KeyFile: keyFile, SyncTo: []string{"hub"}, SyncEvery: time.Hour,
	})
	node := &config.Node{Name: "hub", Endpoint: &url.URL{Scheme: "https", Host: "hub.invalid"}}
	f.srv.live.Get().Nodes = map[string]*config.Node{"hub": node}
	f.syncLog.runFn = func(ctx context.Context, vol *config.Volume, _ string) SyncRunReport {
		rep, err := squirrelsync.RunPair(ctx, f.store, nil, squirrelsync.Pair{Volume: vol, Node: node}, squirrelsync.Options{})
		return SyncRunReport{RunID: rep.RunID, Status: rep.Status, Err: err}
	}
	sch := f.scheduler()
	ctx := context.Background()

	for range 2 {
		sch.tick(ctx)
		sch.dispatch.wait()
		f.clock.Add(time.Minute)
	}

	runs, err := f.store.ListRuns(ctx, store.ListRunsOpts{})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	refused := 0
	for _, r := range runs {
		if r.Kind == store.RunKindSync && r.Status == store.RunStatusRefused {
			refused++
		}
	}
	if refused != 1 {
		t.Fatalf("%d refused runs after two ticks within one cadence, want 1: %+v", refused, runs)
	}
}

// A push to a machine leaves the destination that now has its name due.
func TestSchedulerCountsOnlyPushesOfTheTargetsKind(t *testing.T) {
	f := newSchedulerFixture(t, &config.Volume{Name: "pics", SyncTo: []string{"backup"}, SyncEvery: time.Hour})
	f.seedFile()
	ctx := context.Background()
	if _, err := index.Index(ctx, f.store, f.srv.live.Get().Volumes["pics"].Path, index.Options{Name: "pics"}); err != nil {
		t.Fatal(err)
	}
	v, err := f.store.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatal(err)
	}
	machine, err := f.store.GetOrCreateOriginNode(ctx, "backup")
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := f.store.BeginSyncRunIfClear(ctx, store.SyncRunSpec{
		VolumeID: v.ID, Destination: "backup", PeerNodeID: sql.NullInt64{Int64: machine.ID, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.FinishRun(ctx, id, store.RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}
	sch := f.scheduler()

	sch.tick(ctx)
	sch.dispatch.wait()

	if calls := f.syncLog.Calls(); len(calls) != 1 {
		t.Fatalf("sync calls = %+v; want one for the destination", calls)
	}
}

// A push to a machine that can't start, here because the machine has this node's
// own name, is tried once per interval.
func TestSchedulerTriesAPushThatCannotStartOncePerInterval(t *testing.T) {
	vol := &config.Volume{Name: "home", SyncEvery: time.Hour}
	f := newSchedulerFixture(t, vol)
	ctx := context.Background()
	self, err := f.store.GetSelfNode(ctx)
	if err != nil {
		t.Fatalf("GetSelfNode: %v", err)
	}
	vol.SyncTo = []string{self.Name}
	node := &config.Node{Name: self.Name, Endpoint: &url.URL{Scheme: "https", Host: "hub.invalid"}}
	f.srv.live.Get().Nodes = map[string]*config.Node{self.Name: node}
	f.syncLog.runFn = func(ctx context.Context, vol *config.Volume, _ string) SyncRunReport {
		rep, err := squirrelsync.RunPair(ctx, f.store, nil, squirrelsync.Pair{Volume: vol, Node: node}, squirrelsync.Options{})
		return SyncRunReport{RunID: rep.RunID, Status: rep.Status, Err: err}
	}
	sch := f.scheduler()

	for _, step := range []struct {
		later time.Duration
		want  int
	}{{0, 1}, {time.Minute, 1}, {time.Minute, 1}, {time.Hour, 2}} {
		f.clock.Add(step.later)
		sch.tick(ctx)
		sch.dispatch.wait()
		if got := len(f.syncLog.Calls()); got != step.want {
			t.Fatalf("after %s more: %d attempts, want %d", step.later, got, step.want)
		}
		if got := countRuns(t, f.store, store.RunKindSync); got != step.want {
			t.Fatalf("after %s more: %d sync runs, want %d", step.later, got, step.want)
		}
	}
}

// A volume whose path the config changed can't be synced until that is
// resolved. Its sync is tried once per interval, and nothing is indexed.
func TestSchedulerRefusesAMovedVolumeOncePerInterval(t *testing.T) {
	vol := &config.Volume{
		Name: "docs", SyncTo: []string{"disk"}, SyncEvery: time.Hour, IndexEvery: time.Minute,
		Hook: &config.VolumeHook{Command: []string{"sh", "-c", "exit 0"}, Timeout: 5 * time.Second, Interval: time.Minute},
	}
	f := newSchedulerFixture(t, vol)
	f.seedFile()
	if _, err := index.Index(context.Background(), f.store, vol.Path, index.Options{Name: vol.Name}); err != nil {
		t.Fatal(err)
	}
	vol.Path = t.TempDir()
	disk := &config.Destination{Name: "disk", Type: "local", Root: t.TempDir()}
	f.syncLog.runFn = func(ctx context.Context, vol *config.Volume, _ string) SyncRunReport {
		rep, err := squirrelsync.RunPair(ctx, f.store, nil, squirrelsync.Pair{Volume: vol, Destination: disk}, squirrelsync.Options{})
		return SyncRunReport{RunID: rep.RunID, Status: rep.Status, Err: err}
	}
	sch := f.scheduler()

	for _, step := range []struct {
		later time.Duration
		want  int
	}{{0, 1}, {time.Minute, 1}, {time.Minute, 1}, {time.Hour, 2}} {
		f.clock.Add(step.later)
		tickAtClock(t, f, sch)
		if got := len(f.syncLog.Calls()); got != step.want {
			t.Fatalf("after %s more: %d attempts, want %d", step.later, got, step.want)
		}
		if got := countRuns(t, f.store, store.RunKindSync); got != step.want {
			t.Fatalf("after %s more: %d sync runs, want %d", step.later, got, step.want)
		}
	}
	if got := countRuns(t, f.store, store.RunKindIndex); got != 1 {
		t.Errorf("%d index runs, want only the one from before the move", got)
	}
	assertIntervalHookCount(t, f, 0)
}
