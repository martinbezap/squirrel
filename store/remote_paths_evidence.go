package store

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
)

// StoredRemotePath is a live or displaced remote_paths row with the volume
// it belongs to: a version a mirror holds by squirrel's records, at
// <volume>/<path> or in that volume's history.
type StoredRemotePath struct {
	RemotePath
	VolumeID int64
	Volume   string
	// Verified is whether the row records a standing verification.
	Verified bool
	// Superseded is set on a lost row whose path a later row took with other
	// content.
	Superseded bool
}

// ListStoredRemotePaths returns every live and displaced row on the
// destination, in every volume: the copies a verify pass checks. They come
// least recently verified first, never-verified ones before all others, so a
// pass that re-reads only a slice of them rotates through the whole set.
func (s *Store) ListStoredRemotePaths(ctx context.Context, destination string) ([]StoredRemotePath, error) {
	return s.storedRemotePaths(ctx, "rp.destination = ? AND rp.state IN ('live', 'displaced')", destination)
}

// ListStoredContentCopies returns the destination's live and displaced rows
// holding the content, in any volume and at any path.
func (s *Store) ListStoredContentCopies(ctx context.Context, destination string, contentID int64) ([]StoredRemotePath, error) {
	return s.storedRemotePaths(ctx, "rp.destination = ? AND rp.content_id = ? AND rp.state IN ('live', 'displaced')", destination, contentID)
}

func (s *Store) storedRemotePaths(ctx context.Context, where string, args ...any) ([]StoredRemotePath, error) {
	return queryStoredRemotePaths(ctx, s.db, where, args...)
}

func queryStoredRemotePaths(ctx context.Context, db rowsQuerier, where string, args ...any) ([]StoredRemotePath, error) {
	return queryRows(ctx, db, `
		SELECT rp.id, rp.content_id, rp.written_run_id,
		       rp.state, rp.displaced_run_id, rp.mtime_ns, rp.checksum,
		       CASE fo.path WHEN '' THEN rp.name ELSE fo.path || '/' || rp.name END,
		       c.size_bytes, c.blake3, v.id, v.name, rp.verified_at_ns IS NOT NULL,
		       CASE WHEN rp.state = 'lost' AND rp.displaced_run_id IS NULL THEN EXISTS (
		           SELECT 1 FROM files other CROSS JOIN remote_paths later ON later.content_id = other.content_id
		           WHERE other.folder_id = rp.folder_id AND other.name = rp.name AND other.content_id <> rp.content_id
		             AND later.folder_id = rp.folder_id AND later.name = rp.name
		             AND later.destination = rp.destination AND later.id > rp.id
		       ) ELSE 0 END
		FROM remote_paths rp
		JOIN folders fo ON fo.id = rp.folder_id
		JOIN volumes v ON v.id = fo.volume_id
		JOIN contents c ON c.id = rp.content_id
		WHERE `+where+`
		ORDER BY rp.verified_at_ns IS NOT NULL, rp.verified_at_ns, rp.id
	`, func(sc rowScanner) (StoredRemotePath, error) {
		var r StoredRemotePath
		err := sc.Scan(&r.ID, &r.ContentID, &r.WrittenRunID,
			&r.State, &r.DisplacedRunID, &r.MtimeNs, &r.Checksum,
			&r.Path, &r.SizeBytes, &r.Blake3, &r.VolumeID, &r.Volume, &r.Verified, &r.Superseded)
		return r, err
	}, args...)
}

// RecordRemotePathVerified records that a read of a live or displaced
// row's stored bytes just hashed to checksum, its content's BLAKE3 in
// lowercase hex, at atNs, and reports whether it did. A row that already
// records a checksum must record this one — a read never replaces the
// fingerprint it re-confirms — and a row a push moved since is left alone.
// wasVerified is whether the row held a proof when the pass listed it: such a
// row is stamped only while it still holds one, so a proof withdrawn since
// stays withdrawn. runID is the pass's run, which records nothing once it has
// ended.
func (s *Store) RecordRemotePathVerified(ctx context.Context, id int64, checksum string, atNs int64, wasVerified bool, runID int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE remote_paths SET checksum_algo = ?, checksum = ?, verified_at_ns = ?
		WHERE id = ? AND state IN ('live', 'displaced') AND (checksum IS NULL OR checksum = ?)
		  AND (NOT ? OR verified_at_ns IS NOT NULL) AND `+runNotEnded,
		ChecksumAlgoBlake3, checksum, atNs, id, checksum, wasVerified, runID)
	if err != nil {
		return false, fmt.Errorf("record verification of remote path %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("record verification of remote path %d: %w", id, err)
	}
	return n == 1, nil
}

// WithdrawRemotePathVerification clears verified_at_ns after a verification
// pass could not read the copy, so the row stops proving its content until a
// read confirms it again. The checksum stays for that comparison.
func (s *Store) WithdrawRemotePathVerification(ctx context.Context, id int64) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE remote_paths SET verified_at_ns = NULL WHERE id = ?`, id); err != nil {
		return fmt.Errorf("withdraw verification of remote path %d: %w", id, err)
	}
	return nil
}

