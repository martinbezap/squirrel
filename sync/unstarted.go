package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/mbertschler/squirrel/store"
)

// errAlreadyRunning reports that a run in flight kept a push from starting.
var errAlreadyRunning = errors.New("already running")

// ErrIndexRunning reports that an index run of the folder kept a push from
// starting.
var ErrIndexRunning = fmt.Errorf("has to wait, an index run of the folder is %w", errAlreadyRunning)

// RecordUnstarted records one refused run for a push of p that cause stopped
// before it had a run of its own, so that status shows it and the agent counts
// it for its interval. It returns cause.
//
// It records none where the push is to be tried again at once, because a run in
// flight blocked it or the caller is stopping, and none for a volume the index
// holds no row for, which a run needs.
func RecordUnstarted(ctx context.Context, s *store.Store, p Pair, rep Report, cause error) (Report, error) {
	if ctx.Err() != nil || errors.Is(cause, errAlreadyRunning) {
		return rep, cause
	}
	vol, err := s.GetVolumeByName(ctx, p.Volume.Name)
	if store.IsNotFound(err) {
		return rep, cause
	}
	if err != nil {
		return rep, fmt.Errorf("%w (also failed to record it as a run: %w)", cause, err)
	}
	spec, err := refusedRunSpec(ctx, s, vol.ID, p)
	if err != nil {
		return rep, fmt.Errorf("%w (also failed to record it as a run: %w)", cause, err)
	}
	return recordSyncRefusal(ctx, s, spec, &rep, cause)
}

// refusedRunSpec names the target of a refused push, with the machine's row for
// a push to a machine. The row is looked up by name alone, so that a machine
// under this node's own name gets this node's row.
func refusedRunSpec(ctx context.Context, s *store.Store, volID int64, p Pair) (store.SyncRunSpec, error) {
	spec := store.SyncRunSpec{VolumeID: volID, Destination: p.TargetName()}
	if p.Node == nil {
		return spec, nil
	}
	peer, err := s.GetOrCreateOriginNode(ctx, p.Node.Name)
	if err != nil {
		return spec, fmt.Errorf("record peer node: %w", err)
	}
	spec.PeerNodeID = sql.NullInt64{Int64: peer.ID, Valid: true}
	return spec, nil
}
