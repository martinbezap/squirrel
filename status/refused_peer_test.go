package status

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

// A refused push to a machine stands over an earlier success there.
func TestBuildShowsARefusedPushToAPeer(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, _ := indexTree(t, s, "home")
	v, err := s.GetVolumeByName(ctx, "home")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	recordPeerSync(t, s, v.ID, "hub")

	cfg := cfgFor("home", root, []string{"hub"}, nil, nil, []string{"hub"})
	cfg.Nodes["hub"].Endpoint = &url.URL{Scheme: "https", Host: "hub.invalid"}
	cfg.Volumes["home"].KeyFile = filepath.Join(root, "key.txt")
	if err := os.WriteFile(cfg.Volumes["home"].KeyFile, []byte("AGE-SECRET-KEY-PQ-1EXAMPLE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pair := sync.Pair{Volume: cfg.Volumes["home"], Node: cfg.Nodes["hub"]}
	if _, err := sync.RunPair(ctx, s, nil, pair, sync.Options{}); !errors.Is(err, sync.ErrRefused) {
		t.Fatalf("RunPair = %v, want a refusal", err)
	}

	_, ts := buildPhotos(t, s, cfg, "hub")
	if ts.Standing != StandingRefused || ts.Level() != LevelCritical || ts.LastOutcome != store.RunStatusRefused {
		t.Errorf("target = standing %s, level %s, last outcome %q, want refused, red, refused",
			ts.Standing, ts.Level(), ts.LastOutcome)
	}
}
