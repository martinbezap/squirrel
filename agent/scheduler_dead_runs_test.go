package agent

import (
	"context"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// TestTickEndsDeadRuns: a tick ends the run of a process that is gone and
// leaves one that works alone.
func TestTickEndsDeadRuns(t *testing.T) {
	f := newSchedulerFixture(t, &config.Volume{Name: "pics", IndexEvery: 24 * time.Hour})
	ctx := context.Background()
	docs, err := f.store.CreateVolume(ctx, "docs", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sch := f.scheduler()
	statusAfterTick := func(id int64) string {
		t.Helper()
		sch.tick(ctx)
		r, err := f.store.GetRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return r.Status
	}

	other, err := store.Open(f.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	id, err := other.BeginRun(ctx, store.RunKindRestore, docs.ID, "usb")
	if err != nil {
		t.Fatal(err)
	}
	if got := statusAfterTick(id); got != store.RunStatusRunning {
		t.Errorf("working restore = %s, want running", got)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if got := statusAfterTick(id); got != store.RunStatusAborted {
		t.Errorf("killed restore = %s, want aborted", got)
	}
}
