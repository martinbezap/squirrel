package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// A tombstone says that an offloaded file is gone for good and that somebody
// accepted this. Rows are only ever added; whether one counts is decided when it
// is read.

// tombstoneCounts is true for a tombstones row t that counts: its file is still
// offloaded by the same offload, no loss of its content was recorded in a later
// run than the tombstone's, and no check has proven a copy of it since.
const tombstoneCounts = `(EXISTS (SELECT 1 FROM files f
		WHERE f.folder_id = t.folder_id AND f.name = t.name AND f.content_id = t.content_id
		  AND f.status = 'offloaded' AND f.status_changed_run_id = t.freed_run_id)
	AND NOT EXISTS (SELECT 1 FROM remote_objects o WHERE o.content_id = t.content_id
		AND (o.lost_run_id > t.tombstone_run_id OR o.verified_at_ns > t.placed_at_ns))
	AND NOT EXISTS (SELECT 1 FROM pack_members pm JOIN remote_packs p ON p.pack_id = pm.pack_id
		WHERE pm.content_id = t.content_id AND (p.lost_run_id > t.tombstone_run_id OR p.verified_at_ns > t.placed_at_ns))
	AND NOT EXISTS (SELECT 1 FROM remote_paths p WHERE p.content_id = t.content_id
		AND (p.state = 'lost' AND p.lost_run_id > t.tombstone_run_id OR p.verified_at_ns > t.placed_at_ns))
	AND NOT EXISTS (SELECT 1 FROM freed_losses l WHERE l.content_id = t.content_id AND l.lost_run_id > t.tombstone_run_id))`

// Tombstone is what the tombstones of one file and content come to.
type Tombstone struct {
	Path      string
	ContentID int64
	SizeBytes int64
	// PlacedAtNs is when the latest one was placed.
	PlacedAtNs int64
	// Counts is set while one of them counts.
	Counts bool
}

// ListTombstones returns the tombstoned files of the volume in path order.
func (s *Store) ListTombstones(ctx context.Context, volumeID int64) ([]Tombstone, error) {
	tombstones, err := queryRows(ctx, s.db, `
		SELECT CASE fo.path WHEN '' THEN t.name ELSE fo.path || '/' || t.name END,
		       t.content_id, c.size_bytes, MAX(t.placed_at_ns), MAX(`+tombstoneCounts+`)
		FROM tombstones t
		JOIN folders fo ON fo.id = t.folder_id
		JOIN contents c ON c.id = t.content_id
		WHERE fo.volume_id = ?
		GROUP BY t.folder_id, t.name, t.content_id
		ORDER BY 1
	`, func(sc rowScanner) (t Tombstone, err error) {
		err = sc.Scan(&t.Path, &t.ContentID, &t.SizeBytes, &t.PlacedAtNs, &t.Counts)
		return t, err
	}, volumeID)
	if err != nil {
		return nil, fmt.Errorf("list the tombstones of volume %d: %w", volumeID, err)
	}
	return tombstones, nil
}

// ContentPlaces returns, per content, the destinations with an upload record of
// it, whether or not a config declares them: true where every record of it
// there is lost.
func (s *Store) ContentPlaces(ctx context.Context, contentIDs []int64) (map[int64]map[string]bool, error) {
	ids, err := json.Marshal(contentIDs)
	if err != nil {
		return nil, fmt.Errorf("encode content ids: %w", err)
	}
	type record struct {
		content     int64
		destination string
		lost        bool
	}
	records, err := queryRows(ctx, s.db, `
		WITH named AS MATERIALIZED (SELECT DISTINCT value AS content_id FROM json_each(?))
		SELECT content_id, destination, MIN(lost) FROM (
			SELECT o.content_id, o.destination, o.lost_run_id IS NOT NULL AS lost FROM named
			CROSS JOIN remote_objects o ON o.content_id = named.content_id
			UNION ALL
			SELECT pm.content_id, rp.destination, rp.lost_run_id IS NOT NULL FROM named
			CROSS JOIN pack_members pm ON pm.content_id = named.content_id
			JOIN remote_packs rp ON rp.pack_id = pm.pack_id
			UNION ALL
			SELECT p.content_id, p.destination, p.state = 'lost' FROM named
			CROSS JOIN remote_paths p ON p.content_id = named.content_id
		) GROUP BY content_id, destination
	`, func(sc rowScanner) (r record, err error) {
		err = sc.Scan(&r.content, &r.destination, &r.lost)
		return r, err
	}, string(ids))
	if err != nil {
		return nil, fmt.Errorf("look up the records of contents: %w", err)
	}
	out := map[int64]map[string]bool{}
	for _, r := range records {
		if out[r.content] == nil {
			out[r.content] = map[string]bool{}
		}
		out[r.content][r.destination] = r.lost
	}
	return out, nil
}

