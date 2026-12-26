package store

import (
	"context"
	"fmt"
)

// SupersedeLivePath takes the live row at relPath out of the volume's live set
// and keeps it as history. The digests which counted the row stay unknown until
// FillUnknownFolderHashes. It refuses a run that has ended with
// ErrAlreadyFinished.
func (s *Store) SupersedeLivePath(ctx context.Context, volumeID, runID int64, relPath string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin supersede of %q: %w", relPath, err)
	}
	defer tx.Rollback()

	if err := requireRunNotEndedTx(ctx, tx, runID); err != nil {
		return err
	}
	folderPath, name := splitFilePath(relPath)
	folderID, err := getOrCreateFolderTx(ctx, tx, volumeID, folderPath)
	if err != nil {
		return err
	}
	if err := supersedeLiveRow(ctx, tx, folderID, name, runID); err != nil {
		return err
	}
	if err := forgetFolderHashesTx(ctx, tx, folderID); err != nil {
		return err
	}
	return tx.Commit()
}
