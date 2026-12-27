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
	cmd.Flags().StringVar(&to, "to", "", "snapshot destination path (default: backups/index-<ISO8601>.db beside the index)")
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
			guard := func(live, next string) error { return guardRestore(cmd, cfg, live, next, force) }
			written, err := runDBRestore(cmd, cfg, args[0], "snapshot="+filepath.Base(args[0]), guard)
			if err != nil {
				return err
			}
			printAfterInstall(cmd.OutOrStdout(), cfg, written)
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "replace the index although the snapshot forgets offloaded files that aren't on disk, or although that can't be checked (never while another process has the index open)")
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
// as it is, and so does the live index on error. guard, unless nil, sees the live
// index and the prepared copy and can refuse. The caller holds the index alone.
// It returns the index version the snapshot was written at.
func runDBRestore(cmd *cobra.Command, cfg *config.Config, snapshotPath, note string, guard func(live, next string) error) (int, error) {
	live, snapshot, err := restorePaths(cmd, cfg, snapshotPath)
	if err != nil {
		return 0, err
	}
	staged, runID, written, err := stageSnapshot(cmd.Context(), snapshot, live, note)
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.Remove(staged) }()
	if guard != nil {
		if err := guard(live, staged); err != nil {
			return 0, err
		}
	}
	preRestore, err := installIndex(staged, live)
	if err != nil {
		return 0, err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "restored %s from %s\n", live, snapshot)
	if preRestore != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "preserved prior live DB at %s\n", preRestore)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "recorded the installed index as run %d\n", runID)
	return written, nil
}

// restorePaths are the file a restore replaces, behind any symbolic link, and
// the snapshot's absolute path.
func restorePaths(cmd *cobra.Command, cfg *config.Config, snapshotPath string) (live, snapshot string, err error) {
	path, err := resolveDBPath(cmd, cfg)
	if err != nil {
		return "", "", err
	}
	file, err := store.IndexFile(path)
	if err != nil {
		return "", "", fmt.Errorf("resolve live db path: %w", err)
	}
	if live, err = filepath.Abs(file); err != nil {
		return "", "", fmt.Errorf("resolve live db path: %w", err)
	}
	if snapshot, err = filepath.Abs(snapshotPath); err != nil {
		return "", "", fmt.Errorf("resolve snapshot path: %w", err)
	}
	liveFile, _ := os.Stat(live)
	snapshotFile, _ := os.Stat(snapshot)
	if os.SameFile(liveFile, snapshotFile) {
		return "", "", fmt.Errorf("snapshot path equals live db path; refusing")
	}
	return live, snapshot, nil
}

// installIndex renames staged to live, opens it there while the caller holds it
// alone, and keeps the index it replaces beside it, at the returned path. When
// staged can't take the place or doesn't open, the old index goes back. staged is
// on the same file system, so the rename is atomic.
func installIndex(staged, live string) (preRestore string, err error) {
	preRestore, err = preserveLiveDB(live)
	if err != nil {
		return "", err
	}
	if err = os.Rename(staged, live); err != nil {
		err = fmt.Errorf("replace live DB with snapshot: %w", err)
	} else if err = store.UpgradeIndexCopy(live); err != nil {
		removeSideFiles(live)
		if preRestore == "" {
			_ = os.Remove(live)
		}
		err = fmt.Errorf("the installed index did not open: %w", err)
	}
	if err != nil {
		return "", errors.Join(err, rollbackLiveDB(preRestore, live))
	}
	return preRestore, nil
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
	removeSideFiles(path)
}

func removeSideFiles(path string) {
	for _, suffix := range dbSidecarSuffixes {
		_ = os.Remove(path + suffix)
	}
}

// dbSidecarSuffixes are SQLite's side files. A stale one left beside the live
// path would replay into whatever DB takes that path next.
var dbSidecarSuffixes = []string{"-wal", "-shm", "-journal"}

// preserveLiveDB keeps the index at liveAbs under
// "<liveAbs>.pre-restore-<unixnano>", so that a wrong restore is recoverable,
// and returns that path, or "" where there was no index. It moves the index into
// one file and keeps that file by a hard link, so it stays at liveAbs until the
// new one is renamed over it. An index that can't be moved into one file, or a
// disk without hard links, has the index and its side files renamed aside. A
// side file without an index is removed, so the incoming snapshot can't replay
// it. The timestamp follows how snapshot filenames are stamped elsewhere.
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
	if store.LeaveAsOneFile(liveAbs) == nil && os.Link(liveAbs, preRestore) == nil {
		return preRestore, nil
	}
	if err := os.Rename(liveAbs, preRestore); err != nil {
		return "", fmt.Errorf("preserve live DB: %w", err)
	}
	for _, suffix := range dbSidecarSuffixes {
		if err := os.Rename(liveAbs+suffix, preRestore+suffix); err != nil && !os.IsNotExist(err) {
			err = fmt.Errorf("preserve live DB %s sidecar: %w", suffix, err)
			return "", errors.Join(err, rollbackLiveDB(preRestore, liveAbs))
		}
	}
	return preRestore, nil
}

// rollbackLiveDB moves a preserved DB (and its sidecars) back to liveAbs after
// a later step fails, so a failed restore leaves the live DB where it started.
// preRestore is "" where there was none. Where it is a second name of liveAbs,
// that name is removed. Its error names where the old one is.
func rollbackLiveDB(preRestore, liveAbs string) error {
	if preRestore == "" {
		return nil
	}
	for _, suffix := range append([]string{""}, dbSidecarSuffixes...) {
		if err := os.Rename(preRestore+suffix, liveAbs+suffix); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("the old index could not be put back: rename the files %s* to %s*: %w", preRestore, liveAbs, err)
		}
	}
	_ = os.Remove(preRestore)
	return nil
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