// ListVolumePlaces returns every target the volume was synced to or from, or has
// durability evidence about, by name.
func (s *Store) ListVolumePlaces(ctx context.Context, volumeID int64) ([]string, error) {
	places, err := queryRows(ctx, s.db, `
		SELECT destination FROM runs WHERE volume_id = ?1 AND kind = 'sync' AND destination IS NOT NULL
		UNION SELECT destination FROM destination_run_ids WHERE volume_id = ?1
		ORDER BY 1
	`, func(sc rowScanner) (name string, err error) { err = sc.Scan(&name); return name, err }, volumeID)
	if err != nil {
		return nil, fmt.Errorf("list the places of volume %d: %w", volumeID, err)
	}
	return places, nil
}

// FreedKey names a freed file of a volume by its path and content.
type FreedKey struct {
	Path      string
	ContentID int64
}

// ListFreedLossKeys returns the freed files of the volume that machine is
// recorded to have lost since the offload that freed them.
func (s *Store) ListFreedLossKeys(ctx context.Context, volumeID int64, machine string) (map[FreedKey]bool, error) {
	keys, err := queryRows(ctx, s.db, `
		SELECT CASE fo.path WHEN '' THEN freed_losses.name ELSE fo.path || '/' || freed_losses.name END, freed_losses.content_id
		FROM freed_losses JOIN folders fo ON fo.id = freed_losses.folder_id
		WHERE fo.volume_id = ? AND freed_losses.machine = ? AND `+currentFreedLoss,
		func(sc rowScanner) (k FreedKey, err error) { err = sc.Scan(&k.Path, &k.ContentID); return k, err },
		volumeID, machine)
	if err != nil {
		return nil, fmt.Errorf("list the files %q lost: %w", machine, err)
	}
	out := make(map[FreedKey]bool, len(keys))
	for _, k := range keys {
		out[k] = true
	}
	return out, nil
}

// FreedFile is an offloaded file as the index had it when somebody chose it for
// a tombstone.
type TombstoneRequest struct {
	Path                  string
	ContentID, FreedRunID int64
}

// AlarmEnding is what placing tombstones did about the alarm of one place.
type AlarmEnding struct {
	Destination string
	Ended       bool
	// OtherFiles is set when the alarm stays for losses of files without a
	// tombstone.
	OtherFiles bool
}

// PlaceTombstones gives each of files that is still offloaded by the same
// offload a tombstone, in the name of operator, and returns those. In the same
// transaction it ends the alarm of each of places that is about nothing but
// losses of tombstoned files.
func (s *Store) PlaceTombstones(ctx context.Context, volume Volume, files []TombstoneRequest, places []string, operator string) (placed []TombstoneRequest, alarms []AlarmEnding, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin placing tombstones: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if len(files) > 0 {
		if placed, err = insertTombstonesTx(ctx, tx, volume, files, operator); err != nil {
			return nil, nil, fmt.Errorf("place tombstones in volume %q: %w", volume.Name, err)
		}
	}
	for _, place := range places {
		ending, err := endCoveredAlarmTx(ctx, tx, place, operator)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("end the alarm of %q: %w", place, err)
		}
		alarms = append(alarms, ending)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit tombstones: %w", err)
	}
	return placed, alarms, nil
}

func insertTombstonesTx(ctx context.Context, tx *sql.Tx, volume Volume, files []TombstoneRequest, operator string) (placed []TombstoneRequest, err error) {
	runID, err := recordAuditRunTx(ctx, tx, TransitionTombstone, operator, "volume="+volume.Name)
	if err != nil {
		return nil, err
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
		`, runID, atNs, operator, volume.ID, folder, name, f.ContentID, f.FreedRunID)
		if err != nil {
			return nil, fmt.Errorf("tombstone %s: %w", f.Path, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, fmt.Errorf("tombstone %s: %w", f.Path, err)
		} else if n == 1 {
			placed = append(placed, f)
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE runs SET file_count = ? WHERE id = ?`, len(placed), runID)
	return placed, err
}

