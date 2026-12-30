package store

import (
	"context"
	"database/sql"
	"fmt"
)

// RetireNames takes the files with one of the names out of the index of the
// volume, for run runID: their present and missing rows become history, and
// what was agreed about them with any peer is forgotten, so that none of them
// counts as lost or deleted. Offloaded rows and what Squirrel's own folders list
// stay. It returns how many rows left, and refuses a run that has ended with
// ErrAlreadyFinished.
func (s *Store) RetireNames(ctx context.Context, volumeID, runID int64, names []string) (int64, error) {
	if len(names) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin retiring ignored names: %w", err)
	}
	defer tx.Rollback()
	if err := requireRunNotEndedTx(ctx, tx, runID); err != nil {
		return 0, err
	}
	var retired int64
	for _, name := range names {
		n, err := retireNameTx(ctx, tx, volumeID, runID, name)
		if err != nil {
			return 0, fmt.Errorf("retire the files named %q: %w", name, err)
		}
		retired += n
	}
	return retired, tx.Commit()
}

const retirable = `f.name = ?2 AND f.status IN ('present', 'missing') AND fo.volume_id = ?1 AND ` + reservedSubtreeFilter

func retireNameTx(ctx context.Context, tx *sql.Tx, volumeID, runID int64, name string) (int64, error) {
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM agreed_files WHERE volume_id = ?1
		AND (path = ?2 OR substr(path, -length(?2) - 1) = '/' || ?2)`, volumeID, name); err != nil {
		return 0, err
	}
	folders, err := queryRows(ctx, tx,
		`SELECT f.folder_id FROM files f JOIN folders fo ON fo.id = f.folder_id WHERE `+retirable,
		scanID, volumeID, name)
	if err != nil || len(folders) == 0 {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE files SET status = 'superseded', status_changed_run_id = ?3
		WHERE (folder_id, name, content_id) IN (
			SELECT f.folder_id, f.name, f.content_id FROM files f JOIN folders fo ON fo.id = f.folder_id
			WHERE `+retirable+`)`, volumeID, name, runID)
	if err != nil {
		return 0, err
	}
	for _, id := range folders {
		if err := recomputeFolderAndAncestors(ctx, tx, id, runID); err != nil {
			return 0, err
		}
	}
	return res.RowsAffected()
}
