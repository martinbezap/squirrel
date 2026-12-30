package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
)

// pullDurabilityFixture wires an in-process receiver agent (own store,
// seeded destination vector) and an initiator config whose [nodes.nas]
// block dials the httptest URL, so the agent's pull runs end-to-end
// without a network listener.
type pullDurabilityFixture struct {
	configPath string
	dbPath     string
	recvStore  *store.Store
}

// mutable is the mode of a folder whose edits and deletions travel.
var mutable = pathselect.Mode{Name: pathselect.ModeMutable}

func newPullDurabilityFixture(t *testing.T) pullDurabilityFixture {
	t.Helper()
	return newPullDurabilityFixtureOf(t, mutable)
}

// newPullDurabilityFixtureOf is newPullDurabilityFixture with a hub whose folder
// has mode.
func newPullDurabilityFixtureOf(t *testing.T, mode pathselect.Mode) pullDurabilityFixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()

	recvVolPath := filepath.Join(root, "recv", "pics")
	if err := os.MkdirAll(recvVolPath, 0o755); err != nil {
		t.Fatalf("mkdir receiver volume: %v", err)
	}
	recvStore, err := store.OpenWithOptions(filepath.Join(root, "recv.db"), store.OpenOptions{NodeName: "nas"})
	if err != nil {
		t.Fatalf("open receiver store: %v", err)
	}
	t.Cleanup(func() { _ = recvStore.Close() })
	srv, err := agent.New(agent.Config{
		Listen:  "127.0.0.1:0",
		Token:   "test-token",
		Version: "test",
		Live:    config.NewLive(&config.Config{Volumes: map[string]*config.Volume{"pics": {Name: "pics", Path: recvVolPath, Mode: mode}}}),
	}, recvStore)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	v, err := recvStore.CreateVolume(ctx, "pics", recvVolPath)
	if err != nil {
		t.Fatalf("seed receiver volume: %v", err)
	}
	self, err := recvStore.GetSelfNode(ctx)
	if err != nil {
		t.Fatalf("GetSelfNode: %v", err)
	}
	if err := recvStore.UpsertDestinationRunID(ctx, v.ID, "offsite-a", self.ID, 12, false); err != nil {
		t.Fatalf("seed receiver component: %v", err)
	}

	srcVol := filepath.Join(root, "src")
	if err := os.MkdirAll(srcVol, 0o755); err != nil {
		t.Fatalf("mkdir source volume: %v", err)
	}
	writeTestFile(t, filepath.Join(srcVol, "a.txt"), "alpha")
	dbPath := filepath.Join(root, "index.db")
	configPath := filepath.Join(root, "config.toml")
	body := fmt.Sprintf(`db = %q

[volumes.pics]
path = %q
offload_requires = ["offsite-a"]

[nodes.nas]
endpoint = %q
auth     = { bearer = "test-token" }
`, dbPath, srcVol, ts.URL)
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return pullDurabilityFixture{configPath: configPath, dbPath: dbPath, recvStore: recvStore}
}

// TestAgentDurabilityPull: the peer's component lands in the local
// destination_run_ids, and a locally higher one stays as it is, which the pull
// records as partial.
func TestAgentDurabilityPull(t *testing.T) {
	f := newPullDurabilityFixture(t)
	ctx := context.Background()
	runCLI(t, "--config", f.configPath, "index", "pics")
	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	s, err := store.Open(f.dbPath)
	if err != nil {
		t.Fatalf("open local store: %v", err)
	}
	defer s.Close()
	pull := buildSchedulerDurabilityPuller(config.NewLive(cfg), s)

	if rep := pull(ctx, cfg.Volumes["pics"], "nas"); rep.Status != store.RunStatusSuccess || rep.Fetched != 1 || rep.Applied != 1 {
		t.Fatalf("pull = %+v, want success with one component", rep)
	}
	v, err := s.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatalf("local volume: %v", err)
	}
	origin, err := s.GetNodeByName(ctx, "nas")
	if err != nil {
		t.Fatalf("local origin row for nas: %v", err)
	}
	if err := s.UpsertDestinationRunIDPulled(ctx, v.ID, "offsite-a", origin.ID, 20, "", origin.ID, 0); err != nil {
		t.Fatalf("raise local floor: %v", err)
	}

	if rep := pull(ctx, cfg.Volumes["pics"], "nas"); rep.Status != store.RunStatusPartial || rep.Rewinds != 1 {
		t.Fatalf("pull over a higher floor = %+v, want partial with one rewind", rep)
	}
	got, err := s.GetDestinationRunID(ctx, v.ID, "offsite-a", origin.ID)
	if err != nil {
		t.Fatalf("GetDestinationRunID: %v", err)
	}
	if got.OriginRunID != 20 {
		t.Fatalf("offsite-a component = %d, want 20", got.OriginRunID)
	}
}
