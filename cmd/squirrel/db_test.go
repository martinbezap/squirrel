package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// TestCLIDBBackupProducesSnapshot exercises `squirrel db backup`
// against a writable DB and confirms the snapshot file lands at a
// default path (no --to) and opens cleanly via a follow-up command.
func TestCLIDBBackupProducesSnapshot(t *testing.T) {
	f := writeSyncFixture(t)
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", f.volumeName)

	out := runCLI(t, "--config", f.configPath, "db", "backup")
	if !strings.Contains(out, "wrote snapshot") {
		t.Fatalf("db backup did not print confirmation:\n%s", out)
	}
	// The snapshot lands under <dbDir>/backups/. Glob for it.
	dbDir := filepath.Dir(f.dbPath)
	matches, _ := filepath.Glob(filepath.Join(dbDir, "backups", "index-*.db"))
	if len(matches) != 1 {
		t.Fatalf("expected 1 backup, got %d: %+v", len(matches), matches)
	}
}

// TestCLIDBBackupRespectsToFlag overrides the default destination
// with --to and confirms the snapshot lands at the chosen path.
func TestCLIDBBackupRespectsToFlag(t *testing.T) {
	f := writeSyncFixture(t)
	dst := filepath.Join(t.TempDir(), "manual.db")
	runCLI(t, "--config", f.configPath, "db", "backup", "--to", dst)
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("snapshot missing at --to path: %v", err)
	}
}

// TestCLIDBBackupKeepRotates confirms --keep N prunes the backups
// directory down to the N most recent snapshots.
func TestCLIDBBackupKeepRotates(t *testing.T) {
	f := writeSyncFixture(t)
	for i := 0; i < 3; i++ {
		dst := filepath.Join(t.TempDir(), "snap-"+itoa(i)+".db")
		runCLI(t, "--config", f.configPath, "db", "backup", "--to", dst)
	}
	// Take three more snapshots into the default dir with --keep 2.
	for i := 0; i < 3; i++ {
		runCLI(t, "--config", f.configPath, "db", "backup", "--keep", "2")
	}
	matches, _ := filepath.Glob(filepath.Join(filepath.Dir(f.dbPath), "backups", "index-*.db"))
	if len(matches) > 2 {
		t.Fatalf("rotation kept %d snapshots, want ≤ 2: %+v", len(matches), matches)
	}
}

// TestCLIDBCheckPasses on a clean DB.
func TestCLIDBCheckPasses(t *testing.T) {
	f := writeSyncFixture(t)
	out := runCLI(t, "--config", f.configPath, "db", "check")
	if !strings.Contains(out, "ok") {
		t.Fatalf("db check output: %q, want 'ok'", out)
	}
}

// TestCLIDBRestoreSwapsLiveDB: take a backup, mutate the live DB,
// then restore from the backup. After restore, the live DB reflects
// the snapshot state (no volume row from the mutation).
func TestCLIDBRestoreSwapsLiveDB(t *testing.T) {
	f := writeSyncFixture(t)

	// Snapshot a brand-new DB before any volume rows exist.
	snap := filepath.Join(t.TempDir(), "before.db")
	runCLI(t, "--config", f.configPath, "db", "backup", "--to", snap)

	// Mutate: index the volume, which adds a volume row.
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", f.volumeName)

	out := runCLI(t, "--config", f.configPath, "db", "restore", snap)
	if !strings.Contains(out, "restored") {
		t.Fatalf("db restore output: %q", out)
	}

	// volumes listing must now be empty (the snapshot was taken
	// before the index run).
	listing := runCLI(t, "--config", f.configPath, "volumes")
	if strings.Contains(listing, f.volumeName) {
		t.Fatalf("volumes listing still mentions %q after restore:\n%s", f.volumeName, listing)
	}
}

