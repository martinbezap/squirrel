package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// writeOlderIndex writes at path the index a schema-21 version left: the volume
// "pics" at volumeDir with each file recorded with status.
func writeOlderIndex(t *testing.T, path, volumeDir, status string, files map[string]string) {
	t.Helper()
	schema, err := os.ReadFile(filepath.Join("testdata", "index-v21.sql"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(string(schema))
	exec(`INSERT INTO schema_version (version) VALUES (21)`)
	exec(`INSERT INTO nodes (id, name) VALUES (1, 'thisnode')`)
	exec(`INSERT INTO volumes (id, name, path) VALUES (1, 'pics', ?)`, volumeDir)
	exec(`INSERT INTO runs (id, kind, volume_id, started_at_ns, ended_at_ns, status) VALUES (1, 'index', 1, 1, 2, 'success')`)
	exec(`INSERT INTO folders (id, volume_id, path) VALUES (1, 1, '')`)
	id := 0
	for file, content := range files {
		id++
		digest := blake3.Sum256([]byte(content))
		exec(`INSERT INTO contents (id, blake3, size_bytes, origin_node_id, origin_run_id) VALUES (?, ?, ?, 1, 1)`,
			id, digest[:], len(content))
		exec(`INSERT INTO files (folder_id, name, content_id, mtime_ns, status, first_seen_run_id, last_seen_run_id, indexed_at_ns)
			VALUES (1, ?, ?, 1, ?, 1, 1, 2)`, file, id, status)
	}
}

// filesIn are the names of everything in dir, or none when it doesn't exist.
func filesIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func schemaVersionOf(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

// upgradeMachine is a config for the volume "pics" and the local mirror
// "arch", whose index folder doesn't exist yet.
type upgradeMachine struct {
	root, cfgPath, dbPath, volumeDir, destDir string
}

func newUpgradeMachine(t *testing.T) upgradeMachine {
	t.Helper()
	root := t.TempDir()
	m := upgradeMachine{
		root: root, dbPath: filepath.Join(root, "machine", ".squirrel", "index.db"),
		volumeDir: filepath.Join(root, "pics"), destDir: filepath.Join(root, "arch"),
	}
	m.cfgPath = writeCheckConfig(t, fmt.Sprintf(
		"db = %q\n\n[volumes.pics]\npath = %q\nsync_to = [\"arch\"]\n\n[destinations.arch]\ntype = \"local\"\nformat = \"mirror\"\nroot = %q\n",
		m.dbPath, m.volumeDir, m.destDir))
	return m
}

func (m upgradeMachine) args(args ...string) []string {
	return append([]string{"--config", m.cfgPath}, args...)
}

var olderFiles = map[string]string{"one.txt": "first fake file"}

const (
	goOnWithTheGuide = "go on with the upgrading guide"
	renewEach        = "renew each"
)

// TestDBRestoreTakesAnOlderIndex: on a machine without an index folder the
// copy is upgraded and installed, and the file given stays as it was.
func TestDBRestoreTakesAnOlderIndex(t *testing.T) {
	m := newUpgradeMachine(t)
	older := filepath.Join(m.root, "given", "older.db")
	if err := os.MkdirAll(filepath.Dir(older), 0o755); err != nil {
		t.Fatal(err)
	}
	writeOlderIndex(t, older, m.volumeDir, store.StatusPresent, olderFiles)
	before := readTestFile(t, older)

	out := runCLI(t, m.args("db", "restore", older)...)

	wantContains(t, out, goOnWithTheGuide)
	if strings.Contains(out, renewEach) {
		t.Errorf("db restore of an older index asks to renew proof its mirrors refuse:\n%s", out)
	}
	if got := schemaVersionOf(t, m.dbPath); got != store.SchemaVersion {
		t.Errorf("installed index is at v%d, want v%d", got, store.SchemaVersion)
	}
	if !bytes.Equal(readTestFile(t, older), before) {
		t.Error("db restore changed the index file it was given")
	}
	for _, dir := range []string{filepath.Dir(older), filepath.Dir(m.dbPath)} {
		if got := slices.DeleteFunc(filesIn(t, dir), isLockFile); len(got) != 1 {
			t.Errorf("%s holds %v, want the index alone", dir, got)
		}
	}
}

// TestDBRestoreOfAFailedUpgradeKeepsTheLiveIndex: a copy that can't be
// upgraded leaves the live index as it was, and nothing beside it.
func TestDBRestoreOfAFailedUpgradeKeepsTheLiveIndex(t *testing.T) {
	m := newUpgradeMachine(t)
	if err := os.MkdirAll(m.volumeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(m.volumeDir, "one.txt"), "first fake file")
	runCLI(t, m.args("index", "pics")...)
	live := readTestFile(t, m.dbPath)
	beside := slices.DeleteFunc(filesIn(t, filepath.Dir(m.dbPath)), isLockFile)
	broken := filepath.Join(m.root, "broken.db")
	writeOlderIndex(t, broken, m.volumeDir, store.StatusPresent, olderFiles)
	execSQL(t, broken, `DROP TABLE destination_run_ids`)

	_, err := runCLIExpectErr(t, m.args("db", "restore", broken)...)

	wantContains(t, err.Error(), "upgrade")
	if !bytes.Equal(readTestFile(t, m.dbPath), live) {
		t.Error("the failed restore changed the live index")
	}
	if got := slices.DeleteFunc(filesIn(t, filepath.Dir(m.dbPath)), isLockFile); !slices.Equal(got, beside) {
		t.Errorf("beside the live index: %v, was %v", got, beside)
	}
}

// TestDBRestoreOfANewerIndexSaysToUpgrade: no index is created for it.
func TestDBRestoreOfANewerIndexSaysToUpgrade(t *testing.T) {
	m := newUpgradeMachine(t)
	newer := filepath.Join(m.root, "newer.db")
	writeOlderIndex(t, newer, m.volumeDir, store.StatusPresent, olderFiles)
	execSQL(t, newer, fmt.Sprintf(`INSERT INTO schema_version (version) VALUES (%d)`, store.SchemaVersion+1))

	_, err := runCLIExpectErr(t, m.args("db", "restore", newer)...)

	wantContains(t, err.Error(), "upgrade the binary")
	if got := slices.DeleteFunc(filesIn(t, filepath.Dir(m.dbPath)), isLockFile); len(got) != 0 {
		t.Errorf("a refused restore left %v", got)
	}
}

// TestPrintAfterInstallByIndexVersion: an index from before squirrel wrote
// mirrors itself leads to the upgrading guide, a later one to the renewal.
func TestPrintAfterInstallByIndexVersion(t *testing.T) {
	for version, want := range map[int]string{
		32:                  goOnWithTheGuide,
		33:                  "renew the proof",
		store.SchemaVersion: "renew the proof",
	} {
		var out strings.Builder
		printAfterInstall(&out, nil, version)
		wantContains(t, out.String(), want)
	}
}

func execSQL(t *testing.T, path, query string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// olderMirror lays out arch the way an older version left its mirror, with its
// index copy, which it returns.
func (m upgradeMachine) olderMirror(t *testing.T) string {
	t.Helper()
	snapshots := filepath.Join(m.destDir, "pics", ".squirrel-index")
	if err := os.MkdirAll(snapshots, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range olderFiles {
		writeTestFile(t, filepath.Join(m.destDir, "pics", name), content)
	}
	if err := volmark.Write(filepath.Join(m.destDir, "pics"), volmark.Marker{Volume: "pics", Node: "thisnode"}); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(snapshots, "index-20260616T090000.000Z-run-1.db")
	writeOlderIndex(t, snapshot, m.volumeDir, store.StatusPresent, olderFiles)
	return snapshot
}

// TestWholeRestoreFromAnOlderIndexCopy: a lost machine restores from the copy an
// older version left, which stays on the destination as it was.
func TestWholeRestoreFromAnOlderIndexCopy(t *testing.T) {
	m := newUpgradeMachine(t)
	snapshot := m.olderMirror(t)
	before := readTestFile(t, snapshot)

	out := runCLI(t, m.args("restore", "--whole-computer", "--from", "arch", "--execute", "--yes")...)

	wantContains(t, out, "restore complete", goOnWithTheGuide)
	if strings.Count(out, renewEach) != 1 {
		t.Errorf("want the renewal in the plan alone:\n%s", out)
	}
	if got := string(readTestFile(t, filepath.Join(m.volumeDir, "one.txt"))); got != olderFiles["one.txt"] {
		t.Errorf("one.txt = %q", got)
	}
	if got := schemaVersionOf(t, m.dbPath); got != store.SchemaVersion {
		t.Errorf("installed index is at v%d, want v%d", got, store.SchemaVersion)
	}
	if !bytes.Equal(readTestFile(t, snapshot), before) {
		t.Error("the restore changed the index copy on the destination")
	}
	if got := filesIn(t, filepath.Dir(snapshot)); len(got) != 1 {
		t.Errorf("beside the index copy: %v", got)
	}
}

// TestWholeRestoreKeepsTheFreedFilesOfAnOlderLiveIndex: the live index is still an
// older one and knows an offloaded file the copy doesn't.
func TestWholeRestoreKeepsTheFreedFilesOfAnOlderLiveIndex(t *testing.T) {
	m := newUpgradeMachine(t)
	m.olderMirror(t)
	if err := os.MkdirAll(filepath.Dir(m.dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(m.volumeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeOlderIndex(t, m.dbPath, m.volumeDir, store.StatusOffloaded, map[string]string{"freed.txt": "a freed file"})
	live := readTestFile(t, m.dbPath)

	_, err := runCLIExpectErr(t, m.args("restore", "--whole-computer", "--from", "arch", "--execute", "--yes")...)

	wantContains(t, err.Error(), "freed.txt", "--force")
	if !bytes.Equal(readTestFile(t, m.dbPath), live) {
		t.Error("the refused restore changed the live index")
	}
}
