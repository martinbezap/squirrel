package offload

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// receiveAndDie commits rel, a copy of the indexed file from, as a sync from
// nas does when it dies before it ends its run.
func receiveAndDie(t *testing.T, s *store.Store, root, from, rel string) {
	t.Helper()
	ctx := context.Background()
	v := testVolume(t, s)
	nas, err := s.GetOrCreateOriginNode(ctx, "nas")
	if err != nil {
		t.Fatal(err)
	}
	runID, err := s.BeginPeerSyncRun(ctx, v.ID, nas.ID, 1, "nas")
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(root, from))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, rel), string(body))
	info, err := os.Stat(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	row := rowAt(t, s, v.ID, from)
	row.Path, row.MtimeNs = rel, info.ModTime().UnixNano()
	row.FirstSeenRunID, row.LastSeenRunID, row.IndexedAtNs = runID, runID, store.NowNs()
	if err := s.ApplyIndexBatch(ctx, runID, []store.IndexBatchEntry{{Kind: store.BatchOpUpsert, Row: row}}); err != nil {
		t.Fatal(err)
	}
}

// TestOffloadKeepsFileOfARunThatDiedUnended: a file that an unended run
// committed stays through any push, and after the run is ended until a push
// that started later.
func TestOffloadKeepsFileOfARunThatDiedUnended(t *testing.T) {
	ends := map[string]func(ctx context.Context, s *store.Store) error{
		"reaped at agent start": func(ctx context.Context, s *store.Store) error {
			_, err := s.AbortRunningRuns(ctx, "the agent was killed")
			return err
		},
		"failed by hand": func(ctx context.Context, s *store.Store) error {
			runs, err := s.ListRuns(ctx, store.ListRunsOpts{Descending: true})
			if err != nil {
				return err
			}
			for _, r := range runs {
				if r.Status == store.RunStatusRunning {
					return s.FinishRun(ctx, r.ID, store.RunStatusFailed, "marked failed manually", 0)
				}
			}
			return nil
		},
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "a.txt"), "alpha")
			s := setupStore(t)
			ctx := context.Background()
			idx := indexVolume(t, s, root)
			v := testVolume(t, s)
			receiveAndDie(t, s, root, "a.txt", "late.txt")
			seedVector(t, s, v.ID, "t1", selfNode(t, s).ID, idx.RunID)
			opts := Options{Name: volName, Paths: []string{"late.txt"}, Require: []string{"t1"}, Machines: holdsAll("t1")}
			dry := opts
			dry.DryRun = true
			requireRefusedSaying := func(advice string) {
				t.Helper()
				rep, err := Offload(ctx, s, root, dry)
				if err != nil {
					t.Fatal(err)
				}
				f := oneFailure(t, oneResult(t, rep, "late.txt", OutcomeNotDurable), "t1", FailureNotPushed)
				if !strings.Contains(f.Advice, advice) {
					t.Fatalf("advice = %q, want it to contain %q", f.Advice, advice)
				}
			}

			requireRefusedSaying("once that run has ended")
			if _, err := Offload(ctx, s, root, opts); err == nil || !strings.Contains(err.Error(), "already running") {
				t.Fatalf("offload while the run is unended: %v, want a refusal", err)
			}
			if err := end(ctx, s); err != nil {
				t.Fatal(err)
			}
			requireRefusedSaying("the next whole-volume sync to t1 covers it")

			recordPush(t, s, v.ID, "t1")
			rep, err := Offload(ctx, s, root, opts)
			if err != nil {
				t.Fatal(err)
			}
			oneResult(t, rep, "late.txt", OutcomeOffloaded)
			mustBeGone(t, filepath.Join(root, "late.txt"))
		})
	}
}
