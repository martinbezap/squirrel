package status

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// freedOnMachine is a volume docs that syncs to the machine nas and requires
// it, with a.txt freed on the word of nas when freed is set.
func freedOnMachine(t *testing.T, freed bool) (*store.Store, *config.Config) {
	t.Helper()
	ctx := context.Background()
	s := setupStore(t)
	root, _ := indexTree(t, s, "docs")
	v, err := s.GetVolumeByName(ctx, "docs")
	if err != nil {
		t.Fatal(err)
	}
	recordPeerSync(t, s, v.ID, "nas")
	if freed {
		row, err := s.GetByPath(ctx, v.ID, "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		run, _, err := s.BeginOffloadRunIfClear(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, err := range []error{
			s.AppendRunAudit(ctx, store.RunAuditEntry{RunID: run, Transition: store.TransitionOffloadRequire, Note: "nas"}),
			s.MarkOffloaded(ctx, v.ID, "a.txt", row.ContentID, run),
			s.FinishRun(ctx, run, store.RunStatusSuccess, "", 1),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	return s, cfgFor("docs", root, []string{"nas"}, []string{"nas"}, nil, []string{"nas"})
}

// warnAtOnce makes every check and every freeing older than verify_warn_after.
func warnAtOnce(cfg *config.Config) {
	cfg.Agent = &config.Agent{VerifyWarnAfter: time.Nanosecond}
}

func buildMachine(t *testing.T, s *store.Store, cfg *config.Config) (Report, VolumeStatus) {
	t.Helper()
	rep, err := Build(context.Background(), s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return rep, rep.Volumes[0]
}

// TestBuildMachineOverdue: a machine turns amber once files have been freed on
// its word for verify_warn_after without a successful check.
func TestBuildMachineOverdue(t *testing.T) {
	cases := []struct {
		name  string
		freed bool
		setup func(*config.Config)
		line  string
	}{
		{"nothing freed", false, warnAtOnce, ""},
		{"freed just now", true, func(*config.Config) {}, ""},
		{"freed long enough ago", true, warnAtOnce, "nas: holds freed files and has had no successful check yet: run `squirrel verify nas`"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, cfg := freedOnMachine(t, c.freed)
			c.setup(cfg)

			_, v := buildMachine(t, s, cfg)

			if got := failureLines(v); got != c.line {
				t.Errorf("failures = %q, want %q", got, c.line)
			}
			if unverified := v.Targets[0].Unverified; unverified != (c.line != "") {
				t.Errorf("unverified = %v", unverified)
			}
		})
	}
}

// TestBuildMachineFailedCheck is amber with the reason, and the alarm of a
// machine is red with the lost file's name, whatever a later check said.
func TestBuildMachineFailedCheck(t *testing.T) {
	s, cfg := freedOnMachine(t, true)
	recordFailedVerify(t, s, "nas", "no route to nas")

	_, v := buildMachine(t, s, cfg)
	if v.Targets[0].SyncLevel != LevelWarn || !strings.Contains(failureLines(v), "nas: verify failed 0s ago: no route to nas") {
		t.Errorf("level = %v, failures = %q, want amber with the reason", v.Targets[0].SyncLevel, failureLines(v))
	}

	runs, err := s.ListRuns(context.Background(), store.ListRunsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RaiseDestinationAlarm(context.Background(), "nas", store.AlarmKindVerifyMismatch, "the freed file docs/a.txt is lost", runs[0].ID); err != nil {
		t.Fatal(err)
	}
	_, v = buildMachine(t, s, cfg)
	line := failureLines(v)
	if v.Targets[0].SyncLevel != LevelCritical || !strings.Contains(line, "the freed file docs/a.txt is lost") ||
		!strings.Contains(line, `"A machine lost a freed file"`) {
		t.Errorf("level = %v, failures = %q, want red naming the file", v.Targets[0].SyncLevel, line)
	}
}

// TestBuildMachineLastVerified dates the fleet row of a machine that holds
// freed files by its last successful check.
func TestBuildMachineLastVerified(t *testing.T) {
	for _, freed := range []bool{true, false} {
		s, cfg := freedOnMachine(t, freed)
		ctx := context.Background()
		run, err := s.BeginRemoteVerifyRun(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, err := range []error{
			s.AppendRunAudit(ctx, store.RunAuditEntry{RunID: run, Transition: store.TransitionVerifyDestination, Note: "destination=nas unchecked=0 "}),
			s.FinishRun(ctx, run, store.RunStatusSuccess, "", 1),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
		warnAtOnce(cfg)
		cfg.Agent.VerifyWarnAfter = time.Hour

		_, v := buildMachine(t, s, cfg)

		if len(v.Fleet) != 1 || (v.Fleet[0].LastVerifiedAgo != nil) != freed {
			t.Errorf("freed=%v: fleet = %+v, want a date only for freed files", freed, v.Fleet)
		}
		if failureLines(v) != "" {
			t.Errorf("freed=%v: failures = %q after a check", freed, failureLines(v))
		}
	}
}

// TestBuildAlarmOfAnUntargetedMachine lists it node-wide.
func TestBuildAlarmOfAnUntargetedMachine(t *testing.T) {
	s, cfg := freedOnMachine(t, true)
	runs, err := s.ListRuns(context.Background(), store.ListRunsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RaiseDestinationAlarm(context.Background(), "nas", store.AlarmKindVerifyMismatch, "the freed file docs/a.txt is lost", runs[0].ID); err != nil {
		t.Fatal(err)
	}
	cfg.Volumes["docs"].SyncTo, cfg.Volumes["docs"].OffloadRequires = nil, nil

	rep, _ := buildMachine(t, s, cfg)

	if len(rep.UntargetedAlarms) != 1 || rep.Level() != LevelCritical {
		t.Errorf("untargeted = %+v, level = %v, want the alarm of nas, red", rep.UntargetedAlarms, rep.Level())
	}
}
