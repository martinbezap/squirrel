package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// newDBCmd returns the `squirrel db` parent command. Most subcommands are
// the SQLite-side hygiene primitives that issue #65 wanted shipped as a
// coherent cluster: online backup via VACUUM INTO, integrity check via
// PRAGMA integrity_check, and snapshot-restore for rolling back to a
// known-good copy. `schema` joins them as an inspection primitive — it
// prints the live database's DDL. The migration runner inside
// store.OpenWithOptions also calls Backup automatically before any
// schema-advancing migration; this command group is for the
// operator-facing surface.
func newDBCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "db",
		Short: "SQLite index hygiene: backup, integrity check, restore",
	}
	cmd.AddCommand(newDBBackupCmd())
	cmd.AddCommand(newDBCheckCmd())
	cmd.AddCommand(newDBRestoreCmd())
	cmd.AddCommand(newDBSchemaCmd())
	return cmd
}

func newDBBackupCmd() *cobra.Command {
	var (
		to   string
		keep int
	)
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Write a consistent online snapshot of the index database",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDBBackup(cmd, to, keep)
		},
	}
	cmd.Flags().StringVar(&to, "to", "", "snapshot destination path (default: ~/.squirrel/backups/index-<ISO8601>.db)")
	cmd.Flags().IntVar(&keep, "keep", 0, "after writing, rotate the backups directory to keep at most N snapshots (0 means no rotation)")
	return cmd
}

func newDBCheckCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Run PRAGMA integrity_check on the index database",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDBCheck(cmd)
		},
	}
	return cmd
}

func newDBRestoreCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "restore <snapshot>",
		Short: "Replace the live index database with a previously taken snapshot",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadRestoreConfig(cmd)
			if err != nil {
				return err
			}
			lock, err := lockLiveIndex(cmd, cfg)
			if err != nil {
				return err
			}
			defer func() { _ = lock.Close() }()
			written, err := runDBRestore(cmd, cfg, args[0], force, "snapshot="+filepath.Base(args[0]))
			if err != nil {
				return err
			}
			printAfterInstall(cmd.OutOrStdout(), cfg, written)
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "skip the running-agent check; required when another process legitimately holds the DB open (an offload or another command that holds the index still refuses the restore: wait for it, or end its process)")
	return cmd
}

// lockLiveIndex holds the live index alone, for a command that installs another.
func lockLiveIndex(cmd *cobra.Command, cfg *config.Config) (io.Closer, error) {
	path, err := resolveDBPath(cmd, cfg)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}
	return store.LockIndex(path)
}

// loadRestoreConfig is tryLoadConfig for `db restore`, a repair command: with
// --db naming the index it goes on without a config it can't read, and says so.
func loadRestoreConfig(cmd *cobra.Command) (*config.Config, error) {
	cfg, loadErr := tryLoadConfig(cmd)
	if loadErr == nil {
		return cfg, nil
	}
	index, err := cmd.Flags().GetString("db")
	if err != nil {
		return nil, err
	}
	if index == "" {
		return nil, fmt.Errorf("%w (to restore without this config, name the index with --db)", loadErr)
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "warning: the config was not read: %v\n", loadErr)
	return nil, nil
}

func runDBBackup(cmd *cobra.Command, to string, keep int) error {
	cfg, err := tryLoadConfig(cmd)
	if err != nil {
		return err
	}
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()

	dst := to
	if dst == "" {
		// Millisecond precision so back-to-back snapshots (CLI scripts,
		// tests) get distinct filenames without an extra retry loop.
		dst = filepath.Join(defaultBackupsDir(s.Path()), fmt.Sprintf("index-%s.db", time.Now().UTC().Format("20060102T150405.000Z")))
	}
	if err := s.Backup(cmd.Context(), dst); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "wrote snapshot %s\n", dst)
	if keep > 0 {
		removed, err := rotateBackups(filepath.Dir(dst), keep)
		if err != nil {
			return fmt.Errorf("rotate backups: %w", err)
		}
		for _, r := range removed {
			fmt.Fprintf(cmd.OutOrStdout(), "removed older snapshot %s\n", r)
		}
	}
	return nil
}