// lostPlaceFree selects whether no row is live at, or on its way out of, the
// place the lost row rp describes. Each half is answered by a partial index, at
// the same cost however many rows share the content.
const lostPlaceFree = `NOT EXISTS (
		SELECT 1 FROM remote_paths other
		WHERE rp.displaced_run_id IS NULL AND other.destination = rp.destination
		  AND other.folder_id = rp.folder_id AND other.name = rp.name AND other.state IN ('committing', 'live')
	) AND NOT EXISTS (
		SELECT 1 FROM remote_paths other
		WHERE other.destination = rp.destination AND other.folder_id = rp.folder_id AND other.name = rp.name
		  AND other.state IN ('committing', 'displacing') AND other.state = 'displacing'
		  AND (rp.displaced_run_id IS NULL OR other.displaced_run_id = rp.displaced_run_id)
	)`

// ListLostRemotePaths returns the destination's lost rows whose place is free,
// the newest first: the copies a verify pass looks for again. A place in history
// is also taken while a displaced row holds it.
func (s *Store) ListLostRemotePaths(ctx context.Context, destination string) ([]StoredRemotePath, error) {
	rows, err := s.storedRemotePaths(ctx, `rp.destination = ? AND rp.state = 'lost' AND `+lostPlaceFree+`
		AND (rp.displaced_run_id IS NULL OR (rp.folder_id, rp.name, rp.displaced_run_id) NOT IN (
			SELECT folder_id, name, displaced_run_id FROM remote_paths
			WHERE destination = ? AND state = 'displaced'))`, destination, destination)
	slices.SortFunc(rows, func(a, b StoredRemotePath) int { return cmp.Compare(b.ID, a.ID) })
	return rows, err
}

// ListLostRemotePathsAt returns the lost rows of the versions that stood at rel
// in the volume's mirrored tree.
func (s *Store) ListLostRemotePathsAt(ctx context.Context, destination string, volumeID int64, rel string) ([]StoredRemotePath, error) {
	folder, name := splitFilePath(rel)
	return s.storedRemotePaths(ctx, `rp.destination = ? AND rp.state = 'lost' AND rp.displaced_run_id IS NULL
		AND v.id = ? AND fo.path = ? AND rp.name = ?`, destination, volumeID, folder, name)
}

