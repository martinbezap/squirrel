package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
)

// A freed_losses record says that a machine no longer holds a file which an
// offload freed on its word. It is current while the file is still offloaded by
// that same offload.

// currentFreedLoss is true for a current record.
const currentFreedLoss = `EXISTS (SELECT 1 FROM files f
	WHERE f.folder_id = freed_losses.folder_id AND f.name = freed_losses.name AND f.content_id = freed_losses.content_id
	  AND f.status = 'offloaded' AND f.status_changed_run_id = freed_losses.freed_run_id)`

// notLostThere is true for a files row f with no loss on record at machine ?3.
const notLostThere = `NOT EXISTS (SELECT 1 FROM freed_losses l WHERE l.machine = ?3 AND l.folder_id = f.folder_id
	AND l.name = f.name AND l.content_id = f.content_id AND l.freed_run_id = f.status_changed_run_id)`

// openFreedLosses keeps the current records of machine ?1 that nobody
// acknowledged.
const openFreedLosses = `machine = ?1 AND loss_acknowledged_at_ns IS NULL AND ` + currentFreedLoss

const freedLossNames = `
	FROM freed_losses
	JOIN folders fo ON fo.id = freed_losses.folder_id
	JOIN volumes v ON v.id = fo.volume_id
	WHERE ` + openFreedLosses + `
	ORDER BY v.name, fo.path, freed_losses.name`

// FreedOnWord is an offloaded file that was freed by an offload which required
// a machine.
type FreedOnWord struct {
	Volume, Path               string
	Blake3                     []byte
	folderID, contentID, runID int64
}

// offloadRunsRequiring returns, as a JSON array, the offload runs whose required
// targets name target, or "" when there is none.
func (s *Store) offloadRunsRequiring(ctx context.Context, target string) (string, error) {
	runs, err := queryRows(ctx, s.db, `
		SELECT run_id FROM runs_audit WHERE transition = ? AND instr(' ' || note || ' ', ' ' || ? || ' ') > 0
	`, func(sc rowScanner) (id int64, err error) {
		err = sc.Scan(&id)
		return id, err
	}, TransitionOffloadRequire, target)
	if err != nil || len(runs) == 0 {
		return "", err
	}
	encoded, err := json.Marshal(runs)
	return string(encoded), err
}

// ListFilesFreedOn returns the offloaded files that were freed by an offload
// which required machine, ordered by volume and path.
func (s *Store) ListFilesFreedOn(ctx context.Context, machine string) ([]FreedOnWord, error) {
	runs, err := s.offloadRunsRequiring(ctx, machine)
	if err != nil || runs == "" {
		return nil, err
	}
	files, err := queryRows(ctx, s.db, `
		SELECT v.name, fo.path, f.name, c.blake3, f.folder_id, f.content_id, f.status_changed_run_id
		FROM files f
		JOIN folders fo ON fo.id = f.folder_id
		JOIN volumes v ON v.id = fo.volume_id
		JOIN contents c ON c.id = f.content_id
		WHERE f.status = 'offloaded' AND f.status_changed_run_id IN (SELECT value FROM json_each(?))
		ORDER BY v.name, fo.path, f.name
	`, func(sc rowScanner) (f FreedOnWord, err error) {
		var folder, name string
		err = sc.Scan(&f.Volume, &folder, &name, &f.Blake3, &f.folderID, &f.contentID, &f.runID)
		f.Path = path.Join(folder, name)
		return f, err
	}, runs)
	if err != nil {
		return nil, fmt.Errorf("list the files offloaded on the word of %q: %w", machine, err)
	}
	return files, nil
}

// FreedOnWordSince returns when the earliest offload ran that freed, on
// machine's word, a file of the volume which is still offloaded and has no loss
// on record there. It returns sql.ErrNoRows (IsNotFound) when there is none.
// The oldest offload is asked alone first: its files are most often still
// offloaded, and one of them ends the search.
func (s *Store) FreedOnWordSince(ctx context.Context, volumeID int64, machine string) (int64, error) {
	runs, err := s.offloadRunsRequiring(ctx, machine)
	if err != nil {
		return 0, err
	}
	if runs == "" {
		return 0, sql.ErrNoRows
	}
	var atNs sql.NullInt64
	err = s.db.QueryRowContext(ctx, `
		SELECT COALESCE((
			SELECT r.started_at_ns FROM runs r
			WHERE r.id = (SELECT id FROM runs WHERE volume_id = ?1 AND id IN (SELECT value FROM json_each(?2))
			              ORDER BY started_at_ns LIMIT 1)
			  AND EXISTS (SELECT 1 FROM files f CROSS JOIN folders fo ON fo.id = f.folder_id
			              WHERE f.status_changed_run_id = r.id AND f.status = 'offloaded' AND fo.volume_id = ?1
			                AND `+notLostThere+`)
		), (
			SELECT MIN(r.started_at_ns)
			FROM files f CROSS JOIN folders fo ON fo.id = f.folder_id CROSS JOIN runs r ON r.id = f.status_changed_run_id
			WHERE fo.volume_id = ?1 AND f.status = 'offloaded' AND +f.status_changed_run_id IN (SELECT value FROM json_each(?2))
			  AND `+notLostThere+`
		))
	`, volumeID, runs, machine).Scan(&atNs)
	if err != nil {
		return 0, fmt.Errorf("look for files of volume %d offloaded on the word of %q: %w", volumeID, machine, err)
	}
	if !atNs.Valid {
		return 0, sql.ErrNoRows
	}
	return atNs.Int64, nil
}

