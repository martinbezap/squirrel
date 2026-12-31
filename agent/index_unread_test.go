package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/status"
)

func TestScheduledIndexNamesWhatItCouldNotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks bypassed when running as root")
	}
	vol := &config.Volume{Name: "docs", IndexEvery: time.Hour}
	f := newSchedulerFixture(t, vol)
	f.seedFile()
	secret := filepath.Join(vol.Path, "secret.jpg")
	if err := os.WriteFile(secret, []byte("only copy"), 0); err != nil {
		t.Fatalf("write: %v", err)
	}
	sched := f.scheduler()
	cfg := &config.Config{Volumes: map[string]*config.Volume{"docs": vol}}
	requireIndex := func(state status.IndexState, level status.Level) {
		t.Helper()
		sched.tick(context.Background())
		rep, err := status.Build(context.Background(), f.store, cfg)
		if err != nil {
			t.Fatalf("status.Build: %v", err)
		}
		if got := rep.Volumes[0]; got.Index.State != state || got.Level() != level {
			t.Fatalf("index %q is %s, want state %d and %s", status.IndexLabel(got), got.Level(), state, level)
		}
	}

	requireIndex(status.IndexIncomplete, status.LevelWarn)
	if log := f.logBuf.String(); !strings.Contains(log, "index.unread") || !strings.Contains(log, "secret.jpg") {
		t.Fatalf("log doesn't name the file:\n%s", log)
	}

	if err := os.Chmod(secret, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	f.clock.Add(2 * time.Hour)
	requireIndex(status.IndexComplete, status.LevelNeutral)
}
