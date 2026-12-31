package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	squirrelsync "github.com/mbertschler/squirrel/sync"
)

// TestAScheduledSyncFetches: the scheduler's index run has let go of the folder
// when its sync starts, so the sync fetches, and the file is listed once it has
// ended. The log counts the file.
func TestAScheduledSyncFetches(t *testing.T) {
	f := newSchedulerFixture(t, &config.Volume{Name: "pics", SyncTo: []string{"hub"}, SyncEvery: time.Hour})
	f.seedFile()
	vol := f.srv.live.Get().Volumes["pics"]
	p := newPairFrom(t, f.store, vol, "hub")
	writeFile(t, filepath.Join(p.hubVol.Path, "dog.jpg"), "a dog")
	p.indexHub(t)
	f.srv.cfg.SyncRunner = func(ctx context.Context, vol *config.Volume, _ string) SyncRunReport {
		rep, err := squirrelsync.SyncNode(ctx, f.store, vol, p.node, squirrelsync.Options{})
		return SyncRunReport{RunID: rep.RunID, Status: rep.Status, Err: err, Fetched: len(rep.Fetch.Taken), Incomplete: rep.WhyPartial()}
	}
	sch := f.scheduler()

	sch.tick(t.Context())
	sch.dispatch.wait()

	requireContent(t, filepath.Join(vol.Path, "dog.jpg"), "a dog")
	requireContent(t, filepath.Join(p.hubVol.Path, "a.txt"), "x")
	if !f.containsLogLine("scheduler.finished", "kind=sync", "status=success", "fetched=1") {
		t.Errorf("no line counts the fetched file:\n%s", strings.Join(f.logLines(), "\n"))
	}

	v, err := f.store.GetVolumeByName(t.Context(), "pics")
	if err != nil {
		t.Fatal(err)
	}
	if row, err := f.store.GetByPath(t.Context(), v.ID, "dog.jpg"); err != nil || row.Status != store.StatusPresent {
		t.Errorf("the fetched file's row = %+v, %v, want it present", row, err)
	}
}

func TestTheAgentLogsWhatAScheduledSyncWarnsOf(t *testing.T) {
	f := newSchedulerFixture(t, &config.Volume{Name: "pics", SyncTo: []string{"hub"}, SyncEvery: time.Hour})
	f.seedFile()
	f.srv.cfg.SyncRunner = func(context.Context, *config.Volume, string) SyncRunReport {
		return SyncRunReport{Status: store.RunStatusSuccess, Warnings: []string{"fish.jpg was changed on nas itself"}}
	}
	sch := f.scheduler()

	sch.tick(t.Context())
	sch.dispatch.wait()

	if !f.containsLogLine("level=WARN", "msg=scheduler.warning", "volume=pics", "destination=hub", "fish.jpg was changed on nas itself") {
		t.Errorf("no line has the warning:\n%s", strings.Join(f.logLines(), "\n"))
	}
}
