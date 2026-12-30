package sync

import (
	"context"
	"testing"

	"github.com/mbertschler/squirrel/pathselect"
)

var archive = pathselect.Mode{Name: pathselect.ModeArchive}

func TestASyncRecordsTheHubsModeAndADryRunDoesNot(t *testing.T) {
	f := setupNodeFixture(t)
	f.indexInitiator(t)
	volume, err := f.initStore.GetVolumeByName(context.Background(), "pics")
	if err != nil {
		t.Fatal(err)
	}

	for _, dryRun := range []bool{true, false} {
		if _, err := SyncNode(context.Background(), f.initStore, f.initVol, f.node, Options{DryRun: dryRun}); err != nil {
			t.Fatal(err)
		}
		modes, err := f.initStore.PeerModes(context.Background(), volume.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got := modes["nas"].Name; dryRun && len(modes) != 0 || !dryRun && got != pathselect.ModeMutable {
			t.Errorf("dry run %t: recorded %+v", dryRun, modes)
		}
	}
}
