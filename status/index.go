package status

import (
	"context"
	"fmt"

	"github.com/mbertschler/squirrel/store"
)

// IndexState says how far the index of a folder can be relied on.
type IndexState int

const (
	// IndexNever is a folder without an index run which ended with an outcome.
	IndexNever IndexState = iota
	// IndexComplete is a folder whose last index run read everything.
	IndexComplete
	// IndexIncomplete is a folder whose last index run couldn't read some paths.
	IndexIncomplete
	// IndexFailing is a folder whose last index run failed.
	IndexFailing
)

// Index is the state of the index of a folder.
type Index struct {
	State IndexState
	// Reason is the error of the last run of an IndexIncomplete or IndexFailing
	// folder.
	Reason string
}

// ReadIndex works out the state of the index of a folder from its last index run
// with an outcome: success, partial or failed. A run which still works or was
// aborted leaves the state as it was.
func ReadIndex(ctx context.Context, s *store.Store, volumeID int64) (Index, error) {
	run, err := s.LatestFinishedRun(ctx, store.RunKindIndex, volumeID)
	if store.IsNotFound(err) {
		return Index{}, nil
	}
	if err != nil {
		return Index{}, fmt.Errorf("look up the last index run: %w", err)
	}
	switch run.Status {
	case store.RunStatusSuccess:
		return Index{State: IndexComplete}, nil
	case store.RunStatusPartial:
		return Index{State: IndexIncomplete, Reason: run.Error.String}, nil
	default:
		return Index{State: IndexFailing, Reason: run.Error.String}, nil
	}
}