// openLossesByContent counts the open losses of destination ?1 and those among
// them that a tombstone does not cover: none of the lost contents has one that
// counts, or one of them is still the content of a file without one.
const openLossesByContent = `
	WITH losses(loss, content_id) AS (
		SELECT 'object ' || content_id, content_id FROM remote_objects WHERE destination = ?1 AND ` + openLoss + `
		UNION ALL
		SELECT 'pack ' || remote_packs.pack_id, pm.content_id FROM remote_packs
		JOIN pack_members pm ON pm.pack_id = remote_packs.pack_id WHERE destination = ?1 AND ` + openLoss + `
		UNION ALL
		SELECT 'copy ' || rp.id, rp.content_id FROM remote_paths rp WHERE ` + uncoveredLostFilter + `
	), tombstoned AS MATERIALIZED (
		SELECT folder_id, name, content_id FROM tombstones t WHERE ` + tombstoneCounts + `
	), judged AS (
		SELECT MAX(l.content_id IN (SELECT content_id FROM tombstoned)) AS covered,
		       MAX(EXISTS (SELECT 1 FROM files f WHERE f.content_id = l.content_id AND (f.status = 'present'
		           OR f.status = 'offloaded' AND (f.folder_id, f.name, f.content_id) NOT IN (SELECT * FROM tombstoned)))) AS wanted
		FROM losses l GROUP BY l.loss
		UNION ALL
		SELECT (folder_id, name, content_id) IN (SELECT * FROM tombstoned), 0
		FROM freed_losses WHERE ` + openFreedLosses + `
	)
	SELECT COUNT(*), COALESCE(SUM(NOT covered OR wanted), 0) FROM judged`

// nothingElseKeeps is true when the alarm of destination ?1 is of this index, the
// destination has no object or pack without its verification but not lost, and
// the last verify, whose note starts with ?2, lacked no key.
const nothingElseKeeps = `
	SELECT kind = '` + AlarmKindVerifyMismatch + `'
	  AND NOT EXISTS (SELECT 1 FROM remote_objects WHERE destination = ?1 AND lost_run_id IS NULL AND ` + unprovenUpload + `)
	  AND NOT EXISTS (SELECT 1 FROM remote_packs WHERE destination = ?1 AND lost_run_id IS NULL AND ` + unprovenUpload + `)
	  AND COALESCE((SELECT instr(note, ' lacking_key=0 ') > 0 FROM runs_audit
	      WHERE transition = '` + TransitionVerifyDestination + `' AND substr(note, 1, length(?2)) = ?2
	      ORDER BY id DESC LIMIT 1), 1)
	FROM destination_alarms WHERE destination = ?1`

// endCoveredAlarmTx ends the alarm of destination where tombstones cover all it
// is about and a finished verify reported every loss there. It returns
// sql.ErrNoRows for a destination that is not in alarm.
func endCoveredAlarmTx(ctx context.Context, tx *sql.Tx, destination, operator string) (AlarmEnding, error) {
	ending := AlarmEnding{Destination: destination}
	var alone bool
	if err := tx.QueryRowContext(ctx, nothingElseKeeps, destination, "destination="+destination+" ").Scan(&alone); err != nil {
		return ending, err
	}
	var open, uncovered int
	if err := tx.QueryRowContext(ctx, openLossesByContent, destination).Scan(&open, &uncovered); err != nil {
		return ending, err
	}
	ending.OtherFiles = uncovered > 0
	if !alone || open == 0 || uncovered > 0 {
		return ending, nil
	}
	_, err := clearAlarmTx(ctx, tx, destination, operator)
	if errors.Is(err, ErrUnreportedLoss) {
		return ending, nil
	}
	ending.Ended = err == nil
	return ending, err
}

// DestinationLostEverything reports whether the destination records copies and
// every one of them is lost.
func (s *Store) DestinationLostEverything(ctx context.Context, destination string) (bool, error) {
	var lost bool
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) > 0 AND COUNT(lost) = COUNT(*) FROM (
			SELECT lost_run_id AS lost FROM remote_objects WHERE destination = ?1
			UNION ALL SELECT lost_run_id FROM remote_packs WHERE destination = ?1
			UNION ALL SELECT CASE state WHEN 'lost' THEN 1 END FROM remote_paths WHERE destination = ?1)
	`, destination).Scan(&lost)
	if err != nil {
		return false, fmt.Errorf("look up what %q still has: %w", destination, err)
	}
	return lost, nil
}
