package store

import (
	"context"
	"testing"
)

type recordedPass struct {
	note, status string
}

const (
	fullPass    = "objects=1 verified=1 unchecked=0 paths=0"
	partialRead = "objects=1 verified=0 unchecked=1 paths=0"
	// resetStep and runningPass stand for history that is no finished pass.
	resetStep   = "reset"
	runningPass = "running"
)

func recordVerifyPass(t *testing.T, s *Store, destination string, p recordedPass) int64 {
	t.Helper()
	ctx := context.Background()
	if p.status == resetStep {
		runID, _, err := s.ResetDestination(ctx, destination)
		if err != nil {
			t.Fatalf("reset: %v", err)
		}
		return runID
	}
	runID, err := s.BeginRemoteVerifyRun(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := s.AppendRunAudit(ctx, RunAuditEntry{
		RunID: runID, Transition: TransitionVerifyDestination,
		Note: "destination=" + destination + " " + p.note,
	}); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if p.status != runningPass {
		if err := s.FinishRun(ctx, runID, p.status, "reason "+p.status, 1); err != nil {
			t.Fatalf("finish: %v", err)
		}
	}
	return runID
}

func TestStandingVerifyFailures(t *testing.T) {
	failed := recordedPass{fullPass, RunStatusFailed}
	clean := recordedPass{fullPass, RunStatusSuccess}
	skipped := recordedPass{partialRead, RunStatusSuccess}
	cases := []struct {
		name    string
		history []recordedPass
		// standing is the index of the pass whose failure stands, -1 for none.
		standing int
	}{
		{"never verified", nil, -1},
		{"clean", []recordedPass{clean}, -1},
		{"failed", []recordedPass{clean, failed}, 1},
		{"findings", []recordedPass{{fullPass, RunStatusPartial}}, 0},
		{"the latest failure is the one reported", []recordedPass{failed, failed}, 1},
		{"full pass after a failure", []recordedPass{failed, clean}, -1},
		{"success that names no unchecked count", []recordedPass{failed, {"objects=1", RunStatusSuccess}}, -1},
		{"success with unchecked alone", []recordedPass{skipped}, -1},
		{"success with unchecked after a failure", []recordedPass{failed, skipped, skipped}, 0},
		{"success with unchecked after a full pass", []recordedPass{failed, clean, skipped}, -1},
		{"running pass after a failure", []recordedPass{failed, {fullPass, runningPass}}, 0},
		{"aborted pass after a failure", []recordedPass{failed, {fullPass, RunStatusAborted}}, 0},
		{"aborted pass alone", []recordedPass{{fullPass, RunStatusAborted}}, -1},
		{"reset after a failure", []recordedPass{failed, {status: resetStep}}, -1},
		{"failure after a reset", []recordedPass{{status: resetStep}, failed}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t)
			var runs []int64
			for _, p := range tc.history {
				runs = append(runs, recordVerifyPass(t, s, "disk", p))
			}
			got, err := s.StandingVerifyFailures(context.Background())
			if err != nil {
				t.Fatalf("StandingVerifyFailures: %v", err)
			}
			if tc.standing < 0 {
				if len(got) != 0 {
					t.Fatalf("failures = %+v, want none", got)
				}
				return
			}
			want := "reason " + tc.history[tc.standing].status
			if f := got["disk"]; len(got) != 1 || f.RunID != runs[tc.standing] || f.Reason != want || f.EndedAtNs == 0 {
				t.Fatalf("failures = %+v, want run %d with %q", got, runs[tc.standing], want)
			}
		})
	}
}

// Destinations whose names share a prefix answer only for themselves.
func TestStandingVerifyFailuresKeepsDestinationsApart(t *testing.T) {
	s := openTestStore(t)
	recordVerifyPass(t, s, "disk", recordedPass{fullPass, RunStatusFailed})
	recordVerifyPass(t, s, "disk2", recordedPass{fullPass, RunStatusFailed})
	recordVerifyPass(t, s, "disk2", recordedPass{fullPass, RunStatusSuccess})
	recordVerifyPass(t, s, "disk2", recordedPass{status: resetStep})

	got, err := s.StandingVerifyFailures(context.Background())
	if err != nil {
		t.Fatalf("StandingVerifyFailures: %v", err)
	}
	if _, ok := got["disk"]; len(got) != 1 || !ok {
		t.Fatalf("failures = %+v, want disk alone", got)
	}
}