// TestCLIDBRestorePreservesPriorLiveDB is the #111a guard: a restore
// renames the prior live DB aside (recoverable) and prints its path. The
// preserved copy still carries the mutation the snapshot predates, so a
// wrong restore can be rolled back by moving it back.
func TestCLIDBRestorePreservesPriorLiveDB(t *testing.T) {
	f := writeSyncFixture(t)

	snap := filepath.Join(t.TempDir(), "before.db")
	runCLI(t, "--config", f.configPath, "db", "backup", "--to", snap)

	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", f.volumeName)

	out := runCLI(t, "--config", f.configPath, "db", "restore", snap)
	preserved := parsePreservedPath(t, out)
	if !strings.HasPrefix(filepath.Base(preserved), "index.db.pre-restore-") {
		t.Fatalf("preserved path %q lacks the pre-restore- stem", preserved)
	}
	if _, err := os.Stat(preserved); err != nil {
		t.Fatalf("preserved prior live DB missing at reported path %q: %v", preserved, err)
	}

	// The preserved copy still has the post-snapshot volume row, so the
	// restore is reversible: swap it back and the volume reappears.
	if err := os.Rename(preserved, f.dbPath); err != nil {
		t.Fatalf("roll back to preserved DB: %v", err)
	}
	listing := runCLI(t, "--config", f.configPath, "volumes")
	if !strings.Contains(listing, f.volumeName) {
		t.Fatalf("rolled-back DB lost the volume row; restore was not reversible:\n%s", listing)
	}
}

// TestCLIDBRestoreClearsLiveSidecarsBeforeRename is the #111b guard: a
// -wal/-shm beside the live DB is gone from there before the snapshot is renamed
// in, so no stale WAL can be replayed into the restored snapshot.
func TestCLIDBRestoreClearsLiveSidecarsBeforeRename(t *testing.T) {
	f := writeSyncFixture(t)

	snap := filepath.Join(t.TempDir(), "before.db")
	runCLI(t, "--config", f.configPath, "db", "backup", "--to", snap)

	// Force the live DB into existence, then plant stale sidecars beside it.
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", f.volumeName)
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.WriteFile(f.dbPath+suffix, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	runCLI(t, "--config", f.configPath, "db", "restore", "--force", snap)

	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(f.dbPath + suffix); !os.IsNotExist(err) {
			t.Fatalf("stale %s sidecar still beside live DB after restore (err=%v)", suffix, err)
		}
	}
}

// TestPreserveLiveDBRemovesOrphanSidecars guards the case Copilot flagged:
// a missing main DB but lingering -wal/-shm (crash or manual move). The
// sidecars must be cleared so the incoming snapshot can't replay a stale
// WAL, even though there is no main file to move aside.
func TestPreserveLiveDBRemovesOrphanSidecars(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "index.db")
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.WriteFile(live+suffix, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	preRestore, err := preserveLiveDB(live)
	if err != nil {
		t.Fatalf("preserveLiveDB: %v", err)
	}
	if preRestore != "" {
		t.Fatalf("preRestore = %q, want empty (no main DB to preserve)", preRestore)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(live + suffix); !os.IsNotExist(err) {
			t.Fatalf("orphan %s sidecar not cleared (err=%v)", suffix, err)
		}
	}
}

