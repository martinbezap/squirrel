package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// AlarmKindVerifyMismatch is the destination_alarms.kind for a standing
// alarm raised when `squirrel verify` finds a recorded object, pack or
// mirror copy gone or changed, or a key lacking (#157, F30), and when a push
// finds a copy lost that it can't write again. The column is free text, so a
// standing condition of another kind shares the table without a migration.
const AlarmKindVerifyMismatch = "verify-mismatch"

// AlarmKindVerifyMismatchBeforeReset marks a verify-mismatch alarm that was
// standing when its destination was reset. The records of what it found are
// gone, so only an operator's acknowledgement clears it.
const AlarmKindVerifyMismatchBeforeReset = "verify-mismatch-before-reset"

// DestinationAlarm is one row of the destination_alarms latch: an abnormal
// condition on a destination that persists ("latches") until a subsequent
// clean check auto-clears it or an operator acks it. It is derived standing
// state — the permanent forensic record of every raise and clear lives in
// the runs and runs_audit tables — so the live latch can be cleared in
// place without losing history. RaisedRunID references the verify or sync
// run that first detected the condition; RaisedAtNs is when that first
// detection landed (stable across repeated detections, so the surface can
// show "in alarm since").
type DestinationAlarm struct {
	Destination string
	Kind        string
	Detail      string
	RaisedRunID int64
	RaisedAtNs  int64
}

// RaiseDestinationAlarm latches an alarm on destination when none is
// already active and reports whether this call actually created the latch
// (raised == true). The raise is idempotent: an existing alarm keeps its
// original raised-at timestamp and run so a repeated detection does not
// reset "in alarm since" or append a duplicate audit row, and raised comes
// back false. An 'alarm-raise' runs_audit entry is written against
// raisedRunID (in the same transaction as the latch insert) only on the
// creating call, keeping the append-only trail to one row per alarm episode.
//
// raised is derived from the INSERT's RowsAffected inside the same atomic
// ON CONFLICT DO NOTHING statement, so it is race-free: concurrent verify
// runs contend on the destination PRIMARY KEY and exactly one sees
// RowsAffected == 1. Callers must key their "newly raised" UX off this
// return, never off a separate pre-read.
func (s *Store) RaiseDestinationAlarm(ctx context.Context, destination, kind, detail string, raisedRunID int64) (raised bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin raise alarm %q: %w", destination, err)
	}
	defer func() { _ = tx.Rollback() }()

	raised, err = raiseDestinationAlarmTx(ctx, tx, DestinationAlarm{
		Destination: destination, Kind: kind, Detail: detail, RaisedRunID: raisedRunID,
	})
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit raise alarm %q: %w", destination, err)
	}
	return raised, nil
}

