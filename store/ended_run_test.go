package store

import (
	"context"
)

// endRunningRuns ends every running run as aborted while its process works on,
// as `squirrel runs fail` ends one from outside.
func endRunningRuns(ctx context.Context, s *Store) error {
	runs, err := s.ListRuns(ctx, ListRunsOpts{})
	if err != nil {
		return err
	}
	for _, r := range runs {
		if r.Status != RunStatusRunning {
			continue
		}
		if err := s.FinishRun(ctx, r.ID, RunStatusAborted, "ended from outside", r.FileCount); err != nil {
			return err
		}
	}
	return nil
}