// TestRollbackLiveDBRestoresPath asserts rollbackLiveDB moves a preserved
// DB and its sidecars back to the live path, so a failed restore leaves
// the live DB where it started.
func TestRollbackLiveDBRestoresPath(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "index.db")
	preRestore := live + ".pre-restore-1"
	if err := os.WriteFile(preRestore, []byte("main"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(preRestore+"-wal", []byte("wal"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rollbackLiveDB(preRestore, live); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(live); err != nil || string(b) != "main" {
		t.Fatalf("live DB not restored: content=%q err=%v", b, err)
	}
	if b, err := os.ReadFile(live + "-wal"); err != nil || string(b) != "wal" {
		t.Fatalf("live -wal not restored: content=%q err=%v", b, err)
	}
	if _, err := os.Stat(preRestore); !os.IsNotExist(err) {
		t.Fatalf("preserved main still present after rollback (err=%v)", err)
	}
}

func TestRollbackLiveDBSaysWhereTheOldIndexIs(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "index.db")
	preRestore := live + ".pre-restore-1"
	writeTestFile(t, preRestore, "main")
	if err := os.MkdirAll(filepath.Join(live, "in-the-way"), 0o755); err != nil {
		t.Fatal(err)
	}

	err := rollbackLiveDB(preRestore, live)

	wantContains(t, fmt.Sprint(err), preRestore)
}

// TestPreserveLiveDBKeepsTheIndexInPlace: a process killed right after leaves
// the index where it was, with the records that were in its -wal alone.
func TestPreserveLiveDBKeepsTheIndexInPlace(t *testing.T) {
	m, live := indexWithRecordsInItsWAL(t)

	preRestore, err := preserveLiveDB(live)
	if err != nil {
		t.Fatal(err)
	}

	before, err := os.Stat(preRestore)
	if err != nil {
		t.Fatal(err)
	}
	if now, err := os.Stat(live); err != nil || !os.SameFile(before, now) {
		t.Fatalf("the index is not at %s any more: %v", live, err)
	}
	for _, suffix := range dbSidecarSuffixes {
		if _, err := os.Stat(live + suffix); !os.IsNotExist(err) {
			t.Errorf("%s beside it: %v", suffix, err)
		}
	}
	wantContains(t, runCLI(t, "--config", m.cfgPath, "--db", live, "volumes"), "walonly")
}

func TestPreserveLiveDBMovesADamagedIndexAside(t *testing.T) {
	live := filepath.Join(t.TempDir(), "index.db")
	writeTestFile(t, live, "not a database")
	writeTestFile(t, live+"-wal", "its records")

	preRestore, err := preserveLiveDB(live)
	if err != nil {
		t.Fatal(err)
	}

	if got := string(readFile(t, preRestore)); got != "not a database" {
		t.Errorf("preserved %q", got)
	}
	if got := string(readFile(t, preRestore+"-wal")); got != "its records" {
		t.Errorf("preserved -wal %q", got)
	}
	if _, err := os.Stat(live); !os.IsNotExist(err) {
		t.Errorf("the damaged index is still there: %v", err)
	}
}

// indexWithRecordsInItsWAL is a copy of a machine's index, at live, with a
// volume "walonly" that only its -wal records, as after a killed agent.
func indexWithRecordsInItsWAL(t *testing.T) (m lostMachine, live string) {
	t.Helper()
	m, db, _ := syncedMachine(t)
	open, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = open.Close() })
	if _, err := open.CreateVolume(t.Context(), "walonly", m.path("walonly")); err != nil {
		t.Fatal(err)
	}
	live = filepath.Join(t.TempDir(), "index.db")
	for _, suffix := range []string{"", "-wal"} {
		writeTestFile(t, live+suffix, string(readFile(t, db+suffix)))
	}
	return m, live
}

// parsePreservedPath extracts the path from the
// "preserved prior live DB at <path>" restore output line.
func parsePreservedPath(t *testing.T, out string) string {
	t.Helper()
	const marker = "preserved prior live DB at "
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, marker) {
			return strings.TrimSpace(strings.TrimPrefix(line, marker))
		}
	}
	t.Fatalf("restore output did not report a preserved path:\n%s", out)
	return ""
}

