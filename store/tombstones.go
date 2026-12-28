package store

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
)

// A tombstone says that an offloaded file is gone for good and that somebody
// accepted this. A check that proves a copy ends it, and its row stays.

// FreedKey names a freed file of a volume by its path and content.
type FreedKey struct {
	Path      string
	ContentID int64
}

// countingTombstone joins a tombstones row t to the files row f it counts for.
const countingTombstone = `f.folder_id = t.folder_id AND f.name = t.name AND f.content_id = t.content_id
	AND f.status = 'offloaded' AND f.status_changed_run_id = t.freed_run_id AND t.ended_run_id IS NULL`

// ListTombstoned returns the files of the volume with a tombstone that counts,
// each with when the latest one was placed. One counts until it is ended, while
// its file is still offloaded by the same offload.
func (s *Store) ListTombstoned(ctx context.Context, volumeID int64) (map[FreedKey]int64, error) {
	out, err := s.queryFreedKeys(ctx, `
		SELECT `+pathFromFolderAndName+`, f.content_id, MAX(t.placed_at_ns)
		FROM tombstones t
		JOIN files f ON `+countingTombstone+`
		JOIN folders fo ON fo.id = f.folder_id
		WHERE fo.volume_id = ?
		GROUP BY t.folder_id, t.name, t.content_id
	`, volumeID)
	if err != nil {
		return nil, fmt.Errorf("list the tombstones of volume %d: %w", volumeID, err)
	}
	return out, nil
}

