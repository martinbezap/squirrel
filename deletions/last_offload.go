package deletions

import (
	"context"
	"fmt"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// KnowsLastOffload reports whether the index has the last offload that the marker of
// the folder in root names. One that doesn't is a copy from before it, or belongs to
// another installation, and lists files which that offload removed.
func KnowsLastOffload(ctx context.Context, s *store.Store, root string) (bool, error) {
	marker, err := volmark.Read(root)
	if err != nil || marker.LastOffload == nil {
		return err == nil, err
	}
	run, err := s.GetRun(ctx, marker.LastOffload.Run)
	if store.IsNotFound(err) {
		return false, nil
	}
	return err == nil && run.StartedAtNs == marker.LastOffload.StartedAtNs, err
}

// MarkOffload names the run in the marker of the volume's folder, before it removes a
// file there. An index that doesn't know the offload named so far forgets what it
// agreed on with every peer.
func MarkOffload(ctx context.Context, s *store.Store, root string, volumeID, runID int64) error {
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	if _, err := ForgetBeforeLastOffload(ctx, s, root, volumeID); err != nil {
		return err
	}
	return mark(root, &volmark.OffloadRun{Run: run.ID, StartedAtNs: run.StartedAtNs})
}

// ForgetBeforeLastOffload makes an index that doesn't know the last offload of the
// folder forget what it agreed on with every peer, and reports whether it did.
func ForgetBeforeLastOffload(ctx context.Context, s *store.Store, root string, volumeID int64) (bool, error) {
	knows, err := KnowsLastOffload(ctx, s, root)
	if err != nil || knows {
		return false, err
	}
	if err := s.ForgetSharedState(ctx, volumeID); err != nil {
		return false, err
	}
	return true, mark(root, nil)
}

func mark(root string, last *volmark.OffloadRun) error {
	marker, err := volmark.Read(root)
	if err != nil {
		return err
	}
	marker.LastOffload = last
	if err := volmark.Write(root, *marker); err != nil {
		return fmt.Errorf("name the last offload in the folder's marker: %w", err)
	}
	return nil
}
