package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestCLIDBCheckReadsEveryFolderHash(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(src, "a.txt"), "alpha")
	writeTestFile(t, filepath.Join(src, "sub", "b.txt"), "beta")
	f := writeConfigFor(t, map[string]string{"src": src})
	runCLI(t, "--config", f.configPath, "index", "src")

	if out := runCLI(t, "--config", f.configPath, "db", "check"); out != "ok\n" {
		t.Fatalf("db check of a clean index:\n%s", out)
	}

	corruptFolderShallowHash(t, f.dbPath, "sub")
	out, err := runCLIExpectErr(t, "--config", f.configPath, "db", "check")

	if !strings.Contains(out, "src: sub shallow:") || strings.Contains(out, "ok\n") {
		t.Fatalf("db check of a damaged folder hash = %v:\n%s", err, out)
	}
}

// corruptFolderShallowHash flips one byte of the stored shallow_blake3
// for the folder at the given path, simulating index corruption /
// bit-rot of the Merkle column. Opens the DB directly (the store's hash
// columns are deliberately immutable through the public API) and writes
// the mutated digest back.
func corruptFolderShallowHash(t *testing.T, dbPath, folderPath string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open db for corruption: %v", err)
	}
	defer db.Close()
	var stored []byte
	if err := db.QueryRow(
		`SELECT shallow_blake3 FROM folders WHERE path = ?`, folderPath).Scan(&stored); err != nil {
		t.Fatalf("read folder %q shallow hash: %v", folderPath, err)
	}
	if len(stored) != 32 {
		t.Fatalf("folder %q shallow hash len = %d, want 32", folderPath, len(stored))
	}
	stored[0] ^= 0xFF
	if _, err := db.Exec(
		`UPDATE folders SET shallow_blake3 = ? WHERE path = ?`, stored, folderPath); err != nil {
		t.Fatalf("corrupt folder %q shallow hash: %v", folderPath, err)
	}
}
