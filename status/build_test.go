package status

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

func setupStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "status.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// indexTree writes three files into a fresh directory and indexes it as
// volume name, returning the root and the index run.
func indexTree(t *testing.T, s *store.Store, name string) (string, index.Report) {
	t.Helper()
	root := t.TempDir()
	for _, n := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(root, n), []byte("content-"+n), 0o644); err != nil {
			t.Fatalf("write %s: %v", n, err)
		}
	}
	rep, err := index.Index(context.Background(), s, root, index.Options{Name: name, Workers: 2})
	if err != nil || rep.Errors > 0 {
		t.Fatalf("index %s: err=%v errors=%v", name, err, rep.ErrorList)
	}
	return root, rep
}

// cfgFor builds a minimal config with one volume and its targets. Every
// volume gets a one-hour sync cadence so a fresh sync reads as on-time.
func cfgFor(volName, root string, syncTo, requires []string, dests, nodes []string) *config.Config {
	cfg := &config.Config{
		Volumes:      map[string]*config.Volume{},
		Destinations: map[string]*config.Destination{},
		Nodes:        map[string]*config.Node{},
	}
	cfg.Volumes[volName] = &config.Volume{
		Name:            volName,
		Path:            root,
		SyncTo:          syncTo,
		OffloadRequires: requires,
		SyncEvery:       time.Hour,
	}
	for _, d := range dests {
		cfg.Destinations[d] = &config.Destination{Name: d, Type: "sftp", Format: config.FormatEncrypted}
	}
	for _, n := range nodes {
		cfg.Nodes[n] = &config.Node{Name: n}
	}
	return cfg
}

func recordSuccessfulSync(t *testing.T, s *store.Store, volID int64, dest string) {
	t.Helper()
	recordSyncRun(t, s, store.SyncRunSpec{VolumeID: volID, Destination: dest})
}

// recordPeerSync is recordSuccessfulSync for a target that is a peer node.
func recordPeerSync(t *testing.T, s *store.Store, volID int64, name string) {
	t.Helper()
	peer, err := s.GetOrCreateOriginNode(context.Background(), name)
	if err != nil {
		t.Fatalf("GetOrCreateOriginNode(%s): %v", name, err)
	}
	recordSyncRun(t, s, store.SyncRunSpec{VolumeID: volID, Destination: name, PeerNodeID: sql.NullInt64{Int64: peer.ID, Valid: true}})
}

func recordSyncRun(t *testing.T, s *store.Store, spec store.SyncRunSpec) {
	t.Helper()
	dest := spec.Destination
	id, blocker, err := s.BeginSyncRunIfClear(context.Background(), spec)
	if err != nil || blocker != nil {
		t.Fatalf("BeginSyncRunIfClear(%s): err=%v blocker=%+v", dest, err, blocker)
	}
	if err := s.FinishRun(context.Background(), id, store.RunStatusSuccess, "", 3); err != nil {
		t.Fatalf("FinishRun(%s): %v", dest, err)
	}
}

// TestBuildFullyDurable exercises the happy path end to end: an indexed
// volume, a fresh successful sync, a content-verified durability vector
// covering the local origin, and an offload policy — everything green and
// every file offloadable.
func TestBuildFullyDurable(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, idx := indexTree(t, s, "photos")
	v, err := s.GetVolumeByName(ctx, "photos")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatalf("GetSelfNode: %v", err)
	}
	if err := s.UpsertDestinationRunIDVerified(ctx, v.ID, "dest", self.ID, idx.RunID, store.VerifyMethodPeer, false); err != nil {
		t.Fatalf("seed vector: %v", err)
	}
	recordPeerSync(t, s, v.ID, "dest")

	cfg := cfgFor("photos", root, []string{"dest"}, []string{"dest"}, nil, []string{"dest"})
	rep, err := Build(ctx, s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(rep.Volumes) != 1 {
		t.Fatalf("volumes = %d, want 1", len(rep.Volumes))
	}
	vs := rep.Volumes[0]
	if vs.Index.State != IndexComplete || vs.LastIndexAgo == nil {
		t.Fatalf("volume not indexed/aged: %+v", vs)
	}
	if len(vs.Targets) != 1 {
		t.Fatalf("targets = %d, want 1", len(vs.Targets))
	}
	tg := vs.Targets[0]
	if tg.Kind != KindNode || !tg.SyncTarget || !tg.Required {
		t.Errorf("target role wrong: %+v", tg)
	}
	if tg.Standing != StandingNone || tg.SyncLevel != LevelOK {
		t.Errorf("target coverage = standing %v level %v, want none/ok", tg.Standing, tg.SyncLevel)
	}
	if tg.Durability == nil || !tg.Durability.LocalContent || tg.Durability.Durable != DurableYes || tg.Durability.Method != store.VerifyMethodPeer {
		t.Errorf("durability wrong: %+v", tg.Durability)
	}
	if !vs.Offload.Applicable || vs.Offload.OffloadableFiles != 3 || vs.Offload.PresentFiles != 3 {
		t.Errorf("offload readiness wrong: %+v", vs.Offload)
	}
	if vs.Offload.OffloadableBytes != vs.Offload.PresentBytes || vs.Offload.OffloadableBytes == 0 {
		t.Errorf("offload bytes wrong: %+v", vs.Offload)
	}
	if rep.Level() != LevelOK {
		t.Errorf("report level = %v, want ok", rep.Level())
	}
}

