package status

import (
	"context"
	"testing"

	"github.com/mbertschler/squirrel/sync"
)

// A push that couldn't start stands on its own target until a push there
// succeeds.
func TestBuildShowsAPushThatCouldNotStart(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, _ := indexTree(t, s, "photos")
	v, err := s.GetVolumeByName(ctx, "photos")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	recordPeerSync(t, s, v.ID, "hub")
	recordSuccessfulSync(t, s, v.ID, "disk")

	cfg := cfgFor("photos", root, []string{"hub", "disk"}, nil, []string{"disk"}, []string{"hub"})
	moved := *cfg.Volumes["photos"]
	moved.Path = t.TempDir()
	if _, err := sync.RunPair(ctx, s, nil, sync.Pair{Volume: &moved, Node: cfg.Nodes["hub"]}, sync.Options{}); err == nil {
		t.Fatal("a push of the moved volume started")
	}

	_, hub := buildPhotos(t, s, cfg, "hub")
	if hub.Standing != StandingRefused || hub.Level() != LevelCritical {
		t.Errorf("hub = standing %s, level %s, want refused and red", hub.Standing, hub.Level())
	}
	if _, disk := buildPhotos(t, s, cfg, "disk"); disk.Standing != StandingNone || disk.SyncLevel != LevelOK {
		t.Errorf("disk = standing %s, sync level %s, want none and ok", disk.Standing, disk.SyncLevel)
	}

	recordPeerSync(t, s, v.ID, "hub")
	if _, hub := buildPhotos(t, s, cfg, "hub"); hub.Standing != StandingNone || hub.SyncLevel != LevelOK {
		t.Errorf("hub after a sync = standing %s, sync level %s, want none and ok", hub.Standing, hub.SyncLevel)
	}
}
