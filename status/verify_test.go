package status

import (
	"context"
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
		{"after a partial sync", store.RunStatusPartial, false, LevelWarn, "verify-failed"},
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
			recordFailedVerify(t, s, "dest", "read a:\npermission denied")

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
			if tg.VerifyFailure == nil {
				t.Fatalf("target carries no verify failure")
			}
			line := VerifyFailureLabel(tg)
			for _, want := range []string{"dest: verify failed ", "read a: permission denied", "run `squirrel verify dest`"} {
				if !strings.Contains(line, want) {
					t.Errorf("line %q lacks %q", line, want)
				}
			}
			if strings.Contains(line, "\n") {
				t.Errorf("line %q spans several lines", line)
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
			if f := rep.Volumes[0].Targets[0].VerifyFailure; f != nil {
				t.Errorf("verify failure = %+v, want none", f)
			}
		})
	}
}
