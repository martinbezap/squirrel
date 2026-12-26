package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// An object or pack record carries a loss while lost_run_id names the run that
// found its copy gone or changed. It ends when the copy is confirmed again.

// uploadTable is the table of one kind of upload record, and its column naming
// what was uploaded.
type uploadTable struct{ name, uploaded string }

var (
	objectRecords = uploadTable{name: "remote_objects", uploaded: "content_id"}
	packRecords   = uploadTable{name: "remote_packs", uploaded: "pack_id"}
)

// lossReported is true for a record whose loss a finished verify pass reported:
// a pass writes its audit entry after all its findings. ?1 is
// TransitionVerifyDestination.
const lossReported = `EXISTS (SELECT 1 FROM runs_audit a WHERE a.run_id = lost_run_id AND a.transition = ?1)`

// Loss says what recording a loss met. Neither field is set where no such
// record is left, or where the loss is one no finished verify pass reported.
type Loss struct {
	// Acknowledged is set when an operator acknowledged the loss.
	Acknowledged bool
	// Reported is set when a finished verify pass had reported the loss before,
	// which an acknowledged one was too.
	Reported bool
	// Raised is set when this call latched the alarm.
	Raised bool
}

// LoseRemoteObject records that the run of alarm found the destination's copy
// of an object gone or changed: it withdraws the verification and, unless an
// operator acknowledged the loss, latches alarm in the same transaction. The
// loss takes that run where it has none. A verify pass, byVerify, also puts its
// run on a loss no finished verify pass reported, since it is about to name it.
func (s *Store) LoseRemoteObject(ctx context.Context, contentID int64, alarm DestinationAlarm, byVerify bool) (Loss, error) {
	return s.loseUpload(ctx, objectRecords, contentID, alarm, byVerify)
}

// LoseRemotePack is LoseRemoteObject for a pack.
func (s *Store) LoseRemotePack(ctx context.Context, packID int64, alarm DestinationAlarm, byVerify bool) (Loss, error) {
	return s.loseUpload(ctx, packRecords, packID, alarm, byVerify)
}