// TestCLIDBRestoreRejectsSchemaMismatch covers the safety property:
// a snapshot whose schema_version differs from the binary is refused.
// We simulate this by feeding a file that isn't a squirrel DB at all.
func TestCLIDBRestoreRejectsSchemaMismatch(t *testing.T) {
	f := writeSyncFixture(t)
	bogus := filepath.Join(t.TempDir(), "not-a-db.bin")
	if err := os.WriteFile(bogus, []byte("definitely not sqlite"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := runCLIExpectErr(t, "--config", f.configPath, "db", "restore", bogus)
	if err == nil || !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("expected snapshot-validation error, got %v", err)
	}
}

// TestCLIDBSchemaPrintsDDL confirms `squirrel db schema` dumps the
// opened database's DDL, including the invariants the schema enforces:
// the foundational volumes table, the content entity table, the
// one-live-row-per-path partial unique index, and STRICT typing. The
// table names come back quoted because the v27 STRICT conversion
// rebuilt them under a scratch name and renamed them into place —
// SQLite quotes the substituted name in the stored DDL.
func TestCLIDBSchemaPrintsDDL(t *testing.T) {
	f := writeSyncFixture(t)
	out := runCLI(t, "--config", f.configPath, "db", "schema")
	for _, want := range []string{
		`CREATE TABLE "volumes"`,
		`CREATE TABLE "contents"`,
		"uniq_files_live_per_path",
		") STRICT",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("db schema output missing %q:\n%s", want, out)
		}
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	// Minimal-deps int-to-string for the test; standard call would
	// be strconv.Itoa but the test file otherwise has no strconv use.
	const digits = "0123456789"
	var buf [16]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = digits[i%10]
		i /= 10
	}
	return string(buf[pos:])
}

// TestInstallIndexGoesBackWithEveryRecord: the live index here has its records
// in the -wal alone, as after a killed agent.
func TestInstallIndexGoesBackWithEveryRecord(t *testing.T) {
	for name, fail := range map[string]struct{ staged, want string }{
		"the new one can't take the place": {"", "replace live DB"},
		"the new one does not open":        {"not a database", "the installed index did not open"},
	} {
		t.Run(name, func(t *testing.T) {
			m, live := indexWithRecordsInItsWAL(t)
			staged := live + ".staged"
			if fail.staged != "" {
				writeTestFile(t, staged, fail.staged)
			}

			_, err := installIndex(staged, live)

			wantContains(t, fmt.Sprint(err), fail.want)
			if kept, _ := filepath.Glob(live + ".pre-restore-*"); len(kept) != 0 {
				t.Errorf("the old index did not go back: %v", kept)
			}
			if listing := runCLI(t, "--config", m.cfgPath, "--db", live, "volumes"); !strings.Contains(listing, "walonly") {
				t.Errorf("volumes after the failed install:\n%s", listing)
			}
		})
	}
}

func TestInstallIndexLeavesNoneWhereThereWasNone(t *testing.T) {
	dir := t.TempDir()
	live, staged := filepath.Join(dir, "index.db"), filepath.Join(dir, "staged")
	writeTestFile(t, staged, "not a database")

	_, err := installIndex(staged, live)

	wantContains(t, fmt.Sprint(err), "the installed index did not open")
	if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// TestDBRestoreRefusesASecondNameOfTheLiveIndex: a killed restore can leave one,
// and installing it would drop what only the live -wal holds.
func TestDBRestoreRefusesASecondNameOfTheLiveIndex(t *testing.T) {
	_, db, _ := syncedMachine(t)
	second := db + ".pre-restore-1"
	if err := os.Link(db, second); err != nil {
		t.Fatal(err)
	}

	out, err := runAnyway([]string{"--db", db, "db", "restore", second})

	if !errorEndsWith(err, "snapshot path equals live db path; refusing") {
		t.Errorf("db restore of the live index = %v\n%s", err, out)
	}
}

// TestDBRestoreLeavesTheIndexInWriteAheadMode: the first open switches an index
// to that mode, and two that do it at once fail with "database is locked". The
// restore does it while it holds the index alone.
func TestDBRestoreLeavesTheIndexInWriteAheadMode(t *testing.T) {
	_, db, snapshot := syncedMachine(t)

	runCLI(t, "--db", db, "db", "restore", snapshot)

	const readVersionAt, writeAheadLog = 19, 2
	if got := readFile(t, db)[readVersionAt]; got != writeAheadLog {
		t.Errorf("read version in the file header = %d, want %d", got, writeAheadLog)
	}
}
