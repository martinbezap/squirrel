package status

import (
	"context"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

func endedIndex(t *testing.T, s *store.Store, volumeID int64, status, reason string) {
	t.Helper()
	ctx := context.Background()
	id, err := s.BeginIndexRun(ctx, volumeID, true)
	if err != nil {
		t.Fatalf("BeginIndexRun: %v", err)
	}
	if status == store.RunStatusRunning {
		return
	}
	if err := s.FinishRun(ctx, id, status, reason, 0); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
}

func TestIndexFollowsTheLastRunWithAnOutcome(t *testing.T) {
	const unread = `couldn't read 1 path: "secret.jpg"`
	const waits = "; deletions in this folder wait until they can be read"
	type run struct{ status, reason string }
	ok := run{store.RunStatusSuccess, ""}
	partial := run{store.RunStatusPartial, unread}
	failed := run{store.RunStatusFailed, "permission\ndenied"}
	aborted := run{store.RunStatusAborted, "agent restarted"}
	running := run{store.RunStatusRunning, ""}

	cases := []struct {
		name  string
		runs  []run
		state IndexState
		level Level
		label string
	}{
		{"no run", nil, IndexNever, LevelWarn, "never indexed"},
		{"first still runs", []run{running}, IndexNever, LevelWarn, "never indexed"},
		{"first aborted", []run{aborted}, IndexNever, LevelWarn, "never indexed"},
		{"complete", []run{ok}, IndexComplete, LevelNeutral, "0s ago"},
		{"incomplete", []run{ok, partial}, IndexIncomplete, LevelWarn, "0s ago, incomplete: " + unread + waits},
		{"first failed", []run{failed}, IndexFailing, LevelWarn, "never indexed, failing: permission denied"},
		{"later failed", []run{ok, failed}, IndexFailing, LevelWarn, "0s ago, failing: permission denied"},
		{"complete again", []run{failed, partial, ok}, IndexComplete, LevelNeutral, "0s ago"},
		{"aborted after failed", []run{failed, aborted, running}, IndexFailing, LevelWarn, "never indexed, failing: permission denied"},
		{"running after complete", []run{ok, running}, IndexComplete, LevelNeutral, "0s ago"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := setupStore(t)
			ctx := context.Background()
			root := t.TempDir()
			v, err := s.CreateVolume(ctx, "docs", root)
			if err != nil {
				t.Fatalf("CreateVolume: %v", err)
			}
			for _, r := range c.runs {
				endedIndex(t, s, v.ID, r.status, r.reason)
			}
			rep, err := Build(ctx, s, cfgFor("docs", root, nil, nil, nil, nil))
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			got := rep.Volumes[0]
			// The folder of a successful run carries a marker, which these seeds skip.
			got.MarkerMissing = false
			if got.Index.State != c.state || got.Level() != c.level || IndexLabel(got) != c.label {
				t.Errorf("state %d, level %s, label %q; want %d, %s, %q",
					got.Index.State, got.Level(), IndexLabel(got), c.state, c.level, c.label)
			}
		})
	}
}
