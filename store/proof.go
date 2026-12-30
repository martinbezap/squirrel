package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
)

// withdrawProof clears the times that make records count: the offload gate and
// status take neither a durability component nor an upload record without one.
var withdrawProof = []string{
	`UPDATE destination_run_ids SET verified_at_ns = NULL`,
	`UPDATE remote_objects SET verified_at_ns = NULL`,
	`UPDATE remote_packs SET verified_at_ns = NULL`,
	`UPDATE remote_paths SET verified_at_ns = NULL`,
}

// reopenLosses puts the run of an index restore, which no verify pass reported, on
// every loss on record, drops its acknowledgement and ends every tombstone: a
// copy can have come back and been lost again after the snapshot.
var reopenLosses = []string{
	`UPDATE remote_objects SET lost_run_id = ?, loss_acknowledged_at_ns = NULL WHERE lost_run_id IS NOT NULL`,
	`UPDATE remote_packs SET lost_run_id = ?, loss_acknowledged_at_ns = NULL WHERE lost_run_id IS NOT NULL`,
	`UPDATE remote_paths SET lost_run_id = ? WHERE state = 'lost'`,
	`UPDATE freed_losses SET lost_run_id = ?, loss_acknowledged_at_ns = NULL`,
	`UPDATE tombstones SET ended_run_id = ? WHERE ended_run_id IS NULL`,
}

// forgetAgreements drops what this machine and its peers agreed on, and which paths
// were deleted: since the snapshot, an offload can have freed an agreed file, and a
// deleted one can have been put back.
var forgetAgreements = []string{
	`DELETE FROM agreed_files`,
	`DELETE FROM deleted_paths`,
}

// PrepareSnapshotInstall writes the index snapshot at snapshot to path, a new
// file, and readies it to be the live index: the copy is brought up to
// SchemaVersion, the proof about every target and every acknowledgement of a
// loss are withdrawn in all volumes, so is what was agreed with every peer, and note
// is recorded as the run of the index restore, whose id it returns. Every loss on
// record takes that run, so the next verify names it. The records, their checksums,
// their losses and the earlier runs stay. A push to a peer or a verify pass over a
// destination sets the times again.
func PrepareSnapshotInstall(ctx context.Context, snapshot, path, note string) (int64, error) {
	if err := copySnapshot(ctx, snapshot, path); err != nil {
		return 0, err
	}
	if err := UpgradeIndexCopy(path); err != nil {
		return 0, err
	}
	return withdrawProofOfCopy(ctx, path, note)
}

func withdrawProofOfCopy(ctx context.Context, path, note string) (int64, error) {
	db, err := openSQLite(path)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin preparing the index: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	runID, err := recordAuditRunTx(ctx, tx, TransitionRecoverIndex, "", note)
	if err != nil {
		return 0, err
	}
	for _, statement := range slices.Concat(withdrawProof, forgetAgreements) {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return 0, fmt.Errorf("withdraw proof and agreements: %w", err)
		}
	}
	for _, statement := range reopenLosses {
		if _, err := tx.ExecContext(ctx, statement, runID); err != nil {
			return 0, fmt.Errorf("reopen recorded losses: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit preparing the index: %w", err)
	}
	if err := leaveAsOneFile(ctx, db); err != nil {
		return 0, err
	}
	return runID, nil
}

// LeaveAsOneFile moves everything written to the index at path, which nothing
// else has open, into its main file. An index it can't read keeps all its files
// as they are.
func LeaveAsOneFile(path string) error {
	if _, err := PreflightCheckSnapshot(context.Background(), path); err != nil {
		return err
	}
	db, err := openSQLite(path)
	if err != nil {
		return err
	}
	defer db.Close()
	return leaveAsOneFile(context.Background(), db)
}

// leaveAsOneFile moves everything written to the copy into its main file, the
// only one that is installed. Closing a connection skips that without saying so
// while another one has the file open.
func leaveAsOneFile(ctx context.Context, db *sql.DB) error {
	var mode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode = DELETE`).Scan(&mode); err != nil {
		return fmt.Errorf("finish the index copy, which another program may have open: %w", err)
	}
	if mode != "delete" {
		return fmt.Errorf("finish the index copy, which another program may have open: its journal mode stays %q", mode)
	}
	return nil
}

// UpgradeIndexCopy brings the index at path, a copy nothing else has open, up
// to SchemaVersion in place.
func UpgradeIndexCopy(path string) error {
	s, err := openUnlocked(path, OpenOptions{DisablePreMigrationBackup: true})
	if err != nil {
		return fmt.Errorf("upgrade the index copy: %w", err)
	}
	if err := s.Close(); err != nil {
		return fmt.Errorf("close the upgraded index copy: %w", err)
	}
	return nil
}

// copySnapshot writes the index snapshot at snapshot to path, a new file.
func copySnapshot(ctx context.Context, snapshot, path string) error {
	if err := validateDBPath(path); err != nil {
		return err
	}
	source, err := openSQLite("file:" + filepath.ToSlash(snapshot) + "?mode=ro")
	if err != nil {
		return err
	}
	defer source.Close()
	if _, err := source.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return fmt.Errorf("copy snapshot %s: %w", snapshot, err)
	}
	return nil
}
