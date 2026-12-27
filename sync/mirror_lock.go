package sync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mbertschler/squirrel/store"
)

// mirrorLockWait outlasts a verify pass, which holds a volume's tree for one
// copy at a time while it takes copies back.
const (
	mirrorLockWait  = 5 * time.Second
	mirrorLockRetry = 10 * time.Millisecond
)

// lockTree reserves the volume's tree on the destination until Push returns:
// this push alone moves what is there, and what it plans from the records
// stays true. It is the operating system's lock, so it lasts as long as the
// process.
func (h *mirrorHandler) lockTree(ctx context.Context, runID int64) error {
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
			return fmt.Errorf("another squirrel process still works in the folder %q on destination %q; run `squirrel sync %s --to %s` again once it has ended. "+
				"If it is the agent and the disk hung, restart the agent to free the folder: %w",
				h.vol.Name, h.dest.Name, h.vol.Name, h.dest.Name, ErrRefused)
		case <-time.After(mirrorLockRetry):
		}
	}
}

// unlockTree lets go of the volume's tree. While a call on the destination that
// was given up on has not returned, the tree stays held, at the longest until
// the process ends: such a call can still move what is there.
func (h *mirrorHandler) unlockTree() {
	lock, pending := h.lock, stalledCounter(h.dest.Name)
	if lock == nil {
		return
	}
	h.lock = nil
	if pending.Load() == 0 {
		_ = lock.Close()
		return
	}
	go func() {
		for pending.Load() > 0 {
			time.Sleep(time.Second)
		}
		_ = lock.Close()
	}()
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