// TakeBackRemotePath returns a lost row whose version is at its place again to
// live, or to displaced for one in history, and reports whether it did.
// checksum is the BLAKE3 a read of the copy just confirmed; empty, where nothing
// was read, leaves the row without a verification, and moves only a row that
// records no fingerprint: a read may have found damage behind an unchanged size
// and mtime.
//
// The caller holds the volume's tree (LockSync) and has seen the copy at its
// place under it, so no sync moves what is there. The row also stays lost while
// a row is live at, or moving out of, its place. Only one sync writes a place in
// history, once, so ListLostRemotePaths alone looks for a displaced row there,
// and the caller takes back one row per place. runID is the caller's run, which
// takes nothing back once it has ended.
func (s *Store) TakeBackRemotePath(ctx context.Context, id int64, checksum string, runID int64) (bool, error) {
	var algo, sum sql.NullString
	var verified sql.NullInt64
	if checksum != "" {
		algo = sql.NullString{String: ChecksumAlgoBlake3, Valid: true}
		sum = sql.NullString{String: checksum, Valid: true}
		verified = sql.NullInt64{Int64: NowNs(), Valid: true}
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE remote_paths AS rp
		SET state = CASE WHEN displaced_run_id IS NULL THEN 'live' ELSE 'displaced' END,
		    checksum_algo = COALESCE(checksum_algo, ?), checksum = COALESCE(checksum, ?), verified_at_ns = ?, lost_run_id = NULL
		WHERE id = ? AND state = 'lost' AND (? IS NOT NULL OR checksum IS NULL) AND `+runNotEnded+` AND `+lostPlaceFree,
		algo, sum, verified, id, sum, runID)
	if err != nil {
		return false, fmt.Errorf("take back remote path %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("take back remote path %d: %w", id, err)
	}
	return n == 1, nil
}

// LoseStoredRemotePath marks a row lost that a verify pass found missing or
// changed, provided it is still in state, the state the pass read it in, and
// latches alarm in the same transaction: later passes report nothing for a lost
// row. moved reports whether the row moved: a push may have moved it since, and
// then the pass's finding describes a version that is no longer there. raised is
// RaiseDestinationAlarm's.
func (s *Store) LoseStoredRemotePath(ctx context.Context, id int64, state string, alarm DestinationAlarm) (moved, raised bool, err error) {
	return s.loseRemotePath(ctx, id, state, alarm, nil)
}

// LosePushedRemotePath is LoseStoredRemotePath for a row of the volume that a
// push found missing or changed. It latches alarm only when the volume holds
// the row's content in no present file, which gone reports: a push can write
// any other content again.
func (s *Store) LosePushedRemotePath(ctx context.Context, volumeID int64, row RemotePath, alarm DestinationAlarm) (gone, raised bool, err error) {
	_, raised, err = s.loseRemotePath(ctx, row.ID, row.State, alarm, func(tx *sql.Tx) (bool, error) {
		held, err := volumeHoldsContent(ctx, tx, volumeID, row.ContentID)
		gone = !held
		return gone, err
	})
	return gone, raised, err
}

// loseRemotePath moves a row still in state to lost and, in the same
// transaction, latches alarm if latches is nil or says so.
func (s *Store) loseRemotePath(ctx context.Context, id int64, state string, alarm DestinationAlarm, latches func(*sql.Tx) (bool, error)) (moved, raised bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, false, fmt.Errorf("begin losing remote path %d: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()

	latch := true
	if latches != nil {
		if latch, err = latches(tx); err != nil {
			return false, false, err
		}
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE remote_paths SET state = 'lost', lost_run_id = ? WHERE id = ? AND state = ? AND state IN ('live', 'displacing', 'displaced')
	`, alarm.RaisedRunID, id, state)
	if err != nil {
		return false, false, fmt.Errorf("mark remote path %d lost: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, false, fmt.Errorf("mark remote path %d lost: %w", id, err)
	}
	if n != 1 {
		return false, false, nil
	}
	if latch {
		if raised, err = raiseDestinationAlarmTx(ctx, tx, alarm); err != nil {
			return false, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, false, fmt.Errorf("commit losing remote path %d: %w", id, err)
	}
	return true, raised, nil
}

// unheldLostFilter selects the lost rows (alias rp) of destination ?1 whose
// content no live or displaced row on it holds. The held contents are looked up
// once per statement, however many lost rows share one.
const unheldLostFilter = `rp.destination = ?1 AND rp.state = 'lost'
		AND rp.content_id NOT IN (
			SELECT held.content_id FROM remote_paths held
			WHERE held.content_id IN (SELECT content_id FROM remote_paths WHERE destination = ?1 AND state = 'lost')
			  AND held.destination = ?1 AND held.state IN ('live', 'displaced')
		)`

// ListUnheldLostPaths returns the destination's lost rows whose content no
// live or displaced row on it holds: the copies it lost and has not got back.
func (s *Store) ListUnheldLostPaths(ctx context.Context, destination string) ([]StoredRemotePath, error) {
	return s.storedRemotePaths(ctx, unheldLostFilter, destination)
}

// unshownLostFilter selects the unheld lost rows of destination ?1 whose loss no
// finished verify pass reported. A row lost before rows recorded their run is
// none of them.
const unshownLostFilter = unheldLostFilter + ` AND rp.lost_run_id IS NOT NULL AND NOT ` + lossReported

// uncoveredLostFilter selects the unheld lost rows of destination ?1 that no
// operator's clear of its alarm covered: none came after the first verify pass
// to report the loss.
const uncoveredLostFilter = unheldLostFilter + ` AND NOT EXISTS (
		SELECT 1 FROM runs_audit cleared
		WHERE cleared.transition = '` + TransitionAlarmClear + `' AND cleared.operator IS NOT NULL
		  AND cleared.note = 'destination=' || ?1
		  AND cleared.at_ns >= COALESCE((SELECT MIN(at_ns) FROM runs_audit
		      WHERE run_id = rp.lost_run_id AND transition = '` + TransitionVerifyDestination + `'), 0)
	)`

// ListUnshownLostPaths returns the destination's unheld lost rows whose loss no
// finished verify pass reported, those of the pass runID aside.
func (s *Store) ListUnshownLostPaths(ctx context.Context, destination string, runID int64) ([]StoredRemotePath, error) {
	return s.storedRemotePaths(ctx, unshownLostFilter+` AND rp.lost_run_id <> ?2`, destination, runID)
}

// SetRemotePathLostRun puts runID, of a verify pass about to name it, on a lost
// row.
func (s *Store) SetRemotePathLostRun(ctx context.Context, id, runID int64) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE remote_paths SET lost_run_id = ? WHERE id = ? AND state = 'lost'`, runID, id); err != nil {
		return fmt.Errorf("put run %d on lost remote path %d: %w", runID, id, err)
	}
	return nil
}

// ListUnacknowledgedLosses returns the volume's unheld lost rows on the
// destination whose content no present file of the volume holds, and left the
// volume after an operator last acknowledged the destination's alarm: losses
// no push can write again and no acknowledgement covers.
//
// Content left in the run that last changed the status of one of its files
// rows, and an offloaded row left in its offload run also once another file
// takes its path. A run that had not ended at the acknowledgement counts as
// after it.
func (s *Store) ListUnacknowledgedLosses(ctx context.Context, destination string, volumeID int64) ([]StoredRemotePath, error) {
	return s.storedRemotePaths(ctx, unheldLostFilter+` AND v.id = ?2
		AND NOT EXISTS (
			SELECT 1 FROM files f JOIN folders fo ON fo.id = f.folder_id
			WHERE f.content_id = rp.content_id AND fo.volume_id = ?2 AND f.status = 'present'
			  AND `+reservedSubtreeFilter+`
		)
		AND EXISTS (
			SELECT 1 FROM files f
			JOIN folders fo ON fo.id = f.folder_id
			JOIN runs seen ON seen.id = f.last_seen_run_id
			JOIN runs departed ON departed.id = CASE seen.kind
				WHEN 'offload' THEN seen.id
				ELSE COALESCE(f.status_changed_run_id, f.first_seen_run_id) END
			WHERE f.content_id = rp.content_id AND fo.volume_id = ?2
			  AND `+reservedSubtreeFilter+`
			  AND COALESCE(departed.ended_at_ns > (
				SELECT COALESCE(MAX(at_ns), 0) FROM runs_audit
				WHERE transition = ?3 AND operator IS NOT NULL AND note = 'destination=' || ?1
			  ), 1)
		)`, destination, volumeID, TransitionAlarmClear)
}

// ListRemotePathRepairs returns the volume's present paths the destination
// lost: a lost row holds the path's current content, and no committing or
// live row does. A push writes them again although the index did not change
// — the planner's repairs. Ordered by path, like the delta.
func (s *Store) ListRemotePathRepairs(ctx context.Context, destination string, volumeID int64) ([]PathDelta, error) {
	return queryRows(ctx, s.db, `
		SELECT DISTINCT `+pathFromFolderAndName+`, f.folder_id, f.content_id, c.blake3, c.size_bytes, f.mtime_ns, f.status
		FROM remote_paths rp
		JOIN files f ON f.folder_id = rp.folder_id AND f.name = rp.name AND f.content_id = rp.content_id
		JOIN folders fo ON fo.id = f.folder_id
		JOIN contents c ON c.id = f.content_id
		WHERE rp.destination = ? AND rp.state = 'lost'
		  AND fo.volume_id = ? AND f.status = 'present'
		  AND `+reservedSubtreeFilter+`
		  AND NOT EXISTS (
			SELECT 1 FROM remote_paths held
			WHERE held.destination = rp.destination AND held.folder_id = rp.folder_id
			  AND held.name = rp.name AND held.content_id = rp.content_id
			  AND held.state IN ('committing', 'live')
		  )
		ORDER BY 1
	`, scanPathDelta, destination, volumeID)
}
