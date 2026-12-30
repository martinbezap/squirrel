package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// TestTheAgentsRunnerFetches: the runner that `squirrel agent` gives its
// scheduler brings the hub's new file and reports it, and says why a sync is
// incomplete.
func TestTheAgentsRunnerFetches(t *testing.T) {
	f := newPullDurabilityFixture(t)
	ctx := t.Context()
	hub, err := f.recvStore.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(hub.Path, "dog.jpg"), "a dog")
	if _, err := index.Index(ctx, f.recvStore, hub.Path, index.Options{Name: "pics"}); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "--config", f.configPath, "index", "pics")
	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	kick := buildSchedulerSyncRunner(config.NewLive(cfg), s)

	rep := kick(ctx, cfg.Volumes["pics"], "nas")

	if rep.Err != nil || rep.Status != store.RunStatusSuccess || rep.Fetched != 1 || rep.Incomplete != "" {
		t.Errorf("sync = %+v, want success with one file fetched", rep)
	}
	fetched := filepath.Join(cfg.Volumes["pics"].Path, "dog.jpg")
	if got, err := os.ReadFile(fetched); err != nil || string(got) != "a dog" {
		t.Errorf("the fetched file = %q, %v", got, err)
	}

	writeTestFile(t, filepath.Join(hub.Path, "eel.jpg"), "an eel")
	if _, err := index.Index(ctx, f.recvStore, hub.Path, index.Options{Name: "pics"}); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(hub.Path, "eel.jpg"), "changed since")
	rep = kick(ctx, cfg.Volumes["pics"], "nas")
	if rep.Status != store.RunStatusPartial || !strings.Contains(rep.Incomplete, "eel.jpg") {
		t.Errorf("sync = %+v, want partial over eel.jpg", rep)
	}
}
