package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

func TestTheAgentLogsFilesThatItsScanFoundLost(t *testing.T) {
	ctx := context.Background()
	f := newSchedulerFixture(t, &config.Volume{Name: "photos"})
	f.seedFile()
	vol := f.srv.live.Get().Volumes["photos"]
	if _, err := index.Index(ctx, f.store, vol.Path, index.Options{Name: vol.Name}); err != nil {
		t.Fatal(err)
	}
	row, err := f.store.GetVolumeByName(ctx, vol.Name)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := f.store.GetOrCreatePeerNode(ctx, "laptop", "peer://laptop", false)
	if err != nil {
		t.Fatal(err)
	}
	received, err := f.store.BeginPeerSyncRun(ctx, row.ID, peer.ID, 1, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.FinishRun(ctx, received, store.RunStatusSuccess, "", 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(vol.Path, "a.txt")); err != nil {
		t.Fatal(err)
	}

	f.scheduler().executeIndex(ctx, vol, row.ID, "standalone", true)

	if !f.containsLogLine("level=WARN", "msg=index.files_lost", "volume=photos", "lost=1", "a.txt") {
		t.Errorf("the log lacks the lost file:\n%s", f.logBuf)
	}
}