// RecordFreedLoss records that the verify run runID found machine no longer
// holding f, and latches the machine's alarm with detail unless an operator
// acknowledged the loss, in one transaction. A loss keeps the run that first
// found it once a finished pass has reported it. recorded is false when f is no
// longer offloaded as it was listed.
func (s *Store) RecordFreedLoss(ctx context.Context, machine string, f FreedOnWord, runID int64, detail string) (loss Loss, recorded bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Loss{}, false, fmt.Errorf("begin losing %s on %q: %w", f.Path, machine, err)
	}
	defer func() { _ = tx.Rollback() }()

	_, name := splitFilePath(f.Path)
	err = tx.QueryRowContext(ctx, `
		INSERT INTO freed_losses (machine, folder_id, name, content_id, freed_run_id, lost_run_id)
		SELECT ?, folder_id, name, content_id, status_changed_run_id, ? FROM files
		WHERE folder_id = ? AND name = ? AND content_id = ? AND status = 'offloaded' AND status_changed_run_id = ?
		ON CONFLICT (machine, folder_id, name, content_id) DO UPDATE SET
		    lost_run_id = CASE WHEN freed_run_id <> excluded.freed_run_id
		        OR loss_acknowledged_at_ns IS NULL AND NOT `+lossReported+`
		      THEN excluded.lost_run_id ELSE lost_run_id END,
		    loss_acknowledged_at_ns = CASE WHEN freed_run_id = excluded.freed_run_id THEN loss_acknowledged_at_ns END,
		    freed_run_id = excluded.freed_run_id
		RETURNING loss_acknowledged_at_ns IS NOT NULL
	`, machine, runID, f.folderID, name, f.contentID, f.runID).Scan(&loss.Acknowledged)
	if errors.Is(err, sql.ErrNoRows) {
		return Loss{}, false, nil
	}
	if err != nil {
		return Loss{}, false, fmt.Errorf("record loss of %s on %q: %w", f.Path, machine, err)
	}
	if !loss.Acknowledged {
		alarm := DestinationAlarm{Destination: machine, Kind: AlarmKindVerifyMismatch, Detail: detail, RaisedRunID: runID}
		if loss.Raised, err = raiseDestinationAlarmTx(ctx, tx, alarm); err != nil {
			return Loss{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Loss{}, false, fmt.Errorf("commit losing %s on %q: %w", f.Path, machine, err)
	}
	return loss, true, nil
}

// DescribeFreedLosses writes into the machine's alarm what describe says of its
// open losses: the first one and how many more there are.
func (s *Store) DescribeFreedLosses(ctx context.Context, machine string, describe func(volume, path string, more int) string) error {
	var volume, folder, name string
	var total int
	err := s.db.QueryRowContext(ctx, `SELECT v.name, fo.path, freed_losses.name, COUNT(*) OVER () `+freedLossNames+` LIMIT 1`, machine).
		Scan(&volume, &folder, &name, &total)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list the losses of %q: %w", machine, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE destination_alarms SET detail = ? WHERE destination = ?`,
		describe(volume, path.Join(folder, name), total-1), machine); err != nil {
		return fmt.Errorf("describe the alarm of %q: %w", machine, err)
	}
	return nil
}

// ForgetFreedLoss drops the record of f, which the pass of run runID found
// machine holding again, and ends the tombstones of f. A run that has ended
// does neither.
func (s *Store) ForgetFreedLoss(ctx context.Context, machine string, f FreedOnWord, runID int64) error {
	_, name := splitFilePath(f.Path)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin forgetting the loss of %s on %q: %w", f.Path, machine, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM freed_losses WHERE machine = ? AND folder_id = ? AND name = ? AND content_id = ? AND `+runNotEnded,
		machine, f.folderID, name, f.contentID, runID); err != nil {
		return fmt.Errorf("forget the loss of %s on %q: %w", f.Path, machine, err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE tombstones SET ended_run_id = ? WHERE ended_run_id IS NULL AND folder_id = ? AND name = ? AND content_id = ? AND `+runNotEnded,
		runID, f.folderID, name, f.contentID, runID); err != nil {
		return fmt.Errorf("end the tombstones of %s, which %q holds: %w", f.Path, machine, err)
	}
	return tx.Commit()
}

// ForgetPastFreedLosses drops the records of machine whose file is no longer
// offloaded as it was when lost. A run that has ended drops nothing.
func (s *Store) ForgetPastFreedLosses(ctx context.Context, machine string, runID int64) error {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM freed_losses WHERE machine = ? AND NOT `+currentFreedLoss+` AND `+runNotEnded,
		machine, runID); err != nil {
		return fmt.Errorf("forget the past losses of %q: %w", machine, err)
	}
	return nil
}

// acknowledgeFreedLossesTx marks every open loss of the machine acknowledged and
// returns them. unreported is set, and nothing changes, when no finished verify
// pass reported one of them.
func acknowledgeFreedLossesTx(ctx context.Context, tx *sql.Tx, machine string, atNs int64) (losses []AcknowledgedLoss, unreported bool, err error) {
	losses, err = queryRows(ctx, tx, `SELECT v.name, fo.path, freed_losses.name, `+lossReported+freedLossNames,
		func(sc rowScanner) (AcknowledgedLoss, error) {
			var volume, folder, name string
			var reported bool
			err := sc.Scan(&volume, &folder, &name, &reported)
			unreported = unreported || !reported
			return AcknowledgedLoss{Freed: &FreedName{Volume: volume, Path: path.Join(folder, name)}}, err
		}, machine)
	if err != nil || unreported {
		return nil, unreported, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE freed_losses SET loss_acknowledged_at_ns = ?2 WHERE `+openFreedLosses, machine, atNs); err != nil {
		return nil, false, fmt.Errorf("clear the alarm for the losses of %q: %w", machine, err)
	}
	return losses, false, nil
}
