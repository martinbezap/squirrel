package status

import (
	"context"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// reportOn records what nas reports about destination: a fingerprint-verified
// component and a push covering run.
func reportOn(t *testing.T, s *store.Store, volID int64, destination string, run int64) {
	t.Helper()
	ctx := context.Background()
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	nas, err := s.GetOrCreateOriginNode(ctx, "nas")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDestinationRunIDPulled(ctx, volID, destination, self.ID, run, store.VerifyMethodFingerprint, nas.ID, store.NowNs(), false); err != nil {
		t.Fatal(err)
	}
	if err := s.MergeDestinationPushFreshness(ctx, volID, destination, self.ID, run); err != nil {
		t.Fatal(err)
	}
}

// pushedToNas indexes photos with three files, records a sync of it to nas and
// returns the config of a laptop that requires required.
func pushedToNas(t *testing.T, s *store.Store, required ...string) (*config.Config, int64, int64) {
	t.Helper()
	root, rep := indexTree(t, s, "photos")
	v, err := s.GetVolumeByName(context.Background(), "photos")
	if err != nil {
		t.Fatal(err)
	}
	recordPeerSync(t, s, v.ID, "nas")
	return cfgFor("photos", root, []string{"nas"}, required, nil, []string{"nas"}), v.ID, rep.RunID
}

func buildPhotos(t *testing.T, s *store.Store, cfg *config.Config, target string) (Report, TargetStatus) {
	t.Helper()
	rep, err := Build(context.Background(), s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	for _, ts := range rep.Volumes[0].Targets {
		if ts.Name == target {
			return rep, ts
		}
	}
	t.Fatalf("no target %s in %+v", target, rep.Volumes[0].Targets)
	return Report{}, TargetStatus{}
}

const neverPushedLine = "this machine has never pushed the volume to s3archive itself: sync it there from this machine, or take s3archive out of offload_requires"

func requireNeverPushed(t *testing.T, rep Report, ts TargetStatus) {
	t.Helper()
	if ts.Level() != LevelWarn || DurableLabel(ts) != "no" || rep.Level().ExitCode() != 1 {
		t.Errorf("target = level %s, durable %q, exit %d, want amber, no, 1", ts.Level(), DurableLabel(ts), rep.Level().ExitCode())
	}
	if got := NeverPushedLabel(ts); got != neverPushedLine {
		t.Errorf("line = %q, want %q", got, neverPushedLine)
	}
}

// TestRequiredTargetOnlyAnotherNodePushesToIsAmber: what nas reports about
// s3archive covers every file here, and the target stays amber.
func TestRequiredTargetOnlyAnotherNodePushesToIsAmber(t *testing.T) {
	s := setupStore(t)
	cfg, volID, run := pushedToNas(t, s, "s3archive")
	reportOn(t, s, volID, "s3archive", run)

	rep, ts := buildPhotos(t, s, cfg, "s3archive")
	requireNeverPushed(t, rep, ts)
}

// TestRequiredTargetNeverPushedIsAmberWithoutLocalContent: a receive-only
// machine that requires s3archive is amber too.
func TestRequiredTargetNeverPushedIsAmberWithoutLocalContent(t *testing.T) {
	s := setupStore(t)
	root := t.TempDir()
	if _, err := index.Index(context.Background(), s, root, index.Options{Name: "photos"}); err != nil {
		t.Fatal(err)
	}

	rep, ts := buildPhotos(t, s, cfgFor("photos", root, nil, []string{"s3archive"}, nil, nil), "s3archive")
	requireNeverPushed(t, rep, ts)
}

// TestRequiredSyncTargetAwaitsItsFirstPushWithoutTheLine covers a target that
// this node syncs to.
func TestRequiredSyncTargetAwaitsItsFirstPushWithoutTheLine(t *testing.T) {
	s := setupStore(t)
	root, _ := indexTree(t, s, "photos")

	_, ts := buildPhotos(t, s, cfgFor("photos", root, []string{"nas"}, []string{"nas"}, nil, []string{"nas"}), "nas")
	if line := NeverPushedLabel(ts); line != "" {
		t.Errorf("line = %q, want none for a target in sync_to", line)
	}
}

// TestPulledRecordNeverCoversATarget: nas reports a destination of the same
// name as a disk this machine syncs to and has not pushed to yet.
func TestPulledRecordNeverCoversATarget(t *testing.T) {
	for name, required := range map[string][]string{"sync": nil, "sync and offload": {"usb"}} {
		t.Run(name, func(t *testing.T) {
			s := setupStore(t)
			root, rep := indexTree(t, s, "photos")
			v, err := s.GetVolumeByName(context.Background(), "photos")
			if err != nil {
				t.Fatal(err)
			}
			reportOn(t, s, v.ID, "usb", rep.RunID)

			_, ts := buildPhotos(t, s, cfgFor("photos", root, []string{"usb"}, required, []string{"usb"}, nil), "usb")
			if got := DurableLabel(ts); got == "yes" {
				t.Errorf("durable = %q on another machine's report alone", got)
			}
		})
	}
}

// TestRequiredTargetPushedBeforeItLeftSyncTo: a push on record keeps the
// target's own coverage, without the line.
func TestRequiredTargetPushedBeforeItLeftSyncTo(t *testing.T) {
	s := setupStore(t)
	cfg, volID, run := pushedToNas(t, s, "s3archive")
	cfg.Nodes["s3archive"] = &config.Node{Name: "s3archive"}
	recordPeerSync(t, s, volID, "s3archive")
	self, err := s.GetSelfNode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDestinationRunIDVerified(context.Background(), volID, "s3archive", self.ID, run, store.VerifyMethodPeer, false); err != nil {
		t.Fatal(err)
	}

	_, ts := buildPhotos(t, s, cfg, "s3archive")
	if DurableLabel(ts) != "yes" || NeverPushedLabel(ts) != "" {
		t.Errorf("target = durable %q, line %q, want yes and no line", DurableLabel(ts), NeverPushedLabel(ts))
	}
}

// TestRequiredNameDeclaredNowhereCountsNothingOffloadable: the records still
// cover every file for nas after the config has lost it.
func TestRequiredNameDeclaredNowhereCountsNothingOffloadable(t *testing.T) {
	s := setupStore(t)
	cfg, volID, run := pushedToNas(t, s, "nas")
	self, err := s.GetSelfNode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDestinationRunIDVerified(context.Background(), volID, "nas", self.ID, run, store.VerifyMethodPeer, false); err != nil {
		t.Fatal(err)
	}
	rep, ts := buildPhotos(t, s, cfg, "nas")
	if tally := rep.Volumes[0].Offload; DurableLabel(ts) != "yes" || tally.OffloadableFiles != 3 {
		t.Fatalf("with nas declared: durable %q, tally %+v, want yes and 3 files", DurableLabel(ts), tally)
	}

	delete(cfg.Nodes, "nas")
	cfg.Volumes["photos"].SyncTo = nil

	rep, ts = buildPhotos(t, s, cfg, "nas")
	if ts.Level() != LevelWarn || DurableLabel(ts) != "no" {
		t.Errorf("target = level %s, durable %q, want amber, no", ts.Level(), DurableLabel(ts))
	}
	if tally := rep.Volumes[0].Offload; tally.OffloadableFiles != 0 || tally.OffloadableBytes != 0 {
		t.Errorf("tally = %+v, want nothing offloadable", tally)
	}
}

// TestUnnamedDestinationChangesNoLevel: a report about a destination that the
// config doesn't name shows in the fleet block and scores nothing.
func TestUnnamedDestinationChangesNoLevel(t *testing.T) {
	s := setupStore(t)
	cfg, volID, run := pushedToNas(t, s)
	before, _ := buildPhotos(t, s, cfg, "nas")
	reportOn(t, s, volID, "elsewhere", run-1)

	after, _ := buildPhotos(t, s, cfg, "nas")
	if before.Level() != after.Level() {
		t.Errorf("level = %s, want %s as before the report", after.Level(), before.Level())
	}
	fleet := after.Volumes[0].Fleet
	if len(fleet) != len(before.Volumes[0].Fleet)+1 {
		t.Errorf("fleet = %+v, want a row for elsewhere", fleet)
	}
}
