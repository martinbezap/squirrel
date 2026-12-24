package agent

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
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