func runDBCheck(cmd *cobra.Command) error {
	cfg, err := tryLoadConfig(cmd)
	if err != nil {
		return err
	}
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()

	rows, err := s.IntegrityCheck(cmd.Context())
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if store.IsIntegrityClean(rows) {
		fmt.Fprintln(out, "ok")
		return nil
	}
	for _, line := range rows {
		fmt.Fprintln(out, line)
	}
	return fmt.Errorf("integrity_check reported %d issue(s); restore from a backup or run SQLite's RECOVER", len(rows))
}

// runDBRestore makes a copy of the snapshot the live index, with its proof
// withdrawn and note recorded as the run of the install. The snapshot file stays
// as it is, and so does the live index on error. It returns the index version the
// snapshot was written at.
func runDBRestore(cmd *cobra.Command, cfg *config.Config, snapshotPath string, force bool, note string) (int, error) {
	livePath, err := resolveDBPath(cmd, cfg)
	if err != nil {
		return 0, err
	}
	snapshotAbs, err := filepath.Abs(snapshotPath)
	if err != nil {
		return 0, fmt.Errorf("resolve snapshot path: %w", err)
	}
	liveAbs, err := filepath.Abs(livePath)
	if err != nil {
		return 0, fmt.Errorf("resolve live db path: %w", err)
	}
	if snapshotAbs == liveAbs {
		return 0, fmt.Errorf("snapshot path equals live db path; refusing")
	}
	staged, runID, written, err := stageSnapshot(cmd.Context(), snapshotAbs, liveAbs, note)
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.Remove(staged) }()

	if !force {
		// Try to open the live DB exclusively to detect a running
		// agent / concurrent CLI. Skipped under --force so a stuck
		// lockfile (or a deliberately overridden constraint) can
		// be worked around. We split lock-contention from other
		// errors (corruption, permission, invalid DB) so the
		// "in use" hint isn't slapped on diagnostics it doesn't fit.
		err := store.ProbeLiveDBExclusive(cmd.Context(), liveAbs)
		if errors.Is(err, store.ErrLiveDBInUse) {
			return 0, fmt.Errorf("%w (pass --force to skip this check after confirming nothing else holds the DB open)", err)
		}
		if err != nil {
			return 0, fmt.Errorf("probe live db: %w", err)
		}
	}

	preRestore, err := preserveLiveDB(liveAbs)
	if err != nil {
		return 0, err
	}

	// The staged copy is beside the live DB, so the rename is atomic.
	// preserveLiveDB has already moved the live DB and its sidecars aside,
	// so no stale -wal can attach to the incoming snapshot.
	// On failure, move the preserved DB back so the command doesn't strand
	// the install with a missing live DB.
	if err := os.Rename(staged, liveAbs); err != nil {
		if preRestore != "" {
			rollbackLiveDB(preRestore, liveAbs)
		}
		return 0, fmt.Errorf("replace live DB with snapshot: %w", err)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "restored %s from %s\n", liveAbs, snapshotAbs)
	if preRestore != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "preserved prior live DB at %s\n", preRestore)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "recorded the installed index as run %d\n", runID)
	return written, nil
}

// stageSnapshot checks that this binary can install the snapshot and prepares a
// new file beside liveAbs to take its place. It returns that file, the id of the
// run that records note there, and the version the snapshot was written at.
func stageSnapshot(ctx context.Context, snapshotAbs, liveAbs, note string) (string, int64, int, error) {
	snapshotVer, err := store.PreflightCheckSnapshot(ctx, snapshotAbs)
	if err != nil {
		return "", 0, 0, fmt.Errorf("snapshot validation: %w", err)
	}
	if snapshotVer > store.SchemaVersion {
		return "", 0, 0, fmt.Errorf("snapshot is at schema v%d, binary expects v%d; upgrade the binary", snapshotVer, store.SchemaVersion)
	}
	if err := os.MkdirAll(filepath.Dir(liveAbs), 0o755); err != nil {
		return "", 0, 0, fmt.Errorf("create db directory: %w", err)
	}
	staged := fmt.Sprintf("%s.incoming-%d", liveAbs, time.Now().UnixNano())
	runID, err := store.PrepareSnapshotInstall(ctx, snapshotAbs, staged, note)
	if err != nil {
		removeIndexCopy(staged)
		return "", 0, 0, err
	}
	return staged, runID, snapshotVer, nil
}

