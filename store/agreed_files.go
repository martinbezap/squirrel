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

// Agreement is what this machine and a peer last had in common at one path. Blake3
// is nil where they had nothing.
type Agreement struct {
	Blake3 []byte
	// Deleted is set once this machine has told the peer that the file is deleted,
	// or has heard it from there.
	Deleted bool
}

// GetAgreed returns what is agreed with the peer about path.
func (s *Store) GetAgreed(ctx context.Context, peer Peer, path string) (Agreement, error) {
	var a Agreement
	err := s.db.QueryRowContext(ctx,
		`SELECT blake3, deleted FROM agreed_files WHERE peer_node_id = ? AND volume_id = ? AND path = ?`,
		peer.NodeID, peer.VolumeID, path).Scan(&a.Blake3, &a.Deleted)
	if err != nil && !IsNotFound(err) {
		return Agreement{}, fmt.Errorf("agreed version of %q: %w", path, err)
	}
	return a, nil
}

// ListAgreedOnOffloaded returns, by path, what is agreed with each peer about the
// offloaded files of the volume.
func (s *Store) ListAgreedOnOffloaded(ctx context.Context, volumeID int64) (map[string][]Agreement, error) {
	type agreedAt struct {
		path string
		Agreement
	}
	rows, err := queryRows(ctx, s.db, `
		SELECT a.path, a.blake3, a.deleted FROM `+fileFromJoin+`
		JOIN agreed_files a ON a.volume_id = fo.volume_id AND a.path = `+pathFromFolderAndName+`
		WHERE fo.volume_id = ? AND f.status = 'offloaded'`,
		func(row rowScanner) (agreedAt, error) {
			var a agreedAt
			return a, row.Scan(&a.path, &a.Blake3, &a.Deleted)
		}, volumeID)
	if err != nil {
		return nil, fmt.Errorf("list what is agreed on the offloaded files: %w", err)
	}
	agreed := map[string][]Agreement{}
	for _, a := range rows {
		agreed[a.path] = append(agreed[a.path], a.Agreement)
	}
	return agreed, nil
}

// ListAgreedDeleted returns the paths of the volume which are agreed as deleted with
// the peer.
func (s *Store) ListAgreedDeleted(ctx context.Context, peer Peer) (map[string]bool, error) {
	paths, err := queryRows(ctx, s.db,
		`SELECT path FROM agreed_files WHERE peer_node_id = ? AND volume_id = ? AND deleted = 1`,
		func(row rowScanner) (string, error) {
			var path string
			return path, row.Scan(&path)
		}, peer.NodeID, peer.VolumeID)
	if err != nil {
		return nil, fmt.Errorf("list what is agreed as deleted: %w", err)
	}
	deleted := make(map[string]bool, len(paths))
	for _, path := range paths {
		deleted[path] = true
	}
	return deleted, nil
}

// Agree records the files as agreed with the peer.
func (s *Store) Agree(ctx context.Context, peer Peer, files []AgreedFile) error {
	return s.agree(ctx, peer, files, false)
}

// AgreeDeleted records the paths as deleted with the peer's knowledge, or about to
// be, each with the content it had.
func (s *Store) AgreeDeleted(ctx context.Context, peer Peer, files []AgreedFile) error {
	return s.agree(ctx, peer, files, true)
}

