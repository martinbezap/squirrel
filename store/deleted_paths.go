package store

import (
	"context"
	"database/sql"
	"fmt"
)

// GetDeleted returns the content which the deleted file at path had on this
// machine, nil where no file was deleted there on purpose.
func (s *Store) GetDeleted(ctx context.Context, volumeID int64, path string) ([]byte, error) {
	var blake3 []byte
	err := s.db.QueryRowContext(ctx, `SELECT blake3 FROM deleted_paths WHERE volume_id = ? AND path = ?`,
		volumeID, path).Scan(&blake3)
	if err != nil && !IsNotFound(err) {
		return nil, fmt.Errorf("look up the deletion of %q: %w", path, err)
	}
	return blake3, nil
}

// keptDeletion restricts a read of deleted_paths d to the files whose content the
// volume still has somewhere, as in its history. The others count as never known.
const keptDeletion = `EXISTS (
	SELECT 1 FROM ` + fileFromJoin + `
	WHERE c.blake3 = d.blake3 AND fo.volume_id = d.volume_id AND f.status = 'present' AND ` + outsideInnerHistory + `)`

// KeepsDeleted reports whether the file at path was deleted on purpose and the
// volume still has its content.
func (s *Store) KeepsDeleted(ctx context.Context, volumeID int64, path string) (bool, error) {
	var kept bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM deleted_paths d WHERE d.volume_id = ? AND d.path = ? AND `+keptDeletion+`)`,
		volumeID, path).Scan(&kept)
	if err != nil {
		return false, fmt.Errorf("look up the deletion of %q: %w", path, err)
	}
	return kept, nil
}

// ListDeletedInFolder lists the deleted files directly in the folder whose content
// the volume still has.
func (s *Store) ListDeletedInFolder(ctx context.Context, volumeID int64, folder string) ([]AgreedFile, error) {
	inside, args := `instr(d.path, '/') = 0`, []any{volumeID}
	if folder != "" {
		inside = `d.path > ?2 || '/' AND d.path < ?2 || '0' AND instr(substr(d.path, length(?2) + 2), '/') = 0`
		args = append(args, folder)
	}
	files, err := queryRows(ctx, s.db, `
		SELECT d.path, d.blake3 FROM deleted_paths d
		WHERE d.volume_id = ?1 AND `+inside+` AND `+keptDeletion+` ORDER BY d.path`, scanAgreedFile, args...)
	if err != nil {
		return nil, fmt.Errorf("list the files deleted from folder %q: %w", folder, err)
	}
	return files, nil
}

// ListDeletedInVolume lists every file of the volume which was deleted on purpose,
// each as the row it had, also one whose content the volume has lost since.
func (s *Store) ListDeletedInVolume(ctx context.Context, volumeID int64) ([]FileRow, error) {
	files, err := queryRows(ctx, s.db, `
		SELECT `+fileSelectColumns+` FROM `+fileFromJoin+`
		JOIN deleted_paths d ON d.volume_id = fo.volume_id AND d.path = `+pathFromFolderAndName+` AND d.blake3 = c.blake3
		WHERE fo.volume_id = ? ORDER BY d.path`, scanFileRow, volumeID)
	if err != nil {
		return nil, fmt.Errorf("list the deleted files: %w", err)
	}
	return files, nil
}

// MarkDeleted records that the file at path, which run runID has taken out of the
// live set, was deleted on purpose.
func (s *Store) MarkDeleted(ctx context.Context, volumeID, runID int64, file AgreedFile) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin the deletion of %q: %w", file.Path, err)
	}
	defer tx.Rollback()
	if err := requireRunNotEndedTx(ctx, tx, runID); err != nil {
		return err
	}
	if err := markDeletedTx(ctx, tx, volumeID, file); err != nil {
		return err
	}
	return tx.Commit()
}

func markDeletedTx(ctx context.Context, tx *sql.Tx, volumeID int64, file AgreedFile) error {
	_, err := tx.ExecContext(ctx,
		`INSERT OR REPLACE INTO deleted_paths (volume_id, path, blake3) VALUES (?, ?, ?)`, volumeID, file.Path, file.Blake3)
	if err != nil {
		return fmt.Errorf("mark %q as deleted: %w", file.Path, err)
	}
	return nil
}

// RecordDeletion records that the file at path is deleted here and on the peer: its
// live row, if there is one, becomes history. file has the content this machine had.
func (s *Store) RecordDeletion(ctx context.Context, runID int64, peer Peer, file AgreedFile) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin the deletion of %q: %w", file.Path, err)
	}
	defer tx.Rollback()
	if err := requireRunNotEndedTx(ctx, tx, runID); err != nil {
		return err
	}
	if err := supersedePathTx(ctx, tx, peer.VolumeID, runID, file.Path); err != nil {
		return err
	}
	if err := markDeletedTx(ctx, tx, peer.VolumeID, file); err != nil {
		return err
	}
	if err := agreeTx(ctx, tx, peer, file, true); err != nil {
		return err
	}
	return tx.Commit()
}

// putBackTx ends the deletion of path, if it was deleted, as a file has the path
// again. Every peer then has to hear that the file was put back on purpose.
func putBackTx(ctx context.Context, tx *sql.Tx, volumeID int64, path string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM deleted_paths WHERE volume_id = ? AND path = ?`, volumeID, path)
	if err != nil {
		return fmt.Errorf("end the deletion of %q: %w", path, err)
	}
	if ended, err := res.RowsAffected(); err != nil || ended == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE agreed_files SET deleted = 1 WHERE volume_id = ? AND path = ?`, volumeID, path); err != nil {
		return fmt.Errorf("end the agreements about %q: %w", path, err)
	}
	return nil
}

// GoneFile is a file which this machine and a peer both had, and which is gone from
// this machine.
type GoneFile struct {
	Path string
	// Blake3 is the content the two agreed on, and Had the last one listed here.
	Blake3 []byte
	Had    []byte
	// Moved is set where another present path of the volume has the agreed content.
	Moved bool
	// Sent is set where the peer was told of the deletion before.
	Sent bool
}

// ListGone lists the files of the volume which are agreed with the peer and missing
// here.
func (s *Store) ListGone(ctx context.Context, peer Peer) ([]GoneFile, error) {
	gone, err := queryRows(ctx, s.db, `
		SELECT a.path, a.blake3, c.blake3, EXISTS (
			SELECT 1 FROM `+fileFromJoin+`
			WHERE c.blake3 = a.blake3 AND fo.volume_id = a.volume_id AND f.status = 'present' AND `+reservedSubtreeFilter+` AND `+outsideInnerHistory+`), a.deleted
		FROM `+fileFromJoin+`
		JOIN agreed_files a ON a.peer_node_id = ? AND a.volume_id = fo.volume_id AND a.path = `+pathFromFolderAndName+`
		WHERE f.status = 'missing' AND fo.volume_id = ? ORDER BY a.path`,
		func(row rowScanner) (GoneFile, error) {
			var g GoneFile
			return g, row.Scan(&g.Path, &g.Blake3, &g.Had, &g.Moved, &g.Sent)
		}, peer.NodeID, peer.VolumeID)
	if err != nil {
		return nil, fmt.Errorf("list the files gone from here: %w", err)
	}
	return gone, nil
}

// FreedAndNotDeleted reports whether the folder or one below it has an offloaded
// file which isn't agreed as deleted with the peer, also one about which nothing is
// agreed.
func (s *Store) FreedAndNotDeleted(ctx context.Context, peer Peer, folder string) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM `+fileFromJoin+`
			LEFT JOIN agreed_files a ON a.peer_node_id = ?1 AND a.volume_id = fo.volume_id AND a.path = `+pathFromFolderAndName+`
			WHERE f.status = 'offloaded' AND IFNULL(a.deleted, 0) = 0 AND fo.volume_id = ?2
			  AND (fo.path = ?3 OR (fo.path > ?3 || '/' AND fo.path < ?3 || '0')))`,
		peer.NodeID, peer.VolumeID, folder).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("look for offloaded files in %q: %w", folder, err)
	}
	return found, nil
}

// ListUntold lists the files deleted here of which the peer still counts as having
// one, each with the content agreed with the peer.
func (s *Store) ListUntold(ctx context.Context, peer Peer) ([]AgreedFile, error) {
	files, err := queryRows(ctx, s.db, `
		SELECT a.path, a.blake3 FROM deleted_paths d
		JOIN agreed_files a ON a.peer_node_id = ? AND a.volume_id = d.volume_id AND a.path = d.path
		WHERE d.volume_id = ? AND a.deleted = 0 ORDER BY a.path`, scanAgreedFile, peer.NodeID, peer.VolumeID)
	if err != nil {
		return nil, fmt.Errorf("list the deletions to pass on: %w", err)
	}
	return files, nil
}

// CountAgreed returns how many files of the volume this machine and the peer both
// have, those which are missing here included.
func (s *Store) CountAgreed(ctx context.Context, peer Peer) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM agreed_files a
		WHERE a.peer_node_id = ? AND a.volume_id = ? AND a.deleted = 0`, peer.NodeID, peer.VolumeID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count the agreed files: %w", err)
	}
	return n, nil
}
