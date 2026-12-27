package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// An object or pack record carries a loss while lost_run_id names the run that
// found its copy gone or changed. It ends when the copy is confirmed again.

// UploadKind is what an upload record names: a loose object, by its content, or
// a pack.
type UploadKind struct{ table, uploaded string }

var (
	ObjectUpload = UploadKind{table: "remote_objects", uploaded: "content_id"}
	PackUpload   = UploadKind{table: "remote_packs", uploaded: "pack_id"}
)

// ListedUpload is an upload record as a verify pass listed it.
type ListedUpload struct {
	Kind         UploadKind
	ID           int64
	Destination  string
	VerifiedAtNs sql.NullInt64
	LostRunID    sql.NullInt64
}

// lossReported is true for a record whose loss a finished verify pass reported:
// a pass writes its audit entry after all its findings.
const lossReported = `EXISTS (SELECT 1 FROM runs_audit a WHERE a.run_id = lost_run_id AND a.transition = '` + TransitionVerifyDestination + `')`

// Loss says what recording a loss met. Neither field is set where no such
// record is left.
type Loss struct {
	// Acknowledged is set when an operator acknowledged the loss.
	Acknowledged bool
	// Raised is set when this call latched the alarm.
	Raised bool
}

// LoseUpload records that the run of alarm found the destination's copy of an
// object or pack gone or changed: it withdraws the verification and, unless an
// operator acknowledged the loss, latches alarm in the same transaction. The
// loss takes that run where it has none. A verify pass, byVerify, also puts its
// run on a loss no finished verify pass reported, since it is about to name it.
func (s *Store) LoseUpload(ctx context.Context, kind UploadKind, id int64, alarm DestinationAlarm, byVerify bool) (loss Loss, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Loss{}, fmt.Errorf("begin losing %s %d: %w", kind.table, id, err)
	}
	defer func() { _ = tx.Rollback() }()

	err = tx.QueryRowContext(ctx, `
		UPDATE `+kind.table+` SET verified_at_ns = NULL,
		    lost_run_id = CASE WHEN lost_run_id IS NULL
		        OR ?4 AND loss_acknowledged_at_ns IS NULL AND NOT `+lossReported+`
		      THEN ?1 ELSE lost_run_id END
		WHERE `+kind.uploaded+` = ?2 AND destination = ?3
		RETURNING loss_acknowledged_at_ns IS NOT NULL
	`, alarm.RaisedRunID, id, alarm.Destination, byVerify).Scan(&loss.Acknowledged)
	if errors.Is(err, sql.ErrNoRows) {
		return Loss{}, nil
	}
	if err != nil {
		return Loss{}, fmt.Errorf("record loss of %s %d on %q: %w", kind.table, id, alarm.Destination, err)
	}
	if !loss.Acknowledged {
		if loss.Raised, err = raiseDestinationAlarmTx(ctx, tx, alarm); err != nil {
			return Loss{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Loss{}, fmt.Errorf("commit losing %s %d: %w", kind.table, id, err)
	}
	return loss, nil
}

// MarkUploadVerified stamps verified_at_ns after a verification pass re-read
// the checksum and found it equal to the recorded one, which ends a loss. listed
// is the record as the pass read it: one that held a proof is stamped only while
// it still holds one, and a loss recorded since stays, so a proof withdrawn
// meanwhile stays withdrawn. runID is the pass's run, which stamps nothing once
// it has ended. stamped reports whether it did.
func (s *Store) MarkUploadVerified(ctx context.Context, listed ListedUpload, atNs, runID int64) (stamped bool, err error) {
	kind := listed.Kind
	res, err := s.db.ExecContext(ctx, `
		UPDATE `+kind.table+` SET verified_at_ns = ?, lost_run_id = NULL, loss_acknowledged_at_ns = NULL
		WHERE `+kind.uploaded+` = ? AND destination = ? AND (NOT ? OR verified_at_ns IS NOT NULL) AND lost_run_id IS ? AND `+runNotEnded,
		atNs, listed.ID, listed.Destination, listed.VerifiedAtNs.Valid, listed.LostRunID, runID)
	if err != nil {
		return false, fmt.Errorf("mark %s %d on %q verified: %w", kind.table, listed.ID, listed.Destination, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark %s %d on %q verified: %w", kind.table, listed.ID, listed.Destination, err)
	}
	return n > 0, nil
}

// ErrUnreportedLoss refuses an acknowledgement while the destination records a
// loss that no finished verify pass reported.
var ErrUnreportedLoss = errors.New("the destination lost more since the last finished verify")

// AcknowledgedLoss names what an operator acknowledged the loss of: an object,
// by its content hash, a pack, by its key, a mirror Copy, or a file Freed on a
// machine's word.
type AcknowledgedLoss struct {
	Pack  bool
	Hash  []byte
	Copy  *StoredRemotePath
	Freed *FreedName
}

// FreedName is the volume and volume-relative path of a freed file.
type FreedName struct{ Volume, Path string }

// openLoss is true for a record with a loss nobody acknowledged.
const openLoss = `lost_run_id IS NOT NULL AND loss_acknowledged_at_ns IS NULL`

// openLosses lists the open losses of destination ?1, each with whether it was
// reported.
const openLosses = `
	SELECT 0 AS pack, c.blake3 AS hash, ` + lossReported + `
	FROM remote_objects JOIN contents c ON c.id = content_id
	WHERE destination = ?1 AND ` + openLoss + `
	UNION ALL
	SELECT 1, p.pack_key, ` + lossReported + `
	FROM remote_packs JOIN packs p ON p.id = pack_id
	WHERE destination = ?1 AND ` + openLoss + `
	ORDER BY pack, hash`

// acknowledgeLossesTx marks every open loss of the destination acknowledged and
// returns them, with the lost mirror copies no earlier clear covered. It refuses
// with ErrUnreportedLoss, changing nothing, while one of them, or a lost mirror
// row nothing else replaces, was not reported.
func acknowledgeLossesTx(ctx context.Context, tx *sql.Tx, destination string) ([]AcknowledgedLoss, error) {
	unreported := false
	losses, err := queryRows(ctx, tx, openLosses, func(sc rowScanner) (l AcknowledgedLoss, err error) {
		var reported bool
		err = sc.Scan(&l.Pack, &l.Hash, &reported)
		unreported = unreported || !reported
		return l, err
	}, destination)
	if err != nil {
		return nil, fmt.Errorf("list the losses of %q: %w", destination, err)
	}
	var unshown bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM remote_paths rp WHERE `+unshownLostFilter+`)`, destination).Scan(&unshown); err != nil {
		return nil, fmt.Errorf("look up the lost mirror copies of %q: %w", destination, err)
	}
	if unreported || unshown {
		return nil, ErrUnreportedLoss
	}
	atNs := NowNs()
	freed, unreportedFreed, err := acknowledgeFreedLossesTx(ctx, tx, destination, atNs)
	if err != nil {
		return nil, err
	}
	if unreportedFreed {
		return nil, ErrUnreportedLoss
	}
	copies, err := queryStoredRemotePaths(ctx, tx, uncoveredLostFilter, destination)
	if err != nil {
		return nil, fmt.Errorf("list the lost mirror copies of %q: %w", destination, err)
	}
	for i := range copies {
		losses = append(losses, AcknowledgedLoss{Copy: &copies[i]})
	}
	losses = append(losses, freed...)
	for _, kind := range []UploadKind{ObjectUpload, PackUpload} {
		if _, err := tx.ExecContext(ctx, `
			UPDATE `+kind.table+` SET loss_acknowledged_at_ns = ?
			WHERE destination = ? AND `+openLoss+`
		`, atNs, destination); err != nil {
			return nil, fmt.Errorf("acknowledge the losses of %q: %w", destination, err)
		}
	}
	return losses, nil
}

// onlyLost lists the contents of ?1 whose every record, on any destination, is
// an acknowledged object or pack or a lost mirror copy.
const onlyLost = `
	WITH named AS MATERIALIZED (SELECT DISTINCT value AS content_id FROM json_each(?1))
	SELECT content_id FROM (
		SELECT o.content_id, o.loss_acknowledged_at_ns IS NOT NULL AS gone FROM named
		CROSS JOIN remote_objects o ON o.content_id = named.content_id
		UNION ALL
		SELECT pm.content_id, rp.loss_acknowledged_at_ns IS NOT NULL FROM named
		CROSS JOIN pack_members pm ON pm.content_id = named.content_id
		JOIN remote_packs rp ON rp.pack_id = pm.pack_id
		UNION ALL
		SELECT p.content_id, p.state = 'lost' FROM named
		CROSS JOIN remote_paths p ON p.content_id = named.content_id
	) GROUP BY content_id HAVING MIN(gone)`

// openMirrorLosses lists the contents destination ?1 lost mirror copies of that
// no acknowledgement covers.
const openMirrorLosses = `
	SELECT rp.content_id FROM remote_paths rp WHERE ` + unshownLostFilter + `
	UNION SELECT rp.content_id FROM remote_paths rp WHERE ` + uncoveredLostFilter

// ContentsAcceptedLost returns which of contentIDs an operator accepted the loss
// of: each has records, and every one of them, on any destination, is a loss the
// operator acknowledged.
func (s *Store) ContentsAcceptedLost(ctx context.Context, contentIDs []int64) (map[int64]bool, error) {
	ids, err := json.Marshal(contentIDs)
	if err != nil {
		return nil, fmt.Errorf("encode content ids: %w", err)
	}
	gone, err := queryRows(ctx, s.db, onlyLost, scanID, string(ids))
	if err != nil || len(gone) == 0 {
		return nil, err
	}
	accepted := make(map[int64]bool, len(gone))
	for _, id := range gone {
		accepted[id] = true
	}
	mirrors, err := queryRows(ctx, s.db, `SELECT DISTINCT destination FROM remote_paths WHERE state = 'lost'`,
		func(sc rowScanner) (name string, err error) { err = sc.Scan(&name); return name, err })
	if err != nil {
		return nil, fmt.Errorf("list the mirrors with a loss: %w", err)
	}
	for _, destination := range mirrors {
		open, err := queryRows(ctx, s.db, openMirrorLosses, scanID, destination)
		if err != nil {
			return nil, fmt.Errorf("look up the open losses of %q: %w", destination, err)
		}
		for _, id := range open {
			delete(accepted, id)
		}
	}
	return accepted, nil
}
