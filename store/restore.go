package store

import (
	"context"
	"database/sql"
	"fmt"
	"path"
	"slices"
	"time"

	"github.com/mbertschler/squirrel/syncproto"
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
	return s.beginRunning(ctx, "restore run", `
		INSERT INTO runs (id, kind, volume_id, destination, started_at_ns, status, file_count, shallow)
		VALUES (`+runIDAtLeast+`, 'restore', ?, ?, ?, 'running', 0, 0)
	`, floor, volumeID, sql.NullString{String: source, Valid: source != ""}, NowNs())
}

// RestorableFile is one present or offloaded file of a volume, and which run of
// a given peer brought it.
type RestorableFile struct {
	PathDelta
	// PeerRunID is the peer's own number of the later of its syncs which first
	// recorded this version at the path and last changed its status, and zero
	// where neither was a sync of the peer. The first is the earliest run that
	// can have brought the version, whatever set the status since.
	PeerRunID int64
}

// ListRestorableFrom returns the volume's live 'present' and 'offloaded' rows
// with each one's PeerRunID for peerNodeID, what a machine which restores from
// this one is told that it holds: the offloaded ones first, then the others, each
// by path. The reserved sync subtrees are excluded.
func (s *Store) ListRestorableFrom(ctx context.Context, volumeID, peerNodeID int64) ([]RestorableFile, error) {
	return queryRows(ctx, s.db, `
		SELECT `+pathFromFolderAndName+`, f.folder_id, f.content_id, c.blake3, c.size_bytes, f.mtime_ns, f.status,
		       COALESCE((SELECT MAX(r.correlated_run_id) FROM runs r WHERE r.peer_node_id = ?
		                 AND r.id IN (f.status_changed_run_id, f.first_seen_run_id)), 0)
		`+restorableRows(restorableStatusFilter), func(row rowScanner) (RestorableFile, error) {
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

// WrittenOver reports whether the version of rel with the digest left that path
// because other content was written there. A version moved instead where the run
// which took it out listed it at another name or set it aside in its history, or
// where it is kept beside rel under a conflict name of this node.
func (s *Store) WrittenOver(ctx context.Context, volumeID int64, rel string, digest []byte) (bool, error) {
	rows, err := queryRows(ctx, s.db, `SELECT `+fileSelectColumns+` FROM `+fileFromJoin+`
		WHERE c.blake3 = ? AND fo.volume_id = ?`, scanFileRow, digest, volumeID)
	if err != nil {
		return false, fmt.Errorf("look up where the content of %s went: %w", rel, err)
	}
	at := slices.IndexFunc(rows, func(r FileRow) bool { return r.Path == rel && r.Status == StatusSuperseded })
	if at < 0 {
		return false, nil
	}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		return false, fmt.Errorf("look up self node: %w", err)
	}
	run := rows[at].StatusChangedRunID.Int64
	return !slices.ContainsFunc(rows, func(r FileRow) bool { return r.Path != rel && movedTo(r, rel, self.Name, run) }), nil
}

// movedTo reports whether r is where the content of rel went, which run took out
// of that path. self is the name of this node.
func movedTo(r FileRow, rel, self string, run int64) bool {
	if setAsideBy, _, ok := SplitHistoryPath(r.Path); ok && setAsideBy == run {
		return true
	}
	present := r.Status == StatusPresent
	beside := present && path.Dir(r.Path) == path.Dir(rel) &&
		syncproto.ConflictNameNode(path.Base(r.Path), syncproto.Unlabelled(path.Base(rel))) == self
	return beside || r.FirstSeenRunID == run || present && r.StatusChangedRunID.Int64 == run
}

const presentByContent = `SELECT ` + fileSelectColumns + ` FROM ` + fileFromJoin + `
	WHERE c.blake3 = ? AND fo.volume_id = ? AND f.status = 'present'`

// givenUpByRestore restricts a read of files f to the rows which a restore gave
// up, see GiveUpRestore.
const givenUpByRestore = `f.status = 'missing' AND EXISTS (
	SELECT 1 FROM runs r WHERE r.id = f.status_changed_run_id AND r.kind = 'restore')`

// GivenUpByRestore reports whether row is of a file which a restore gave up.
func (s *Store) GivenUpByRestore(ctx context.Context, row FileRow) (bool, error) {
	if row.Status != StatusMissing || !row.StatusChangedRunID.Valid {
		return false, nil
	}
	run, err := s.GetRun(ctx, row.StatusChangedRunID.Int64)
	if err != nil {
		return false, fmt.Errorf("look up the run which recorded %q as missing: %w", row.Path, err)
	}
	return run.Kind == RunKindRestore, nil
}

// GiveUpRestore records that restore run runID couldn't bring back the files at
// paths, where nothing is on the disk. The present row of each becomes missing,
// and what every peer agreed on about it is dropped, so that it never travels as
// a deletion. A later restore still takes such a row, and a sync brings the file
// back. In a folder which other machines sync to, the files count as lost, as by
// MarkLost. An offloaded row stays as it is.
func (s *Store) GiveUpRestore(ctx context.Context, volumeID, runID int64, paths []string) error {
	receives, err := s.ReceivesSyncs(ctx, volumeID)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin giving up: %w", err)
	}
	defer tx.Rollback()
	if err := requireRunNotEndedTx(ctx, tx, runID); err != nil {
		return err
	}
	for _, path := range paths {
		if err := giveUpTx(ctx, tx, volumeID, runID, path); err != nil {
			return fmt.Errorf("give up %q: %w", path, err)
		}
	}
	if receives {
		if _, err := alarmLostTx(ctx, tx, volumeID, runID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func giveUpTx(ctx context.Context, tx *sql.Tx, volumeID, runID int64, path string) error {
	folderPath, name := splitFilePath(path)
	var folderID int64
	var status string
	err := tx.QueryRowContext(ctx, `
		SELECT f.folder_id, f.status FROM files f JOIN folders fo ON fo.id = f.folder_id
		WHERE fo.volume_id = ? AND fo.path = ? AND f.name = ? AND f.status != 'superseded'`,
		volumeID, folderPath, name).Scan(&folderID, &status)
	if err != nil && !IsNotFound(err) {
		return err
	}
	if status == StatusOffloaded {
		return nil
	}
	if status == StatusPresent {
		if _, err := tx.ExecContext(ctx, `
			UPDATE files SET status = 'missing', last_seen_run_id = ?1, status_changed_run_id = ?1
			WHERE folder_id = ?2 AND name = ?3 AND status = 'present'`, runID, folderID, name); err != nil {
			return err
		}
		if err := forgetFolderHashesTx(ctx, tx, folderID); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM agreed_files WHERE volume_id = ? AND path = ?`, volumeID, path)
	return err
}
