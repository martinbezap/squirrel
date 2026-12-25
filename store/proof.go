package store

import (
	"context"
	"fmt"
	"path/filepath"
)

// withdrawProof clears the times that make records count: the offload gate and
// status take neither a durability component nor an upload record without one.
var withdrawProof = []string{
	`UPDATE destination_run_ids SET verified_at_ns = NULL`,
	`UPDATE remote_objects SET verified_at_ns = NULL`,
	`UPDATE remote_packs SET verified_at_ns = NULL`,
	`UPDATE remote_paths SET verified_at_ns = NULL`,
}

// WithdrawSnapshotProof writes the index snapshot at snapshot to path, a new
// file, and withdraws there the proof about every target, in all volumes. The
// records, their checksums and the runs stay. A push to a peer or a verify pass
// over a destination sets the times again.
func WithdrawSnapshotProof(ctx context.Context, snapshot, path string) error {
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
	db, err := openSQLite(path)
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
