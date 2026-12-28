package index

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/mbertschler/squirrel/store"
)

// lockVolume keeps other index runs and received syncs off the folder while one
// run writes. An index run that holds it is reported as *ErrAlreadyRunning, and
// a sync from another machine is named with the way to end it.
func lockVolume(ctx context.Context, s *store.Store, vol store.Volume, kind string) (io.Closer, error) {
	lock, err := s.LockVolume(vol.ID)
	if !errors.Is(err, store.ErrVolumeLocked) {
		return lock, err
	}
	runs, listErr := s.ListRuns(ctx, store.ListRunsOpts{VolumeID: &vol.ID, Descending: true})
	if listErr != nil {
		return nil, errors.Join(err, listErr)
	}
	for _, run := range runs {
		switch {
		case run.Status != store.RunStatusRunning:
		case run.Kind == store.RunKindIndex || run.Kind == store.RunKindAudit:
			return nil, &ErrAlreadyRunning{Kind: kind, Volume: vol.Name, Blocker: run}
		case run.Kind == store.RunKindSync && run.PeerNodeID.Valid && !run.Shallow.Valid:
			return nil, fmt.Errorf("%s of %s refused, %w: a sync from another machine is writing into it; "+
				"wait until it has ended, or end it with `squirrel runs fail %d`, then run the command again", kind, vol.Name, err, run.ID)
		}
	}
	return nil, fmt.Errorf("%s of %s refused, %w; run the command again in a moment", kind, vol.Name, err)
}
