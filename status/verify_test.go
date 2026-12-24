package status

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

func recordFailedVerify(t *testing.T, s *store.Store, dest, reason string) {
	t.Helper()
	ctx := context.Background()
	id, err := s.BeginRemoteVerifyRun(ctx)
	if err != nil {
		t.Fatalf("BeginRemoteVerifyRun: %v", err)
	}
	if err := s.AppendRunAudit(ctx, store.RunAuditEntry{
		RunID: id, Transition: store.TransitionVerifyDestination, Note: "destination=" + dest + " unchecked=1",
	}); err != nil {
		t.Fatalf("AppendRunAudit: %v", err)
	}
	if err := s.FinishRun(ctx, id, store.RunStatusFailed, reason, 1); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
}

// A failed verify raises a target to at least amber and leaves anything worse,
// with its own word, in place.
func TestBuildVerifyFailure(t *testing.T) {
	cases := []struct {
		name     string
		sync     string
		alarm    bool
		level    Level
		stateSay string
	}{
		{"after a successful sync", store.RunStatusSuccess, false, LevelWarn, "verify-failed"},
		{"after a partial sync", store.RunStatusPartial, false, LevelWarn, "partial"},
		{"after a failed sync", store.RunStatusFailed, false, LevelCritical, "failed"},
		{"under an alarm", store.RunStatusSuccess, true, LevelCritical, "alarm"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := setupStore(t)
			ctx := context.Background()
			root, idx := indexTree(t, s, "docs")
			v, err := s.GetVolumeByName(ctx, "docs")
			if err != nil {
				t.Fatalf("GetVolumeByName: %v", err)
			}
			id, err := s.BeginRun(ctx, store.RunKindSync, v.ID, "dest")
			if err != nil {
				t.Fatalf("BeginRun: %v", err)
			}
			if err := s.FinishRun(ctx, id, tc.sync, "", 3); err != nil {
				t.Fatalf("FinishRun: %v", err)
			}
			if tc.alarm {
				if _, err := s.RaiseDestinationAlarm(ctx, "dest", store.AlarmKindVerifyMismatch, "missing=1", idx.RunID); err != nil {
					t.Fatalf("RaiseDestinationAlarm: %v", err)
				}
			}
			recordFailedVerify(t, s, "dest", "read a\r\x1b[2J:\npermission denied")

			rep, err := Build(ctx, s, cfgFor("docs", root, []string{"dest"}, nil, []string{"dest"}, nil))
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			tg := rep.Volumes[0].Targets[0]
			if tg.SyncLevel != tc.level || rep.Level() != tc.level {
				t.Errorf("target level = %v, report level = %v, want %v", tg.SyncLevel, rep.Level(), tc.level)
			}
			if got := StateLabel(tg); got != tc.stateSay {
				t.Errorf("StateLabel = %q, want %q", got, tc.stateSay)
			}
			failures := rep.Volumes[0].VerifyFailures
			if !tg.VerifyFailed || len(failures) != 1 {
				t.Fatalf("target failed = %v, failures = %+v, want one", tg.VerifyFailed, failures)
			}
			line := VerifyFailureLabel(failures[0])
			for _, want := range []string{"dest: verify failed ", "read a  [2J: permission denied", "run `squirrel verify dest`"} {
				if !strings.Contains(line, want) {
					t.Errorf("line %q lacks %q", line, want)
				}
			}
			if strings.ContainsAny(line, "\n\r\x1b") {
				t.Errorf("line %q holds what a terminal would act on", line)
			}
		})
	}
}

// The surfaces name `squirrel verify <destination>`, so the failure shows only
// where that command runs.
func TestBuildVerifyFailureNeedsAVerifiableDestination(t *testing.T) {
	cases := map[string]*config.Destination{
		"not in the config": nil,
		"kopia":             {Name: "dest", Type: "kopia"},
	}
	for name, destination := range cases {
		t.Run(name, func(t *testing.T) {
			s := setupStore(t)
			root, _ := indexTree(t, s, "docs")
			recordFailedVerify(t, s, "dest", "boom")
			cfg := cfgFor("docs", root, []string{"dest"}, nil, nil, nil)
			if destination != nil {
				cfg.Destinations["dest"] = destination
			}
			rep, err := Build(context.Background(), s, cfg)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			if f := rep.Volumes[0].VerifyFailures; len(f) != 0 || rep.Volumes[0].Targets[0].VerifyFailed {
				t.Errorf("verify failures = %+v, want none", f)
			}
		})
	}
}