func (s *Store) loseUpload(ctx context.Context, t uploadTable, id int64, alarm DestinationAlarm, byVerify bool) (loss Loss, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Loss{}, fmt.Errorf("begin losing %s %d: %w", t.name, id, err)
	}
	defer func() { _ = tx.Rollback() }()

	err = tx.QueryRowContext(ctx, `
		UPDATE `+t.name+` SET verified_at_ns = NULL,
		    lost_run_id = CASE WHEN lost_run_id IS NULL
		        OR ?5 AND loss_acknowledged_at_ns IS NULL AND NOT `+lossReported+`
		      THEN ?2 ELSE lost_run_id END
		WHERE `+t.uploaded+` = ?3 AND destination = ?4
		RETURNING loss_acknowledged_at_ns IS NOT NULL, `+lossReported+`
	`, TransitionVerifyDestination, alarm.RaisedRunID, id, alarm.Destination, byVerify).Scan(&loss.Acknowledged, &loss.Reported)
	if errors.Is(err, sql.ErrNoRows) {
		return Loss{}, nil
	}
	if err != nil {
		return Loss{}, fmt.Errorf("record loss of %s %d on %q: %w", t.name, id, alarm.Destination, err)
	}
	if !loss.Acknowledged {
		if loss.Raised, err = raiseDestinationAlarmTx(ctx, tx, alarm); err != nil {
			return Loss{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Loss{}, fmt.Errorf("commit losing %s %d: %w", t.name, id, err)
	}
	return loss, nil
}

// ForgetRemoteObjectLoss ends the loss of a record without a fingerprint whose
// file a verify pass found at its place again. listed is the record as the pass
// read it: a loss recorded since then stays.
func (s *Store) ForgetRemoteObjectLoss(ctx context.Context, listed RemoteObject) error {
	return s.forgetUploadLoss(ctx, objectRecords, listed.ContentID, listed.Destination, listed.LostRunID)
}

// ForgetRemotePackLoss is ForgetRemoteObjectLoss for a pack.
func (s *Store) ForgetRemotePackLoss(ctx context.Context, listed RemotePack) error {
	return s.forgetUploadLoss(ctx, packRecords, listed.PackID, listed.Destination, listed.LostRunID)
}

func (s *Store) forgetUploadLoss(ctx context.Context, t uploadTable, id int64, destination string, listedLoss sql.NullInt64) error {
	if _, err := s.db.ExecContext(ctx, `
		UPDATE `+t.name+` SET lost_run_id = NULL, loss_acknowledged_at_ns = NULL
		WHERE `+t.uploaded+` = ? AND destination = ? AND lost_run_id IS ?
	`, id, destination, listedLoss); err != nil {
		return fmt.Errorf("forget loss of %s %d on %q: %w", t.name, id, destination, err)
	}
	return nil
}

// markUploadVerified stamps a record and ends its loss. It leaves a record
// whose loss changed since it was listed, and one that lost a proof it held
// then.
func (s *Store) markUploadVerified(ctx context.Context, t uploadTable, id int64, destination string, atNs int64, listedProof, listedLoss sql.NullInt64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE `+t.name+` SET verified_at_ns = ?, lost_run_id = NULL, loss_acknowledged_at_ns = NULL
		WHERE `+t.uploaded+` = ? AND destination = ? AND (NOT ? OR verified_at_ns IS NOT NULL) AND lost_run_id IS ?
	`, atNs, id, destination, listedProof.Valid, listedLoss)
	if err != nil {
		return false, fmt.Errorf("mark %s %d on %q verified: %w", t.name, id, destination, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark %s %d on %q verified: %w", t.name, id, destination, err)
	}
	return n > 0, nil
}

// ErrUnreportedLoss refuses an acknowledgement while the destination records a
// loss that no finished verify pass reported.
var ErrUnreportedLoss = errors.New("the destination lost more since the last finished verify")

// AcknowledgedLoss names an object, by its content hash, or a pack, by its
// key, whose loss an operator acknowledged.
type AcknowledgedLoss struct {
	Pack bool
	Hash []byte
}

// openLoss is true for a record with a loss nobody acknowledged.
const openLoss = `lost_run_id IS NOT NULL AND loss_acknowledged_at_ns IS NULL`

// openLosses lists the open losses of destination ?2, each with whether it was
// reported.
const openLosses = `
	SELECT 0 AS pack, c.blake3 AS hash, ` + lossReported + `
	FROM remote_objects JOIN contents c ON c.id = content_id
	WHERE destination = ?2 AND ` + openLoss + `
	UNION ALL
	SELECT 1, p.pack_key, ` + lossReported + `
	FROM remote_packs JOIN packs p ON p.id = pack_id
	WHERE destination = ?2 AND ` + openLoss + `
	ORDER BY pack, hash`

// acknowledgeLossesTx marks every open loss of the destination acknowledged and
// returns them. It refuses with ErrUnreportedLoss, changing nothing, while one
// of them was not reported.
func acknowledgeLossesTx(ctx context.Context, tx *sql.Tx, destination string) ([]AcknowledgedLoss, error) {
	unreported := false
	losses, err := queryRows(ctx, tx, openLosses, func(sc rowScanner) (l AcknowledgedLoss, err error) {
		var reported bool
		err = sc.Scan(&l.Pack, &l.Hash, &reported)
		unreported = unreported || !reported
		return l, err
	}, TransitionVerifyDestination, destination)
	if err != nil {
		return nil, fmt.Errorf("list the losses of %q: %w", destination, err)
	}
	if unreported {
		return nil, ErrUnreportedLoss
	}
	atNs := NowNs()
	for _, t := range []uploadTable{objectRecords, packRecords} {
		if _, err := tx.ExecContext(ctx, `
			UPDATE `+t.name+` SET loss_acknowledged_at_ns = ?
			WHERE destination = ? AND `+openLoss+`
		`, atNs, destination); err != nil {
			return nil, fmt.Errorf("acknowledge the losses of %q: %w", destination, err)
		}
	}
	return losses, nil
}
