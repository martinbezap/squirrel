package store

import (
	"context"
	"database/sql"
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

// PrepareSnapshotInstall writes the index snapshot at snapshot to path, a new
// file, and readies it to be the live index: the copy is brought up to
// SchemaVersion, the proof about every target is withdrawn in all volumes, and
// note is recorded as the run of a recovery, whose id it returns. The records,
// their checksums and the earlier runs stay. A push to a peer or a verify pass
// over a destination sets the times again.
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
	for _, statement := range withdrawProof {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return 0, fmt.Errorf("withdraw proof: %w", err)
		}
	}
	runID, err := recordAuditRunTx(ctx, tx, TransitionRecoverIndex, note)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit preparing the index: %w", err)
	}
	if err := leaveAsOneFile(ctx, db); err != nil {
		return 0, err
	}
	return runID, nil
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
	s, err := OpenWithOptions(path, OpenOptions{DisablePreMigrationBackup: true})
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
