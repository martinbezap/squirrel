package store

import (
	"context"
	"database/sql"
	"fmt"
)

// Peer names one volume as synced with one peer.
type Peer struct {
	NodeID   int64
	VolumeID int64
}

// AgreedFile is the version of a path which this machine and a peer last both
// had.
type AgreedFile struct {
	Path   string
	Blake3 []byte
}

// GetAgreed returns the version of path agreed with the peer, nil where none is.
func (s *Store) GetAgreed(ctx context.Context, peer Peer, path string) ([]byte, error) {
	var blake3 []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT blake3 FROM agreed_files WHERE peer_node_id = ? AND volume_id = ? AND path = ? AND deleted = 0`,
		peer.NodeID, peer.VolumeID, path).Scan(&blake3)
	if err != nil && !IsNotFound(err) {
		return nil, fmt.Errorf("agreed version of %q: %w", path, err)
	}
	return blake3, nil
}

// Agree records the files as agreed with the peer.
func (s *Store) Agree(ctx context.Context, peer Peer, files []AgreedFile) error {
	if len(files) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin agreement: %w", err)
	}
	defer tx.Rollback()
	for _, f := range files {
		if err := agreeTx(ctx, tx, peer, f); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const replaceOtherAgreement = `
	ON CONFLICT (peer_node_id, volume_id, path) DO UPDATE SET blake3 = excluded.blake3, deleted = 0
	WHERE blake3 != excluded.blake3 OR deleted != 0`

func agreeTx(ctx context.Context, tx *sql.Tx, peer Peer, f AgreedFile) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO agreed_files (peer_node_id, volume_id, path, blake3, deleted) VALUES (?, ?, ?, ?, 0)`+replaceOtherAgreement,
		peer.NodeID, peer.VolumeID, f.Path, f.Blake3)
	if err != nil {
		return fmt.Errorf("agree on %q: %w", f.Path, err)
	}
	return nil
}

// AgreeBelow records every present file in the folder and below it as agreed with
// the peer, whose folder has the deep digest. It records nothing where this
// machine's folder has another one by now.
func (s *Store) AgreeBelow(ctx context.Context, peer Peer, folder string, deep []byte) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agreed_files (peer_node_id, volume_id, path, blake3, deleted)
		SELECT ?1, fo.volume_id, `+pathFromFolderAndName+`, c.blake3, 0
		FROM `+fileFromJoin+`
		WHERE f.status = 'present' AND fo.volume_id = ?2
		  AND (fo.path = ?3 OR (fo.path > ?3 || '/' AND fo.path < ?3 || '0'))
		  AND EXISTS (SELECT 1 FROM folders d WHERE d.volume_id = ?2 AND d.path = ?3 AND d.deep_blake3 = ?4)
		  AND NOT EXISTS (SELECT 1 FROM agreed_files a WHERE a.peer_node_id = ?1 AND a.volume_id = ?2
		                  AND a.path = `+pathFromFolderAndName+` AND a.blake3 = c.blake3 AND a.deleted = 0)`+replaceOtherAgreement,
		peer.NodeID, peer.VolumeID, folder, deep)
	if err != nil {
		return fmt.Errorf("agree on the folder %q: %w", folder, err)
	}
	return nil
}

// ForgetAgreed drops every agreement with the peer.
func (s *Store) ForgetAgreed(ctx context.Context, peer Peer) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM agreed_files WHERE peer_node_id = ? AND volume_id = ?`, peer.NodeID, peer.VolumeID)
	if err != nil {
		return fmt.Errorf("forget the agreed versions: %w", err)
	}
	return nil
}

// RecordFetched records that run runID put the peer's version of a path into its
// place: the version this machine had there is superseded, and the new one is
// agreed. An index run lists it.
func (s *Store) RecordFetched(ctx context.Context, runID int64, peer Peer, f AgreedFile) error {
	return s.supersedeAndAgree(ctx, runID, peer, f.Path, f)
}

// RecordRenamed records that run runID gives this machine's version of path the
// name of the peer's copy of it, kept.
func (s *Store) RecordRenamed(ctx context.Context, runID int64, peer Peer, path string, kept AgreedFile) error {
	return s.supersedeAndAgree(ctx, runID, peer, path, kept)
}

func (s *Store) supersedeAndAgree(ctx context.Context, runID int64, peer Peer, path string, agreed AgreedFile) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin the change of %q: %w", path, err)
	}
	defer tx.Rollback()

	if err := requireRunNotEndedTx(ctx, tx, runID); err != nil {
		return err
	}
	if err := supersedePathTx(ctx, tx, peer.VolumeID, runID, path); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM agreed_files WHERE peer_node_id = ? AND volume_id = ? AND path = ?`,
		peer.NodeID, peer.VolumeID, path); err != nil {
		return fmt.Errorf("drop the agreed version of %q: %w", path, err)
	}
	if err := agreeTx(ctx, tx, peer, agreed); err != nil {
		return err
	}
	return tx.Commit()
}

// ReceivesSyncs reports whether other machines sync the volume to this one.
func (s *Store) ReceivesSyncs(ctx context.Context, volumeID int64) (bool, error) {
	var receives bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM runs WHERE volume_id = ? AND kind = 'sync'
			AND peer_node_id IS NOT NULL AND shallow IS NULL)`, volumeID).Scan(&receives)
	if err != nil {
		return false, fmt.Errorf("look for syncs to this machine: %w", err)
	}
	return receives, nil
}

// LatestPeerRun returns the number the peer gave the last sync in which this
// machine pushed to it, zero before the first.
func (s *Store) LatestPeerRun(ctx context.Context, peer Peer) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `
		SELECT correlated_run_id FROM runs
		WHERE volume_id = ? AND peer_node_id = ? AND kind = 'sync' AND shallow IS NOT NULL AND correlated_run_id IS NOT NULL
		ORDER BY id DESC LIMIT 1`, peer.VolumeID, peer.NodeID).Scan(&id)
	if err != nil && !IsNotFound(err) {
		return 0, fmt.Errorf("last sync with the machine: %w", err)
	}
	return id, nil
}

// PushedAs reports whether this machine's run own pushed the volume to the peer,
// as the run which the peer counts as theirs. A run whose answer was lost has no
// number of the peer's.
func (s *Store) PushedAs(ctx context.Context, peer Peer, own, theirs int64) (bool, error) {
	var pushed bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM runs WHERE id = ? AND volume_id = ? AND peer_node_id = ?
			AND kind = 'sync' AND shallow IS NOT NULL AND COALESCE(correlated_run_id, ?4) = ?4)`,
		own, peer.VolumeID, peer.NodeID, theirs).Scan(&pushed)
	if err != nil {
		return false, fmt.Errorf("look up the sync run %d: %w", own, err)
	}
	return pushed, nil
}

// LatestReceivedRun returns the last run of this machine which received a sync of
// the volume from the peer, and the number the peer gave it. Both are zero where
// there is none.
func (s *Store) LatestReceivedRun(ctx context.Context, peer Peer) (own, theirs int64, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT id, COALESCE(correlated_run_id, 0) FROM runs
		WHERE volume_id = ? AND peer_node_id = ? AND kind = 'sync' AND shallow IS NULL
		ORDER BY id DESC LIMIT 1`, peer.VolumeID, peer.NodeID).Scan(&own, &theirs)
	if err != nil && !IsNotFound(err) {
		return 0, 0, fmt.Errorf("last sync from the machine: %w", err)
	}
	return own, theirs, nil
}
