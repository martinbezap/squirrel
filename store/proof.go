package store

import (
	"context"
	"fmt"
)

// withdrawProof clears the times that make records count: the offload gate and
// status take neither a durability component nor an upload record without one.
var withdrawProof = []string{
	`UPDATE destination_run_ids SET verified_at_ns = NULL`,
	`UPDATE remote_objects SET verified_at_ns = NULL`,
	`UPDATE remote_packs SET verified_at_ns = NULL`,
	`UPDATE remote_paths SET verified_at_ns = NULL`,
}

// WithdrawSnapshotProof withdraws, in the index snapshot at path, the proof
// about every target, in all volumes. The records, their checksums
// and the runs stay. A push to a peer or a verify pass over a destination
// sets the times again. The change applies whole or not at all, and is written
// into the file at path itself.
func WithdrawSnapshotProof(ctx context.Context, path string) error {
	if err := validateDBPath(path); err != nil {
		return err
	}
	db, err := openSQLite(path + "?_txlock=immediate")
	if err != nil {
		return err
	}
	defer db.Close()
	var mode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode = DELETE`).Scan(&mode); err != nil || mode != "delete" {
		return fmt.Errorf("set journal mode of %s to delete (is %q): %w", path, mode, err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin withdrawing proof: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, statement := range withdrawProof {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("withdraw proof: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit withdrawing proof: %w", err)
	}
	return nil
}
