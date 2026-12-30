package deletions

import (
	"context"
	"fmt"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// KnowsLastOffload reports whether the index has the last offload that the marker of
// the folder in root names, or forgot what it agreed on since. One that doesn't is a
// copy from before it, or belongs to another installation, and lists files which that
// offload removed.
func KnowsLastOffload(ctx context.Context, s *store.Store, root string) (bool, error) {
	marker, err := volmark.Read(root)
	if err != nil {
		return false, err
	}
	for _, known := range marker.LastOffload {
		run, err := s.GetRun(ctx, known.ID)
		if err != nil && !store.IsNotFound(err) {
			return false, err
		}
		if err == nil && run.StartedAtNs == known.StartedAtNs {
			return true, nil
		}
	}
	return len(marker.LastOffload) == 0, nil
}

// MarkOffload names the run in the marker of the volume's folder, before it removes a
// file there. An index that doesn't know the offload named so far forgets what it
// agreed on with every peer.
func MarkOffload(ctx context.Context, s *store.Store, root string, volumeID, runID int64) error {
	if _, err := ForgetBeforeLastOffload(ctx, s, root, volumeID, runID); err != nil {
		return err
	}
	marker, err := volmark.Read(root)
	if err != nil {
		return err
	}
	marker.LastOffload = nil
	return addRun(ctx, s, root, marker, runID)
}

// ForgetBeforeLastOffload makes an index that doesn't know the last offload of the
// folder forget what it agreed on with every peer, and reports whether it did. Its run
// joins the offload in the marker, so that an older copy of this index forgets too.
func ForgetBeforeLastOffload(ctx context.Context, s *store.Store, root string, volumeID, runID int64) (bool, error) {
	knows, err := KnowsLastOffload(ctx, s, root)
	if err != nil || knows {
		return false, err
	}
	if err := s.ForgetSharedState(ctx, volumeID); err != nil {
		return false, err
	}
	marker, err := volmark.Read(root)
	if err != nil {
		return false, err
	}
	return true, addRun(ctx, s, root, marker, runID)
}

func addRun(ctx context.Context, s *store.Store, root string, marker *volmark.Marker, runID int64) error {
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	marker.LastOffload = append(marker.LastOffload, volmark.Run{ID: run.ID, StartedAtNs: run.StartedAtNs})
	if err := volmark.Write(root, *marker); err != nil {
		return fmt.Errorf("name the last offload in the folder's marker: %w", err)
	}
	return nil
}