// EndTombstones ends the tombstones of the contents that destination has a
// proof of, as ContentProofKeysOn lists them. A run that has ended ends none.
func (s *Store) EndTombstones(ctx context.Context, destination string, runID int64) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE tombstones AS t SET ended_run_id = ?1 WHERE ended_run_id IS NULL AND (
		EXISTS (SELECT 1 FROM remote_objects o WHERE o.content_id = t.content_id AND o.destination = ?2
			AND o.checksum IS NOT NULL AND o.verified_at_ns IS NOT NULL)
		OR EXISTS (SELECT 1 FROM pack_members pm JOIN remote_packs rp ON rp.pack_id = pm.pack_id
			WHERE pm.content_id = t.content_id AND rp.destination = ?2 AND rp.checksum IS NOT NULL AND rp.verified_at_ns IS NOT NULL)
		OR EXISTS (SELECT 1 FROM remote_paths p WHERE p.content_id = t.content_id AND p.destination = ?2
			AND p.state IN ('live', 'displaced') AND p.checksum IS NOT NULL AND p.verified_at_ns IS NOT NULL)
	) AND `+runNotEnded, runID, destination, runID); err != nil {
		return fmt.Errorf("end the tombstones of what %q holds: %w", destination, err)
	}
	return nil
}

// PlaceTombstones gives each of files a tombstone in the name of operator, and
// returns the run that placed them. It places none unless every file is still
// offloaded by the same offload.
func (s *Store) PlaceTombstones(ctx context.Context, volume Volume, files []FileRow, operator string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin placing tombstones: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	runID, err := recordAuditRunTx(ctx, tx, TransitionTombstone, operator, "volume="+volume.Name)
	if err != nil {
		return 0, err
	}
	atNs := NowNs()
	for _, f := range files {
		folder, name := splitFilePath(f.Path)
		res, err := tx.ExecContext(ctx, `
			INSERT INTO tombstones (folder_id, name, content_id, freed_run_id, tombstone_run_id, placed_at_ns, operator)
			SELECT f.folder_id, f.name, f.content_id, f.status_changed_run_id, ?, ?, ?
			FROM files f JOIN folders fo ON fo.id = f.folder_id
			WHERE fo.volume_id = ? AND fo.path = ? AND f.name = ? AND f.content_id = ?
			  AND f.status = 'offloaded' AND f.status_changed_run_id = ?
		`, runID, atNs, operator, volume.ID, folder, name, f.ContentID, f.StatusChangedRunID)
		if err != nil {
			return 0, fmt.Errorf("tombstone %s: %w", f.Path, err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return 0, cmp.Or(err, fmt.Errorf("%s changed just now, so nothing was changed", f.Path))
		}
	}
	return runID, tx.Commit()
}

// tombstonesAnswerAlarm is true for the destination or machine ?1 where its
// alarm is about nothing but open losses of tombstoned files: the last verify
// pass, whose note starts with ?2, checked everything; the alarm is of this
// index; of the uploads of a destination one is proven or none is left, and none
// is unproven without being lost; and there is an open loss, and each lost
// content, every member of a lost pack among them, has files that are all
// tombstoned, none of them present. A content that no path holds now, an older
// version, counts where the file now at each path that held it got its tombstone
// after a verify pass had reported the content lost. The order of their audit
// entries says so, since a pass that began earlier can report later.
const tombstonesAnswerAlarm = `WITH lost AS (
		SELECT content_id, lost_run_id FROM remote_objects WHERE destination = ?1 AND ` + openLoss + `
		UNION SELECT content_id, lost_run_id FROM remote_packs JOIN pack_members USING (pack_id) WHERE destination = ?1 AND ` + openLoss + `
		UNION SELECT content_id, lost_run_id FROM remote_paths rp WHERE ` + uncoveredLostFilter + `
		UNION SELECT content_id, lost_run_id FROM freed_losses WHERE ` + openFreedLosses + `)
	SELECT COALESCE((
		SELECT r.status IN ('success', 'partial') AND instr(a.note, ' unchecked=0 ') > 0 AND instr(a.note, ' lacking_key=0 ') > 0
		FROM runs_audit a JOIN runs r ON r.id = a.run_id
		WHERE a.transition = '` + TransitionVerifyDestination + `' AND substr(a.note, 1, length(?2)) = ?2 AND r.status <> 'running'
		ORDER BY a.id DESC LIMIT 1), 0)
	AND NOT EXISTS (SELECT 1 FROM destination_alarms WHERE destination = ?1 AND kind = '` + AlarmKindVerifyMismatchBeforeReset + `')
	AND (SELECT (COUNT(proven) > 0 OR TOTAL(kept) = 0) AND TOTAL(unproven) = 0 FROM (
		SELECT verified_at_ns AS proven, lost_run_id IS NULL AS kept, lost_run_id IS NULL AND ` + unprovenUpload + ` AS unproven FROM remote_objects WHERE destination = ?1
		UNION ALL SELECT verified_at_ns, lost_run_id IS NULL, lost_run_id IS NULL AND ` + unprovenUpload + ` FROM remote_packs WHERE destination = ?1
		UNION ALL SELECT CASE WHEN state <> 'lost' THEN verified_at_ns END, state <> 'lost', 0 FROM remote_paths WHERE destination = ?1))
	AND (SELECT COUNT(*) > 0 AND MIN(COALESCE((
		SELECT MIN(EXISTS (SELECT 1 FROM tombstones t WHERE ` + countingTombstone + `))
		FROM files f WHERE f.content_id = lost.content_id AND f.status IN ('present', 'offloaded')), (
		SELECT MIN(EXISTS (SELECT 1 FROM files f JOIN tombstones t ON ` + countingTombstone + ` WHERE f.folder_id = o.folder_id AND f.name = o.name
			AND (SELECT MIN(id) FROM runs_audit WHERE run_id = t.tombstone_run_id AND transition = '` + TransitionTombstone + `')
			  > (SELECT MAX(id) FROM runs_audit WHERE run_id = lost.lost_run_id AND transition = '` + TransitionVerifyDestination + `')))
		FROM files o WHERE o.content_id = lost.content_id), 0)) FROM lost)`

// ContentPlaces returns, per content of files, the places that the index has a
// record of a copy at, whether or not a config declares them: true where every one there
// is lost. A place is a destination with an upload record of the content, or a
// machine that a check found without a freed file of it.
func (s *Store) ContentPlaces(ctx context.Context, files []FileRow) (map[int64]map[string]bool, error) {
	contentIDs := make([]int64, len(files))
	for i, f := range files {
		contentIDs[i] = f.ContentID
	}
	ids, err := json.Marshal(contentIDs)
	if err != nil {
		return nil, fmt.Errorf("encode content ids: %w", err)
	}
	out := map[int64]map[string]bool{}
	_, err = queryRows(ctx, s.db, `
		WITH named AS MATERIALIZED (SELECT DISTINCT value AS content_id FROM json_each(?))
		SELECT content_id, place, MIN(lost) FROM (
			SELECT o.content_id, o.destination AS place, o.lost_run_id IS NOT NULL AS lost FROM named
			CROSS JOIN remote_objects o ON o.content_id = named.content_id
			UNION ALL
			SELECT pm.content_id, rp.destination, rp.lost_run_id IS NOT NULL FROM named
			CROSS JOIN pack_members pm ON pm.content_id = named.content_id
			JOIN remote_packs rp ON rp.pack_id = pm.pack_id
			UNION ALL
			SELECT p.content_id, p.destination, p.state = 'lost' FROM named
			CROSS JOIN remote_paths p ON p.content_id = named.content_id
			UNION ALL
			SELECT freed_losses.content_id, freed_losses.machine, 1 FROM named
			CROSS JOIN freed_losses ON freed_losses.content_id = named.content_id
			WHERE `+currentFreedLoss+`
		) GROUP BY content_id, place
	`, func(sc rowScanner) (content int64, err error) {
		var place string
		var lost bool
		if err := sc.Scan(&content, &place, &lost); err != nil {
			return 0, err
		}
		if out[content] == nil {
			out[content] = map[string]bool{}
		}
		out[content][place] = lost
		return content, nil
	}, string(ids))
	if err != nil {
		return nil, fmt.Errorf("look up the records of contents: %w", err)
	}
	return out, nil
}

// ListFreedLossKeys returns the freed files of the volume that machine is
// recorded to have lost since the offload that freed them, each with the run
// that found it.
func (s *Store) ListFreedLossKeys(ctx context.Context, volumeID int64, machine string) (map[FreedKey]int64, error) {
	out, err := s.queryFreedKeys(ctx, `
		SELECT `+pathFromFolderAndName+`, f.content_id, freed_losses.lost_run_id
		FROM freed_losses
		JOIN files f ON f.folder_id = freed_losses.folder_id AND f.name = freed_losses.name AND f.content_id = freed_losses.content_id
		JOIN folders fo ON fo.id = f.folder_id
		WHERE fo.volume_id = ? AND freed_losses.machine = ? AND `+currentFreedLoss, volumeID, machine)
	if err != nil {
		return nil, fmt.Errorf("list the files %q lost: %w", machine, err)
	}
	return out, nil
}

// queryFreedKeys reads rows of path, content and a number into a map.
func (s *Store) queryFreedKeys(ctx context.Context, query string, args ...any) (map[FreedKey]int64, error) {
	out := map[FreedKey]int64{}
	_, err := queryRows(ctx, s.db, query, func(sc rowScanner) (k FreedKey, err error) {
		var value int64
		err = sc.Scan(&k.Path, &k.ContentID, &value)
		out[k] = value
		return k, err
	}, args...)
	return out, err
}