// raiseDestinationAlarmTx is RaiseDestinationAlarm within tx. It stamps the
// raise itself and leaves a's RaisedAtNs unread.
func raiseDestinationAlarmTx(ctx context.Context, tx *sql.Tx, a DestinationAlarm) (bool, error) {
	atNs := NowNs()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO destination_alarms (destination, kind, detail, raised_run_id, raised_at_ns)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(destination) DO NOTHING
	`, a.Destination, a.Kind, a.Detail, a.RaisedRunID, atNs)
	if err != nil {
		return false, fmt.Errorf("raise alarm %q: %w", a.Destination, err)
	}
	inserted, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("raise alarm %q rows affected: %w", a.Destination, err)
	}
	if inserted == 0 {
		return false, nil
	}
	note := fmt.Sprintf("destination=%s %s", a.Destination, a.Detail)
	if err := appendRunAuditTx(ctx, tx,
		RunAuditEntry{RunID: a.RaisedRunID, Transition: TransitionAlarmRaise, Note: note}, atNs); err != nil {
		return false, err
	}
	return true, nil
}

// unprovenUpload is true for a record that keeps its destination in alarm: one
// without an acknowledgement that is lost, or has a fingerprint and no standing
// verification.
const unprovenUpload = `loss_acknowledged_at_ns IS NULL AND (lost_run_id IS NOT NULL OR checksum IS NOT NULL AND verified_at_ns IS NULL)`

// withdrawnUploads is true while an object or pack recorded on the
// destination ?1 is an unprovenUpload.
const withdrawnUploads = `(
	EXISTS (SELECT 1 FROM remote_objects WHERE destination = ?1 AND ` + unprovenUpload + `)
	OR EXISTS (SELECT 1 FROM remote_packs WHERE destination = ?1 AND ` + unprovenUpload + `))`

// HasWithdrawnUploads reports whether an object or pack recorded on the
// destination is an unprovenUpload: lost, or fingerprinted and unverified, with
// no acknowledgement.
func (s *Store) HasWithdrawnUploads(ctx context.Context, destination string) (bool, error) {
	var has bool
	err := s.db.QueryRowContext(ctx, `SELECT `+withdrawnUploads, destination).Scan(&has)
	if err != nil {
		return false, fmt.Errorf("look up withdrawn uploads on %q: %w", destination, err)
	}
	return has, nil
}

// ClearDestinationAlarm clears the active alarm on destination after a clean
// verify pass, runID, and appends an 'alarm-clear' runs_audit entry against it.
// It leaves the alarm of before a reset, that of lost files, and the alarm while
// HasWithdrawnUploads, while no finished verify reported a lost mirror copy, or
// while a machine of that name has an unacknowledged loss of a freed file, each
// judged in the statement that clears. Returns whether it cleared an alarm.
// Deleting the latch loses no history: the raise and this clear both survive in
// runs_audit, and every verify run that touched the destination survives in
// runs.
func (s *Store) ClearDestinationAlarm(ctx context.Context, destination string, runID int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin clear alarm %q: %w", destination, err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`DELETE FROM destination_alarms WHERE destination = ?1 AND kind NOT IN (?2, ?3) AND NOT `+withdrawnUploads+`
		AND NOT EXISTS (SELECT 1 FROM remote_paths rp WHERE `+unshownLostFilter+`)
		AND NOT EXISTS (SELECT 1 FROM freed_losses WHERE `+openFreedLosses+`)`,
		destination, AlarmKindVerifyMismatchBeforeReset, AlarmKindFilesLost)
	if err != nil {
		return false, fmt.Errorf("clear alarm %q: %w", destination, err)
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("clear alarm %q rows affected: %w", destination, err)
	}
	if deleted == 0 {
		return false, tx.Commit()
	}
	if err := appendAlarmClearTx(ctx, tx, destination, runID, ""); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit clear alarm %q: %w", destination, err)
	}
	return true, nil
}

// ErrAlarmStands refuses to end with tombstones an alarm that is about more
// than the losses of tombstoned files.
var ErrAlarmStands = errors.New("tombstones don't answer the alarm")

// AcknowledgeDestinationAlarm clears the active alarm on destination for
// operator and acknowledges its open losses, which it returns, in one
// transaction. The 'alarm-clear' runs_audit entry goes against the run that
// raised the alarm, or against tombstoneRun, the run whose tombstones end the
// alarm, when that isn't zero. Tombstones end it only where it is about open
// losses of tombstoned files and nothing else, and ErrAlarmStands refuses
// otherwise. It returns sql.ErrNoRows (IsNotFound) when the destination is not
// in alarm, and ErrUnreportedLoss, which goes before ErrAlarmStands, while one
// of its losses was reported by no finished verify pass. A refusal changes
// nothing.
func (s *Store) AcknowledgeDestinationAlarm(ctx context.Context, destination, operator string, tombstoneRun int64) ([]AcknowledgedLoss, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin clearing alarm %q: %w", destination, err)
	}
	defer func() { _ = tx.Rollback() }()

	var stands error
	if tombstoneRun != 0 {
		var answered bool
		if err := tx.QueryRowContext(ctx, tombstonesAnswerAlarm, destination, "destination="+destination+" ").Scan(&answered); err != nil || !answered {
			stands = cmp.Or(err, ErrAlarmStands)
		}
	}
	var raisedRunID int64
	if err := tx.QueryRowContext(ctx,
		`DELETE FROM destination_alarms WHERE destination = ? RETURNING raised_run_id`, destination).Scan(&raisedRunID); err != nil {
		return nil, fmt.Errorf("clear alarm %q: %w", destination, err)
	}
	losses, err := acknowledgeLossesTx(ctx, tx, destination)
	if err = cmp.Or(err, stands); err != nil {
		return nil, err
	}
	if err := appendAlarmClearTx(ctx, tx, destination, cmp.Or(tombstoneRun, raisedRunID), operator); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit clearing alarm %q: %w", destination, err)
	}
	return losses, nil
}

func appendAlarmClearTx(ctx context.Context, tx *sql.Tx, destination string, runID int64, operator string) error {
	return appendRunAuditTx(ctx, tx, RunAuditEntry{
		RunID: runID, Transition: TransitionAlarmClear, Operator: operator,
		Note: "destination=" + destination,
	}, NowNs())
}

// GetDestinationAlarm returns the active alarm on destination, or
// sql.ErrNoRows (IsNotFound) when the destination is not in alarm.
func (s *Store) GetDestinationAlarm(ctx context.Context, destination string) (DestinationAlarm, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT destination, kind, detail, raised_run_id, raised_at_ns
		 FROM destination_alarms WHERE destination = ?`, destination)
	return scanDestinationAlarm(row.Scan)
}

// ListDestinationAlarms returns every active alarm, destination-sorted so
// the listing is deterministic. An empty slice means nothing is in alarm.
func (s *Store) ListDestinationAlarms(ctx context.Context) ([]DestinationAlarm, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT destination, kind, detail, raised_run_id, raised_at_ns
		 FROM destination_alarms ORDER BY destination`)
	if err != nil {
		return nil, fmt.Errorf("list destination alarms: %w", err)
	}
	defer rows.Close()
	var out []DestinationAlarm
	for rows.Next() {
		a, err := scanDestinationAlarm(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func scanDestinationAlarm(scan func(...any) error) (DestinationAlarm, error) {
	var a DestinationAlarm
	err := scan(&a.Destination, &a.Kind, &a.Detail, &a.RaisedRunID, &a.RaisedAtNs)
	if err != nil {
		return DestinationAlarm{}, err
	}
	return a, nil
}
