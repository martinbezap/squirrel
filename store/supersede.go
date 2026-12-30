package store

import (
	"context"
	"database/sql"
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
	if err := supersedePathTx(ctx, tx, volumeID, runID, relPath); err != nil {
		return err
	}
	return tx.Commit()
}

func supersedePathTx(ctx context.Context, tx *sql.Tx, volumeID, runID int64, relPath string) error {
	folderPath, name := splitFilePath(relPath)
	var folderID int64
	err := tx.QueryRowContext(ctx, `
		SELECT fo.id FROM files f JOIN folders fo ON fo.id = f.folder_id
		WHERE fo.volume_id = ? AND fo.path = ? AND f.name = ? AND f.status != 'superseded'`,
		volumeID, folderPath, name).Scan(&folderID)
	if IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up the live row of %q: %w", relPath, err)
	}
	if err := supersedeLiveRow(ctx, tx, folderID, name, runID); err != nil {
		return err
	}
	return forgetFolderHashesTx(ctx, tx, folderID)
}
