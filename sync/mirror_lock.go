package sync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mbertschler/squirrel/store"
)

// A verify pass holds a volume's tree for one copy at a time, so a holder that
// outlasts mirrorLockWait is another push.
const (
	mirrorLockWait  = 5 * time.Second
	mirrorLockRetry = 10 * time.Millisecond
)

// lockTree reserves the volume's tree on the destination until Push returns:
// this push alone moves what is there, and what it plans from the records
// stays true. It is the operating system's lock, so it holds as long as the
// process lives, whatever the run records say.
func (h *mirrorHandler) lockTree(ctx context.Context, volumeID, runID int64) error {
	giveUp := time.After(mirrorLockWait)
	for {
		lock, err := h.store.LockSync(h.vol.Name, h.dest.Name)
		if err == nil {
			h.lock = lock
			return h.requireRunning(ctx, runID)
		}
		if !errors.Is(err, store.ErrSyncLocked) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-giveUp:
			return h.stillWorking(ctx, volumeID, runID, err)
		case <-time.After(mirrorLockRetry):
		}
	}
}

func (h *mirrorHandler) unlockTree() {
	if h.lock != nil {
		_ = h.lock.Close()
		h.lock = nil
	}
}

// requireRunning refuses a push whose run was ended before it had the tree:
// another push may have run since, and an index or an offload may be running.
func (h *mirrorHandler) requireRunning(ctx context.Context, runID int64) error {
	run, err := h.store.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	if run.Status != store.RunStatusRunning {
		return fmt.Errorf("sync of %s → %s: run %d was ended before it could start its work, so it changed nothing; run `squirrel sync %s --to %s` again: %w",
			h.vol.Name, h.dest.Name, runID, h.vol.Name, h.dest.Name, ErrRefused)
	}
	return nil
}

// stillWorking refuses a push that found the tree held although its run could
// begin: the holder is an earlier push whose run has ended.
func (h *mirrorHandler) stillWorking(ctx context.Context, volumeID, runID int64, held error) error {
	runs, err := h.store.ListRuns(ctx, store.ListRunsOpts{VolumeID: &volumeID, Descending: true})
	if err != nil {
		return err
	}
	for _, r := range runs {
		if r.ID < runID && r.Kind == store.RunKindSync && r.Destination.String == h.dest.Name && r.Status != store.RunStatusRefused {
			return fmt.Errorf("%w; that run has ended, but its process still works on the destination: %w",
				alreadyRunningErr(h.vol.Name, h.dest.Name, &r), ErrRefused)
		}
	}
	return fmt.Errorf("%w: %w", held, ErrRefused)
}
