package store

import (
	"context"
	"database/sql"
	"fmt"
)

// AlarmKindVerifyMismatch is the destination_alarms.kind for a standing
// alarm raised when `squirrel verify` finds a recorded object, pack or
// mirror copy gone or changed, or a key lacking (#157, F30), and when a push
// finds a copy lost that it can't write again. It is
// the only alarm kind today; the column is free text so a future standing
// condition can share the table without a migration.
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

// withdrawnUploads is true while an object or pack recorded on the
// destination ?1 has a fingerprint and no standing verification.
const withdrawnUploads = `(
	EXISTS (SELECT 1 FROM remote_objects WHERE destination = ?1 AND checksum IS NOT NULL AND verified_at_ns IS NULL)
	OR EXISTS (SELECT 1 FROM remote_packs WHERE destination = ?1 AND checksum IS NOT NULL AND verified_at_ns IS NULL))`

// HasWithdrawnUploads reports whether an object or pack recorded on the
// destination has a fingerprint and no standing verification.
func (s *Store) HasWithdrawnUploads(ctx context.Context, destination string) (bool, error) {
	var has bool
	err := s.db.QueryRowContext(ctx, `SELECT `+withdrawnUploads, destination).Scan(&has)
	if err != nil {
		return false, fmt.Errorf("look up withdrawn uploads on %q: %w", destination, err)
	}
	return has, nil
}

// ClearDestinationAlarm clears the active alarm on destination, if any,
// and appends an 'alarm-clear' runs_audit entry against auditRunID.
// operator is "" for an automatic clear by a clean verify pass (the
// clearing run is that pass) and the operator name for an explicit ack
// (the clearing run is the one that raised the alarm). An automatic clear
// leaves the alarm while HasWithdrawnUploads, judged in the statement that
// clears. Returns whether it cleared an alarm. Deleting the latch loses no
// history: the raise and this clear both survive in runs_audit, and every
// verify run that touched the destination survives in runs.
func (s *Store) ClearDestinationAlarm(ctx context.Context, destination string, auditRunID int64, operator string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin clear alarm %q: %w", destination, err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`DELETE FROM destination_alarms WHERE destination = ?1 AND (?2 <> '' OR NOT `+withdrawnUploads+`)`,
		destination, operator)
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
	if err := appendRunAuditTx(ctx, tx, RunAuditEntry{
		RunID: auditRunID, Transition: TransitionAlarmClear, Operator: operator,
		Note: "destination=" + destination,
	}, NowNs()); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit clear alarm %q: %w", destination, err)
	}
	return true, nil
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