// TestBuildResetForgetsEarlierSyncs: a sync from before the destination's
// last reset leaves the target never synced, and a push refused after it is
// red even when its reason names --init.
func TestBuildResetForgetsEarlierSyncs(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, _ := indexTree(t, s, "photos")
	v, err := s.GetVolumeByName(ctx, "photos")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	cfg := cfgFor("photos", root, []string{"dest"}, nil, []string{"dest"}, nil)
	target := func() TargetStatus {
		t.Helper()
		rep, err := Build(ctx, s, cfg)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		return rep.Volumes[0].Targets[0]
	}
	recordSuccessfulSync(t, s, v.ID, "dest")
	if tg := target(); tg.Level() != LevelOK {
		t.Fatalf("before the reset: %+v, want green", tg)
	}

	if _, _, err := s.ResetDestination(ctx, "dest"); err != nil {
		t.Fatalf("ResetDestination: %v", err)
	}
	if tg := target(); tg.Level() != LevelWarn || StateLabel(tg) != "never-synced" || LastSyncLabel(tg) != "never" {
		t.Fatalf("after the reset: %+v, want amber never-synced", tg)
	}

	id, _, err := s.BeginSyncRunIfClear(ctx, store.SyncRunSpec{VolumeID: v.ID, Destination: "dest"})
	if err != nil {
		t.Fatalf("BeginSyncRunIfClear: %v", err)
	}
	if err := s.FinishRun(ctx, id, store.RunStatusRefused, "sync with `--init`: refused", 0); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	if tg := target(); tg.Level() != LevelCritical || StateLabel(tg) != "refused" {
		t.Fatalf("after the refused push: %+v, want red refused", tg)
	}

	recordSuccessfulSync(t, s, v.ID, "dest")
	if tg := target(); tg.Level() != LevelOK {
		t.Fatalf("after the next sync: %+v, want green", tg)
	}
}

// TestBuildResetKeepsARequiredTargetsSync: a target only in offload_requires
// keeps its last sync after a reset, so it doesn't read as never pushed.
func TestBuildResetKeepsARequiredTargetsSync(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, _ := indexTree(t, s, "photos")
	v, err := s.GetVolumeByName(ctx, "photos")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	recordSuccessfulSync(t, s, v.ID, "dest")
	if _, _, err := s.ResetDestination(ctx, "dest"); err != nil {
		t.Fatalf("ResetDestination: %v", err)
	}

	rep, err := Build(ctx, s, cfgFor("photos", root, nil, []string{"dest"}, []string{"dest"}, nil))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if tg := rep.Volumes[0].Targets[0]; tg.LastSyncAgo == nil || NeverPushedLabel(tg) != "" {
		t.Fatalf("after the reset: %+v, %q; want its last sync kept", tg, NeverPushedLabel(tg))
	}
}