func (s *Store) agree(ctx context.Context, peer Peer, files []AgreedFile, deleted bool) error {
	if len(files) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin agreement: %w", err)
	}
	defer tx.Rollback()
	for _, f := range files {
		if err := agreeTx(ctx, tx, peer, f, deleted); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func agreeTx(ctx context.Context, tx *sql.Tx, peer Peer, f AgreedFile, deleted bool) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO agreed_files (peer_node_id, volume_id, path, blake3, deleted) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (peer_node_id, volume_id, path) DO UPDATE SET blake3 = excluded.blake3, deleted = excluded.deleted
		WHERE blake3 != excluded.blake3 OR deleted != excluded.deleted`,
		peer.NodeID, peer.VolumeID, f.Path, f.Blake3, deleted)
	if err != nil {
		return fmt.Errorf("agree on %q: %w", f.Path, err)
	}
	return nil
}

// ListUnagreedBelow lists the present files in the folder and below it which aren't
// agreed with the peer, whose folder has the deep digest. It lists none where this
// machine's folder has another one by now.
func (s *Store) ListUnagreedBelow(ctx context.Context, peer Peer, folder string, deep []byte) ([]AgreedFile, error) {
	files, err := queryRows(ctx, s.db, `
		SELECT `+pathFromFolderAndName+`, c.blake3 FROM `+fileFromJoin+`
		WHERE f.status = 'present' AND fo.volume_id = ?2
		  AND (fo.path = ?3 OR (fo.path > ?3 || '/' AND fo.path < ?3 || '0'))
		  AND EXISTS (SELECT 1 FROM folders d WHERE d.volume_id = ?2 AND d.path = ?3 AND d.deep_blake3 = ?4)
		  AND NOT EXISTS (SELECT 1 FROM agreed_files a WHERE a.peer_node_id = ?1 AND a.volume_id = ?2
		                  AND a.path = `+pathFromFolderAndName+` AND a.blake3 = c.blake3 AND a.deleted = 0)`,
		scanAgreedFile, peer.NodeID, peer.VolumeID, folder, deep)
	if err != nil {
		return nil, fmt.Errorf("list what is not agreed in the folder %q: %w", folder, err)
	}
	return files, nil
}

// ChangedFile is a file which a peer agreed on and which is missing here now, or
// has other content. RenamedTo is, for a missing one, the present path which has
// the agreed content: the last listed of several, and the first by name of those.
type ChangedFile struct {
	Path, Peer, RenamedTo string
	Missing               bool
}

// ListChangedSinceAgreed lists those files once for each peer which agreed on
// them, by path.
func (s *Store) ListChangedSinceAgreed(ctx context.Context, volumeID int64) ([]ChangedFile, error) {
	files, err := queryRows(ctx, s.db, `
		WITH peers AS MATERIALIZED (
			SELECT id, name FROM nodes p
			WHERE EXISTS (SELECT 1 FROM agreed_files WHERE peer_node_id = p.id AND volume_id = ?1))
		SELECT a.path, n.name, f.status = 'missing', CASE f.status WHEN 'missing' THEN IFNULL((
			SELECT `+pathFromFolderAndName+` FROM `+fileFromJoin+`
			WHERE c.blake3 = a.blake3 AND fo.volume_id = ?1 AND f.status = 'present' AND `+reservedSubtreeFilter+` AND `+outsideInnerHistory+`
			ORDER BY f.status_changed_run_id DESC, 1 LIMIT 1), '') ELSE '' END
		FROM peers n CROSS JOIN `+fileFromJoin+`
		JOIN agreed_files a ON a.peer_node_id = n.id AND a.volume_id = fo.volume_id AND a.path = `+pathFromFolderAndName+`
		WHERE fo.volume_id = ?1 AND a.deleted = 0
		  AND (f.status = 'present' AND c.blake3 != a.blake3 OR f.status = 'missing')
		ORDER BY a.path`,
		func(row rowScanner) (ChangedFile, error) {
			var f ChangedFile
			return f, row.Scan(&f.Path, &f.Peer, &f.Missing, &f.RenamedTo)
		}, volumeID)
	if err != nil {
		return nil, fmt.Errorf("list the files changed since they were agreed: %w", err)
	}
	return files, nil
}

func scanAgreedFile(row rowScanner) (AgreedFile, error) {
	var f AgreedFile
	return f, row.Scan(&f.Path, &f.Blake3)
}

// ForgetAgreed drops every agreement with the peer.
func (s *Store) ForgetAgreed(ctx context.Context, peer Peer) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM agreed_files WHERE peer_node_id = ? AND volume_id = ?`, peer.NodeID, peer.VolumeID)
	if err != nil {
		return fmt.Errorf("forget the agreed versions: %w", err)
	}
	return nil
}

// ForgetAgreedOnMissing drops what is agreed with every peer about the files which
// the index records as missing, so that none of them travels as a deletion.
func (s *Store) ForgetAgreedOnMissing(ctx context.Context, volumeID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM agreed_files WHERE volume_id = ?1 AND path IN (
		SELECT `+pathFromFolderAndName+` FROM `+fileFromJoin+`
		WHERE fo.volume_id = ?1 AND f.status = 'missing')`, volumeID)
	if err != nil {
		return fmt.Errorf("forget what was agreed on the missing files: %w", err)
	}
	return nil
}

// ForgetSharedState drops what this machine agreed on with every peer about the
// volume, and which of its paths were deleted.
func (s *Store) ForgetSharedState(ctx context.Context, volumeID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin forgetting: %w", err)
	}
	defer tx.Rollback()
	for _, statement := range forgetAgreements {
		if _, err := tx.ExecContext(ctx, statement+` WHERE volume_id = ?`, volumeID); err != nil {
			return fmt.Errorf("forget what was agreed: %w", err)
		}
	}
	return tx.Commit()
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
	if err := putBackTx(ctx, tx, peer.VolumeID, agreed.Path); err != nil {
		return err
	}
	if err := agreeTx(ctx, tx, peer, agreed, false); err != nil {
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
