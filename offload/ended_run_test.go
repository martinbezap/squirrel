package offload

import (
	"context"

	"github.com/mbertschler/squirrel/store"
)

// endRunningRuns ends every running run as aborted while its process works on,
// as `squirrel runs fail` ends one from outside.
func endRunningRuns(ctx context.Context, s *store.Store) error {
	runs, err := s.ListRuns(ctx, store.ListRunsOpts{})
	if err != nil {
		return err
	}
	for _, r := range runs {
		if r.Status != store.RunStatusRunning {
			continue
		}
		if err := s.FinishRun(ctx, r.ID, store.RunStatusAborted, "ended from outside", r.FileCount); err != nil {
			return err
		}
	}
	return nil
}