// Two targets, one only in offload_requires, each with its own failure and
// line.
func TestBuildVerifyFailureOfEachTarget(t *testing.T) {
	s := setupStore(t)
	root, _ := indexTree(t, s, "docs")
	recordFailedVerify(t, s, "disk", "boom")
	recordFailedVerify(t, s, "cold", "bang")
	rep, err := Build(context.Background(), s, cfgFor("docs", root, []string{"disk"}, []string{"cold"}, []string{"disk", "cold"}, nil))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	v := rep.Volumes[0]
	if len(v.VerifyFailures) != 2 || v.VerifyFailures[0].Destination != "disk" || v.VerifyFailures[1].Destination != "cold" {
		t.Fatalf("failures = %+v, want disk and cold", v.VerifyFailures)
	}
	for _, tg := range v.Targets {
		if !tg.VerifyFailed || tg.SyncLevel != LevelWarn || StateLabel(tg) != "verify-failed" {
			t.Errorf("target %s: failed = %v level = %v state = %q", tg.Name, tg.VerifyFailed, tg.SyncLevel, StateLabel(tg))
		}
	}
}

// A destination of the config that no volume names any more still holds what
// was pushed to it: its failure turns the volume amber without a target row.
func TestBuildVerifyFailureWithoutATargetRow(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, idx := indexTree(t, s, "docs")
	v, err := s.GetVolumeByName(ctx, "docs")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatalf("GetSelfNode: %v", err)
	}
	if err := s.UpsertDestinationRunIDVerified(ctx, v.ID, "old", self.ID, idx.RunID, store.VerifyMethodFingerprint, false); err != nil {
		t.Fatalf("seed vector: %v", err)
	}
	recordSuccessfulSync(t, s, v.ID, "dest")
	cfg := cfgFor("docs", root, []string{"dest"}, nil, []string{"dest", "old"}, nil)

	before, err := Build(ctx, s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	recordFailedVerify(t, s, "old", "boom")
	rep, err := Build(ctx, s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	vs := rep.Volumes[0]
	if before.Level() != LevelOK || rep.Level() != LevelWarn {
		t.Errorf("level before = %v, after = %v, want ok then amber", before.Level(), rep.Level())
	}
	if len(vs.VerifyFailures) != 1 || vs.VerifyFailures[0].Destination != "old" || len(vs.Targets) != 1 || vs.Targets[0].VerifyFailed {
		t.Errorf("failures = %+v, targets = %+v, want old listed and dest untouched", vs.VerifyFailures, vs.Targets)
	}
}

// Where a pass found a loss, the line leads to the repair section of the
// verification guide that fits the destination's layout.
func TestVerifyFailureLabelLeadsOutOfALoss(t *testing.T) {
	guide, err := os.ReadFile("../docs/src/content/docs/guides/verification.md")
	if err != nil {
		t.Fatalf("read the guide: %v", err)
	}
	cases := []struct {
		name    string
		failure VerifyFailure
		section string
		runs    bool
	}{
		{"nothing lost", VerifyFailure{Destination: "usb"}, "", true},
		{"packed", VerifyFailure{Destination: "usb", FoundLoss: true}, "Repairing a lost object or pack", true},
		{"mirror", VerifyFailure{Destination: "usb", FoundLoss: true, Mirror: true}, "A mirror copy is gone or changed", false},
	}
	for _, tc := range cases {
		line := VerifyFailureLabel(tc.failure)
		if got := strings.Contains(line, "run `squirrel verify usb`"); got != tc.runs {
			t.Errorf("%s: line %q names the command = %v, want %v", tc.name, line, got, tc.runs)
		}
		if tc.section == "" {
			if strings.Contains(line, "guide") {
				t.Errorf("%s: line %q points to the guide", tc.name, line)
			}
			continue
		}
		if !strings.Contains(line, `"`+tc.section+`" in the verification guide`) {
			t.Errorf("%s: line %q lacks the section %q", tc.name, line, tc.section)
		}
		if !strings.Contains(string(guide), "# "+tc.section+"\n") {
			t.Errorf("the guide has no section %q", tc.section)
		}
	}
}

func TestBuildVerifyFailureCarriesTheLossAndTheLayout(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, _ := indexTree(t, s, "docs")
	id, err := s.BeginRemoteVerifyRun(ctx)
	if err != nil {
		t.Fatalf("BeginRemoteVerifyRun: %v", err)
	}
	if err := s.AppendRunAudit(ctx, store.RunAuditEntry{
		RunID: id, Transition: store.TransitionVerifyDestination, Note: "destination=dest unchecked=0 paths_missing=1",
	}); err != nil {
		t.Fatalf("AppendRunAudit: %v", err)
	}
	if err := s.FinishRun(ctx, id, store.RunStatusPartial, "1 lost", 1); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	cfg := cfgFor("docs", root, []string{"dest"}, nil, []string{"dest"}, nil)
	cfg.Destinations["dest"].Layout = config.LayoutMirror

	rep, err := Build(ctx, s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if f := rep.Volumes[0].VerifyFailures; len(f) != 1 || !f[0].FoundLoss || !f[0].Mirror {
		t.Fatalf("failures = %+v, want a loss on a mirror", f)
	}
}
