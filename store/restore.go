package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// NewHere reports whether this index records neither a successful push of the
// volume to anything nor an offloaded file in it: a folder this index has yet to
// learn about, as on a rebuilt machine.
func (s *Store) NewHere(ctx context.Context, volumeID int64) (bool, error) {
	var newHere bool
	err := s.db.QueryRowContext(ctx, `
		SELECT NOT EXISTS (SELECT 1 FROM runs
		                   WHERE kind = 'sync' AND status = 'success' AND volume_id = ?1 AND `+ownPushFilter+`)
		   AND NOT EXISTS (SELECT 1 FROM files f JOIN folders fo ON fo.id = f.folder_id
		                   WHERE fo.volume_id = ?1 AND f.status = 'offloaded')
	`, volumeID).Scan(&newHere)
	if err != nil {
		return false, fmt.Errorf("look up what the index records of volume %d: %w", volumeID, err)
	}
	return newHere, nil
}

// runIDAtLeast is the id of a new run: one above the highest, or the parameter
// when that is higher.
const runIDAtLeast = `MAX((SELECT COALESCE(MAX(id), 0) + 1 FROM runs), ?)`

// clockRunIDFloor is the id a run gets at least where the index may have lost
// runs: the current time in seconds, above every number a machine with less than
// one run per second has given out before.
func clockRunIDFloor() int64 { return time.Now().Unix() }

// BeginRestoreRun is BeginRun for a restore. For a folder that is new here (see
// NewHere) the id is at least the current time in seconds, so that the machine's
// next syncs count above the runs it has lost.
func (s *Store) BeginRestoreRun(ctx context.Context, volumeID int64, source string, newHere bool) (int64, error) {
	floor := int64(0)
	if newHere {
		floor = clockRunIDFloor()
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO runs (id, kind, volume_id, destination, started_at_ns, status, file_count, shallow)
		VALUES (`+runIDAtLeast+`, 'restore', ?, ?, ?, 'running', 0, 0)
	`, floor, volumeID, sql.NullString{String: source, Valid: source != ""}, NowNs())
	if err != nil {
		return 0, fmt.Errorf("insert restore run: %w", err)
	}
	return res.LastInsertId()
}

// RestorableFile is one row of ListRestorableContent, and which run of a given
// peer brought it.
type RestorableFile struct {
	PathDelta
	// PeerRunID is the peer's own number of the later of its syncs which first
	// recorded this version at the path and last changed its status, and zero
	// where neither was a sync of the peer. The first is the earliest run that
	// can have brought the version, whatever set the status since.
	PeerRunID int64
}

// ListRestorableFrom is ListRestorableContent with each row's PeerRunID for
// peerNodeID.
func (s *Store) ListRestorableFrom(ctx context.Context, volumeID, peerNodeID int64) ([]RestorableFile, error) {
	return queryRows(ctx, s.db, `
		SELECT `+pathFromFolderAndName+`, f.folder_id, f.content_id, c.blake3, c.size_bytes, f.mtime_ns, f.status,
		       COALESCE((SELECT MAX(r.correlated_run_id) FROM runs r WHERE r.peer_node_id = ?
		                 AND r.id IN (f.status_changed_run_id, f.first_seen_run_id)), 0)
		`+restorableRows, func(row rowScanner) (RestorableFile, error) {
		var f RestorableFile
		err := row.Scan(&f.Path, &f.FolderID, &f.ContentID, &f.Blake3, &f.SizeBytes, &f.MtimeNs, &f.Status, &f.PeerRunID)
		return f, err
	}, peerNodeID, volumeID)
}

// HasPresentContent reports whether a present file of the volume outside
// Squirrel's own folders has the content.
func (s *Store) HasPresentContent(ctx context.Context, volumeID int64, digest []byte) (bool, error) {
	var has bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM `+fileFromJoin+`
			WHERE c.blake3 = ? AND fo.volume_id = ? AND f.status = 'present' AND `+reservedSubtreeFilter+` AND `+outsideInnerHistory+`)`,
		digest, volumeID).Scan(&has)
	if err != nil {
		return false, fmt.Errorf("look for the content in the volume: %w", err)
	}
	return has, nil
}

// ListPresentByContent returns the volume's present rows whose content has the
// digest, by path, those under the reserved folders included.
func (s *Store) ListPresentByContent(ctx context.Context, volumeID int64, digest []byte) ([]FileRow, error) {
	return queryRows(ctx, s.db, presentByContent+` ORDER BY `+pathFromFolderAndName, scanFileRow, digest, volumeID)
}

// ListCopies is ListPresentByContent without the files in the history of a folder
// which lies inside the volume's.
func (s *Store) ListCopies(ctx context.Context, volumeID int64, digest []byte) ([]FileRow, error) {
	return queryRows(ctx, s.db, presentByContent+` AND `+outsideInnerHistory+` ORDER BY `+pathFromFolderAndName,
		scanFileRow, digest, volumeID)
}

// HadInHistory reports whether the volume's history has had a file with the
// digest, one which is gone by now included.
func (s *Store) HadInHistory(ctx context.Context, volumeID int64, digest []byte) (bool, error) {
	var had bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM `+fileFromJoin+`
			WHERE c.blake3 = ? AND fo.volume_id = ? AND (fo.path = '.squirrel-history' OR fo.path LIKE '.squirrel-history/%'))`,
		digest, volumeID).Scan(&had)
	if err != nil {
		return false, fmt.Errorf("look for the content in the history: %w", err)
	}
	return had, nil
}

const presentByContent = `SELECT ` + fileSelectColumns + ` FROM ` + fileFromJoin + `
	WHERE c.blake3 = ? AND fo.volume_id = ? AND f.status = 'present'`