// TestBuildNeedsBootstrap: a refused sync whose reason names --init, with
// no prior success, is the amber one-time-bootstrap state — not red.
func TestBuildNeedsBootstrap(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, _ := indexTree(t, s, "docs")
	v, _ := s.GetVolumeByName(ctx, "docs")
	id, err := s.BeginRun(ctx, store.RunKindSync, v.ID, "dest")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := s.FinishRun(ctx, id, store.RunStatusRefused, "destination \"dest\" has no marker — re-run with --init to bootstrap", 0); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	cfg := cfgFor("docs", root, []string{"dest"}, nil, []string{"dest"}, nil)
	rep, err := Build(ctx, s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	tg := rep.Volumes[0].Targets[0]
	if tg.Standing != StandingNeedsBootstrap {
		t.Errorf("standing = %v, want needs-bootstrap", tg.Standing)
	}
	if rep.Level() != LevelWarn {
		t.Errorf("report level = %v, want amber", rep.Level())
	}
}

// TestBuildAlarm: a latched destination alarm reddens its target.
func TestBuildAlarm(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, idx := indexTree(t, s, "media")
	if _, err := s.RaiseDestinationAlarm(ctx, "dest", store.AlarmKindVerifyMismatch, "checksum mismatch on object", idx.RunID); err != nil {
		t.Fatalf("RaiseDestinationAlarm: %v", err)
	}
	cfg := cfgFor("media", root, []string{"dest"}, nil, []string{"dest"}, nil)
	rep, err := Build(ctx, s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	tg := rep.Volumes[0].Targets[0]
	if tg.Standing != StandingAlarm || tg.StandingDetail == "" {
		t.Errorf("standing = %v detail=%q, want alarm", tg.Standing, tg.StandingDetail)
	}
	if rep.Level() != LevelCritical {
		t.Errorf("report level = %v, want red", rep.Level())
	}
}

// TestBuildConfigDrift: a standing config-drift latch (F9) surfaces on the
// report as a node-wide amber, even when every volume is otherwise fine —
// the whole grid was built from a file the agent is no longer running.
func TestBuildConfigDrift(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, _ := indexTree(t, s, "media")
	loaded, disk := make([]byte, 32), make([]byte, 32)
	disk[0] = 1
	if err := s.RaiseConfigDrift(ctx, store.ConfigDriftState{Path: "/etc/squirrel/config.toml", Loaded: loaded, Disk: disk, PendingKeys: []string{"agent.tls"}}); err != nil {
		t.Fatalf("RaiseConfigDrift: %v", err)
	}
	cfg := cfgFor("media", root, nil, nil, nil, nil)
	rep, err := Build(ctx, s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if rep.ConfigDrift == nil {
		t.Fatal("report carries no config drift, want the standing latch")
	}
	if rep.ConfigDrift.Path != "/etc/squirrel/config.toml" {
		t.Errorf("drift path = %q, want the config path", rep.ConfigDrift.Path)
	}
	if rep.Level() != LevelWarn {
		t.Errorf("report level = %v, want amber", rep.Level())
	}
	label := ConfigDriftLabel(*rep.ConfigDrift)
	if !strings.Contains(label, "agent.tls still need a restart") || !strings.Contains(label, "/etc/squirrel/config.toml") {
		t.Errorf("label = %q, want the restart sentence and the path", label)
	}
}

// TestBuildNoConfigDrift: nothing latched, nothing reported — the healthy
// install must not grow a permanent amber line.
func TestBuildNoConfigDrift(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, _ := indexTree(t, s, "media")
	rep, err := Build(ctx, s, cfgFor("media", root, nil, nil, nil, nil))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if rep.ConfigDrift != nil {
		t.Fatalf("report carries config drift %+v with nothing latched", rep.ConfigDrift)
	}
}

// TestBuildNeverIndexed: a configured-but-unindexed volume is amber and
// lists its planned targets rather than rendering blank (F4).
func TestBuildNeverIndexed(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	cfg := cfgFor("photos", "/does/not/matter", []string{"nas"}, nil, nil, []string{"nas"})
	rep, err := Build(ctx, s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	vs := rep.Volumes[0]
	if vs.Index.State != IndexNever {
		t.Errorf("volume should not be indexed")
	}
	if len(vs.Targets) != 1 || vs.Targets[0].Kind != KindNode {
		t.Errorf("planned targets wrong: %+v", vs.Targets)
	}
	if vs.Level() != LevelWarn {
		t.Errorf("volume level = %v, want amber", vs.Level())
	}
	// No offload policy configured here, so it must not claim one.
	if vs.Offload.Applicable {
		t.Errorf("offload should not be applicable without a policy")
	}
}

// TestBuildNeverIndexedReportsPolicy: a never-indexed volume that DOES
// declare offload_requires must report Applicable so the surface shows its
// policy state, not "no policy" (Copilot review on #177).
func TestBuildNeverIndexedReportsPolicy(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	cfg := cfgFor("photos", "/does/not/matter", []string{"nas"}, []string{"nas", "s3archive"}, nil, []string{"nas"})
	rep, err := Build(ctx, s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	vs := rep.Volumes[0]
	if vs.Index.State != IndexNever {
		t.Errorf("volume should not be indexed")
	}
	if !vs.Offload.Applicable {
		t.Errorf("offload should be applicable — the config declares offload_requires")
	}
	if vs.Offload.OffloadableFiles != 0 || vs.Offload.PresentFiles != 0 {
		t.Errorf("never-indexed volume should report zero counts: %+v", vs.Offload)
	}
}

// TestBuildKnownCounts: handed an earlier count, Build derives the offload line,
// DURABLE and the fleet row from it, and without one for a volume it says
// neither, nor that a place misses nothing.
func TestBuildKnownCounts(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, idx := indexTree(t, s, "photos")
	v, _ := s.GetVolumeByName(ctx, "photos")
	self, _ := s.GetSelfNode(ctx)
	if err := s.UpsertDestinationRunIDVerified(ctx, v.ID, "dest", self.ID, idx.RunID, store.VerifyMethodPeer, false); err != nil {
		t.Fatalf("seed vector: %v", err)
	}
	recordPeerSync(t, s, v.ID, "dest")
	cfg := cfgFor("photos", root, []string{"dest"}, []string{"dest"}, nil, []string{"dest"})
	counted, err := Count(ctx, s, cfg)
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	refused := counted["photos"]
	refused.offload.RefusedFiles = map[string]int{"dest": 1}
	empty := counted["photos"]
	empty.offload, empty.selfMax = OffloadReadiness{Applicable: true}, 0

	for name, c := range map[string]struct {
		known         map[string]Counts
		durable       Durable
		level         Level
		volume        Level
		line, missing string
		state         string
	}{
		"no count yet":    {map[string]Counts{}, DurableUnknown, LevelNeutral, LevelNeutral, "offloadable now: no current count", "—", "unknown"},
		"a counted one":   {counted, DurableYes, LevelOK, LevelOK, "(3 files) of", "0", "same"},
		"with a refusal":  {map[string]Counts{"photos": refused}, DurableNo, LevelWarn, LevelWarn, "(3 files) of", "0", "same"},
		"an empty folder": {map[string]Counts{"photos": empty}, DurableNotApplicable, LevelNeutral, LevelOK, "(0 files) of", "0", "same"},
	} {
		t.Run(name, func(t *testing.T) {
			rep, err := BuildWithOptions(ctx, s, cfg, Options{Known: c.known})
			if err != nil {
				t.Fatalf("BuildWithOptions: %v", err)
			}
			vs := rep.Volumes[0]
			dur := vs.Targets[0].Durability
			if dur.Durable != c.durable || dur.Level != c.level {
				t.Errorf("DURABLE = %s at %v, want %s at %v", dur.Durable, dur.Level, c.durable, c.level)
			}
			if vs.Level() != c.volume {
				t.Errorf("volume level = %v, want %v", vs.Level(), c.volume)
			}
			if got := OffloadLabel(vs.Offload); !strings.Contains(got, c.line) {
				t.Errorf("offload line = %q, want %q in it", got, c.line)
			}
			if p := vs.Fleet[0]; FleetStateLabel(p) != c.state || FleetMissingLabel(p) != c.missing || p.Ahead {
				t.Errorf("fleet row = %s, %s missing, ahead %v; want %s, %s", FleetStateLabel(p), FleetMissingLabel(p), p.Ahead, c.state, c.missing)
			}
		})
	}
}

// TestFleetHasSeenWhatItNoLongerHolds: content a volume holds no file of any
// more has still been seen here, so a place that covers it isn't ahead.
func TestFleetHasSeenWhatItNoLongerHolds(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, idx := indexTree(t, s, "photos")
	v, _ := s.GetVolumeByName(ctx, "photos")
	self, _ := s.GetSelfNode(ctx)
	if err := os.WriteFile(filepath.Join(root, "d.txt"), []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	added, err := index.Index(ctx, s, root, index.Options{Name: "photos"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "d.txt"), []byte("another content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := index.Index(ctx, s, root, index.Options{Name: "photos"}); err != nil {
		t.Fatal(err)
	}
	if added.RunID <= idx.RunID {
		t.Fatalf("runs out of order: %d then %d", idx.RunID, added.RunID)
	}
	if err := s.UpsertDestinationRunIDVerified(ctx, v.ID, "nas", self.ID, added.RunID, store.VerifyMethodPeer, false); err != nil {
		t.Fatalf("seed vector: %v", err)
	}
	cfg := cfgFor("photos", root, []string{"nas"}, nil, nil, []string{"nas"})
	rep, err := Build(ctx, s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if p := fleetPlace(t, rep, "nas"); p.Ahead {
		t.Errorf("place = %+v, want not ahead of content that only history holds", p)
	}
}

// TestBuildRelayedRequiredTarget: a target named only in offload_requires
// (never in sync_to) reads as relayed for coverage but is scored on its
// durability; with no evidence yet it is amber, not red.
func TestBuildRelayedRequiredTarget(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, _ := indexTree(t, s, "photos")
	cfg := cfgFor("photos", root, []string{"nas"}, []string{"nas", "s3archive"}, nil, []string{"nas"})
	rep, err := Build(ctx, s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	var relayed *TargetStatus
	for i := range rep.Volumes[0].Targets {
		if rep.Volumes[0].Targets[i].Name == "s3archive" {
			relayed = &rep.Volumes[0].Targets[i]
		}
	}
	if relayed == nil {
		t.Fatalf("relayed target s3archive missing from grid")
	}
	if relayed.SyncTarget || !relayed.Required || relayed.Kind != KindRelayed {
		t.Errorf("relayed target classification wrong: %+v", relayed)
	}
	if relayed.SyncLevel != LevelNeutral {
		t.Errorf("relayed sync level = %v, want neutral", relayed.SyncLevel)
	}
	if relayed.Durability == nil || relayed.Durability.Durable != DurableNo {
		t.Errorf("relayed durability should be uncovered: %+v", relayed.Durability)
	}
	if relayed.Level() != LevelWarn {
		t.Errorf("relayed target level = %v, want amber (evidence not yet arrived)", relayed.Level())
	}
}

// A sync dated ahead counts by how far ahead it is: past the cadence it reads
// late or stalled, and a small clock error changes nothing.
func TestBuildJudgesASyncDatedAhead(t *testing.T) {
	for _, tc := range []struct {
		ahead time.Duration
		want  Level
	}{{time.Minute, LevelOK}, {2 * time.Hour, LevelWarn}, {30 * 24 * time.Hour, LevelCritical}} {
		s := setupStore(t)
		root, _ := indexTree(t, s, "photos")
		v, err := s.GetVolumeByName(context.Background(), "photos")
		if err != nil {
			t.Fatalf("GetVolumeByName: %v", err)
		}
		freedFixture{t: t, s: s, volID: v.ID}.synced(-tc.ahead)

		rep, disk := buildPhotos(t, s, cfgFor("photos", root, []string{"disk"}, nil, []string{"disk"}, nil), "disk")
		place := rep.Volumes[0].Fleet[0]
		if disk.SyncLevel != tc.want || place.Level != tc.want || rep.Volumes[0].Level() != tc.want {
			t.Errorf("%s ahead: target %s, fleet %s, volume %s, want %s",
				tc.ahead, disk.SyncLevel, place.Level, rep.Volumes[0].Level(), tc.want)
		}
		for _, label := range []string{LastSyncLabel(disk), FleetChangeLabel(place), FleetAsOfLabel(place)} {
			if label != "0s ago" {
				t.Errorf("%s ahead: age %q, want 0s ago", tc.ahead, label)
			}
		}
	}
}

// TestBuildChangedPathIsAmber: a folder that was moved, marker and all, and is
// declared at its new path is one that index, sync and offload refuse.
func TestBuildChangedPathIsAmber(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, _ := indexTree(t, s, "photos")
	v, err := s.GetVolumeByName(ctx, "photos")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	recordSuccessfulSync(t, s, v.ID, "dest")
	moved := root + "-moved"
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	rep, err := Build(ctx, s, cfgFor("photos", moved, []string{"dest"}, nil, []string{"dest"}, nil))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	label := IndexLabel(rep.Volumes[0])
	if rep.Level() != LevelWarn || !strings.Contains(label, fmt.Sprintf("%q", root)) || !strings.Contains(label, fmt.Sprintf("%q", moved)) {
		t.Errorf("level = %v, index %q; want amber, naming %s and %s", rep.Level(), label, root, moved)
	}
}
