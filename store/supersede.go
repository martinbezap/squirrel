package store

import (
	"context"
	"fmt"
)

// SupersedeLivePaths takes the live rows at relPaths out of the volume's live
// set and keeps them as history. A run records this before it moves those files
// away, so that the index lists none of them as live however the run ends. It
// refuses a run that has ended with ErrAlreadyFinished.
func (s *Store) SupersedeLivePaths(ctx context.Context, volumeID, runID int64, relPaths []string) error {
	if len(relPaths) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin supersede: %w", err)
	}
	defer tx.Rollback()

	if err := requireRunNotEndedTx(ctx, tx, runID); err != nil {
		return err
	}
	folders := make(map[int64]struct{})
	for _, relPath := range relPaths {
		folderPath, name := splitFilePath(relPath)
		folderID, err := getOrCreateFolderTx(ctx, tx, volumeID, folderPath)
		if err != nil {
			return err
		}
		if err := supersedeLiveRow(ctx, tx, folderID, name, runID); err != nil {
			return err
		}
		folders[folderID] = struct{}{}
	}
	if err := recomputeFoldersClosure(ctx, tx, folders, runID); err != nil {
		return err
	}
	return tx.Commit()
}
