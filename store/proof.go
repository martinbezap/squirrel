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

// withdrawAcknowledgements clears every acknowledgement of a loss: a copy can
// have come back and been lost again after the snapshot.
var withdrawAcknowledgements = []string{
	`UPDATE remote_objects SET loss_acknowledged_at_ns = NULL`,
	`UPDATE remote_packs SET loss_acknowledged_at_ns = NULL`,
}

// PrepareSnapshotInstall writes the index snapshot at snapshot to path, a new
// file, and readies it to be the live index: the proof about every target and
// every acknowledgement of a loss are withdrawn in all volumes, and note is
// recorded as the run of a recovery, whose id it returns. The records, their
// checksums, their losses and the earlier runs stay. A push to a peer or a
// verify pass over a destination sets the times again.
func PrepareSnapshotInstall(ctx context.Context, snapshot, path, note string) (int64, error) {
	if err := copySnapshot(ctx, snapshot, path); err != nil {
		return 0, err
	}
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
	runID, err := recordAuditRunTx(ctx, tx, TransitionRecoverIndex, note)
	if err != nil {
		return 0, err
	}
	if err := withdrawForInstall(ctx, tx, runID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit preparing the index: %w", err)
	}
	return runID, nil
}

// withdrawForInstall runs the statements the snapshot's schema version takes:
// one from before version 36 records no losses. Lost mirror rows take the
// recovery's run, so the next verify names them: such a copy too can have come
// back and been lost again.
func withdrawForInstall(ctx context.Context, tx *sql.Tx, runID int64) error {
	var recordsLosses bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pragma_table_info('remote_objects') WHERE name = 'loss_acknowledged_at_ns')`).Scan(&recordsLosses); err != nil {
		return fmt.Errorf("look for recorded losses: %w", err)
	}
	statements := withdrawProof
	if recordsLosses {
		statements = slices.Concat(withdrawProof, withdrawAcknowledgements)
		if _, err := tx.ExecContext(ctx, `UPDATE remote_paths SET lost_run_id = ? WHERE state = 'lost'`, runID); err != nil {
			return fmt.Errorf("put the recovery's run on lost mirror copies: %w", err)
		}
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("withdraw proof: %w", err)
		}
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
