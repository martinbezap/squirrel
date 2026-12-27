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