func removeIndexCopy(path string) {
	_ = os.Remove(path)
	for _, suffix := range dbSidecarSuffixes {
		_ = os.Remove(path + suffix)
	}
}

// dbSidecarSuffixes are SQLite's WAL-mode side files. A stale one left
// beside the live path would replay into whatever DB takes that path next.
var dbSidecarSuffixes = []string{"-wal", "-shm"}

// preserveLiveDB clears the live database path before a restore overwrites
// it. The main file (when present) is renamed aside to
// "<liveAbs>.pre-restore-<unixnano>" so a wrong restore is recoverable,
// and its -wal/-shm sidecars move with it, keeping the preserved copy's
// full state. Any sidecar without a main file (an orphan from a crash or
// manual move) is removed instead — leaving it would let the incoming
// snapshot replay a stale WAL. The timestamp follows how snapshot
// filenames are stamped elsewhere. Returns the preserved main-file path,
// or "" when no main live DB existed.
//
// Preserved copies are kept indefinitely — no rotation matches their
// name — so an operator who restores repeatedly reaps them by hand.
func preserveLiveDB(liveAbs string) (string, error) {
	mainExists := true
	if _, err := os.Stat(liveAbs); err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("stat live db: %w", err)
		}
		mainExists = false
	}
	if !mainExists {
		for _, suffix := range dbSidecarSuffixes {
			if err := os.Remove(liveAbs + suffix); err != nil && !os.IsNotExist(err) {
				return "", fmt.Errorf("remove orphan %s sidecar: %w", suffix, err)
			}
		}
		return "", nil
	}
	preRestore := fmt.Sprintf("%s.pre-restore-%d", liveAbs, time.Now().UTC().UnixNano())
	if err := os.Rename(liveAbs, preRestore); err != nil {
		return "", fmt.Errorf("preserve live DB: %w", err)
	}
	for _, suffix := range dbSidecarSuffixes {
		if err := os.Rename(liveAbs+suffix, preRestore+suffix); err != nil && !os.IsNotExist(err) {
			rollbackLiveDB(preRestore, liveAbs)
			return "", fmt.Errorf("preserve live DB %s sidecar: %w", suffix, err)
		}
	}
	return preRestore, nil
}

// rollbackLiveDB best-effort moves a preserved DB (and its sidecars) back
// to liveAbs after a later step fails, so a failed restore leaves the live
// DB where it started rather than stranded at the pre-restore path.
func rollbackLiveDB(preRestore, liveAbs string) {
	_ = os.Rename(preRestore, liveAbs)
	for _, suffix := range dbSidecarSuffixes {
		_ = os.Rename(preRestore+suffix, liveAbs+suffix)
	}
}

// defaultBackupsDir returns the parent directory squirrel uses for its
// own backups, mirroring store.defaultBackupDir but lifted into the CLI
// so subcommands don't have to open the store first to derive it.
// dbPath should be the resolved live database path.
func defaultBackupsDir(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), "backups")
}

// rotateBackups deletes the oldest snapshots in dir until only `keep`
// remain. Snapshots are identified by the index-* and pre-migration-*
// filename prefixes the store and CLI write — unknown files are left
// alone so we never delete something we didn't put there. This is the
// explicit, operator-driven `db backup --keep` retention, so it does
// include pre-migration-* snapshots; the routine snapshot-on-sync
// rotation (sync.rotateSnapshots) exempts them.
func rotateBackups(dir string, keep int) ([]string, error) {
	if keep <= 0 {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	type entry struct {
		name    string
		modTime time.Time
	}
	var snaps []entry
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "index-") && !strings.HasPrefix(name, "pre-migration-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		snaps = append(snaps, entry{name: name, modTime: info.ModTime()})
	}
	if len(snaps) <= keep {
		return nil, nil
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].modTime.Before(snaps[j].modTime) })
	var removed []string
	for _, s := range snaps[:len(snaps)-keep] {
		p := filepath.Join(dir, s.name)
		if err := os.Remove(p); err != nil {
			return removed, err
		}
		removed = append(removed, p)
	}
	return removed, nil
}
