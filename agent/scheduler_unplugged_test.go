package agent

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// TestSchedulerTriesAnUnpluggedFolderOncePerCadence: the failed index before a
// sync counts as a try of the sync, and the sync is due at once when the folder
// is back.
func TestSchedulerTriesAnUnpluggedFolderOncePerCadence(t *testing.T) {
	unplugged := map[string]func(t *testing.T, root string){
		"no folder": func(*testing.T, string) {},
		"an empty mount point": func(t *testing.T, root string) {
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, leave := range unplugged {
		t.Run(name, func(t *testing.T) {
			f := newSchedulerFixture(t, &config.Volume{Name: "pics", SyncTo: []string{"usb"}, SyncEvery: 24 * time.Hour})
			f.seedFile()
			root := f.srv.live.Get().Volumes["pics"].Path
			sch := f.scheduler()
			tickFor := func(d time.Duration) {
				for range int(d / (30 * time.Second)) {
					sch.tick(context.Background())
					sch.dispatch.wait()
					f.clock.Add(30 * time.Second)
				}
			}
			if _, err := index.Index(context.Background(), f.store, root, index.Options{Name: "pics"}); err != nil {
				t.Fatal(err)
			}
			away := root + ".away"
			if err := os.Rename(root, away); err != nil {
				t.Fatal(err)
			}
			leave(t, root)

			tickFor(time.Hour)
			wantFailedRuns(t, f.store, 1)
			sch = f.scheduler()
			tickFor(time.Hour)
			wantFailedRuns(t, f.store, 1)
			if n := len(f.syncLog.Calls()); n != 0 {
				t.Fatalf("syncs while unplugged = %d, want none", n)
			}

			_ = os.Remove(root)
			if err := os.Rename(away, root); err != nil {
				t.Fatal(err)
			}
			tickFor(time.Minute)
			if n := len(f.syncLog.Calls()); n != 1 {
				t.Errorf("syncs after the folder is back = %d, want 1", n)
			}
			tickFor(time.Hour)
			if n := len(f.syncLog.Calls()); n != 1 {
				t.Errorf("syncs an hour later = %d, want the cadence held", n)
			}
		})
	}
}

// TestSchedulerSyncsANewFolderOnceItIsThere: a folder which was never indexed
// has no marker, so its first sync is due as soon as the folder can be read.
func TestSchedulerSyncsANewFolderOnceItIsThere(t *testing.T) {
	f := newSchedulerFixture(t, &config.Volume{Name: "pics", SyncTo: []string{"usb"}, SyncEvery: 24 * time.Hour})
	f.seedFile()
	root := f.srv.live.Get().Volumes["pics"].Path
	away := root + ".away"
	if err := os.Rename(root, away); err != nil {
		t.Fatal(err)
	}
	sch := f.scheduler()
	tick := func() {
		sch.tick(context.Background())
		sch.dispatch.wait()
		f.clock.Add(30 * time.Second)
	}
	for range 10 {
		tick()
	}
	wantFailedRuns(t, f.store, 1)

	if err := os.Rename(away, root); err != nil {
		t.Fatal(err)
	}
	tick()
	if n := len(f.syncLog.Calls()); n != 1 {
		t.Errorf("syncs once the folder is there = %d, want 1", n)
	}
}

func wantFailedRuns(t *testing.T, s *store.Store, want int) {
	t.Helper()
	runs, err := s.ListRuns(context.Background(), store.ListRunsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	failed := 0
	for _, r := range runs {
		if r.Status == store.RunStatusFailed {
			failed++
		}
	}
	if failed != want {
		t.Fatalf("failed runs = %d, want %d", failed, want)
	}
}
