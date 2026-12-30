package main

import (
	"database/sql"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/volmark"
)

// beforeFormatRoot is the folder the index in testdata/before-format was made
// in.
const beforeFormatRoot = "/srv/before-format"

// beforeFormat is a copy of testdata/before-format: a volume of three files,
// and the index, mirror and encrypted destination written by a version that
// declared the two with `layout` and `encrypted`. Both destinations were synced
// and verified, under testKeyText.
type beforeFormat struct {
	root, config string
}

func loadBeforeFormat(t *testing.T) beforeFormat {
	t.Helper()
	root := loadFixture(t, "testdata/before-format", beforeFormatRoot, []string{"pics", "mirror/pics"}, "mirror", "vault", "pics")
	f := beforeFormat{root: root}
	f.config = writeCheckConfig(t, fmt.Sprintf("node_name = \"thisnode\"\ndb = %q\n"+
		"[destinations.mirror]\ntype = \"local\"\nroot = %q\nformat = \"mirror\"\n"+
		"[destinations.vault]\ntype = \"local\"\nroot = %q\nformat = \"encrypted\"\n"+
		"[volumes.pics]\npath = %q\nsync_to = [\"mirror\", \"vault\"]\noffload_requires = [\"mirror\", \"vault\"]\noffload_min_age = \"0s\"\n",
		filepath.Join(root, "index.db"), filepath.Join(root, "mirror"), filepath.Join(root, "vault"), filepath.Join(root, "pics")))
	return f
}

// loadFixture copies the folders of the fixture at from into a new directory and
// loads its index.sql there, replacing madeIn, the folder it was made in. The
// files of the volume under each of timed get the times the index records,
// which a checkout of testdata loses.
func loadFixture(t *testing.T, from, madeIn string, timed []string, folders ...string) (root string) {
	t.Helper()
	root = t.TempDir()
	for _, dir := range folders {
		if err := os.CopyFS(filepath.Join(root, dir), os.DirFS(filepath.Join(from, dir))); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dump := strings.ReplaceAll(string(readTestFile(t, filepath.Join(from, "index.sql"))), madeIn, root)
	if _, err := db.Exec(dump); err != nil {
		t.Fatalf("load the index: %v", err)
	}
	restoreModTimes(t, db, root, timed)
	return root
}

func restoreModTimes(t *testing.T, db *sql.DB, root string, timed []string) {
	t.Helper()
	rows, err := db.Query(`SELECT CASE d.path WHEN '' THEN f.name ELSE d.path || '/' || f.name END, f.mtime_ns
		FROM files f JOIN folders d ON d.id = f.folder_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var rel string
		var mtimeNs int64
		if err := rows.Scan(&rel, &mtimeNs); err != nil {
			t.Fatal(err)
		}
		for _, dir := range timed {
			if err := os.Chtimes(filepath.Join(root, dir, rel), time.Time{}, time.Unix(0, mtimeNs)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func (f beforeFormat) run(t *testing.T, args ...string) string {
	t.Helper()
	return runCLI(t, append([]string{"--config", f.config}, args...)...)
}

// stored is every file the two destinations hold content in.
func (f beforeFormat) stored(t *testing.T) map[string]string {
	t.Helper()
	stored := map[string]string{}
	for _, dir := range []string{"mirror/pics", "vault/objects", "vault/packs"} {
		err := filepath.WalkDir(filepath.Join(f.root, dir), func(path string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && d.Name() == ".squirrel-index":
				return filepath.SkipDir
			case d.IsDir() || d.Name() == volmark.MarkerName || strings.HasPrefix(d.Name(), "map-"):
				return nil
			}
			stored[path] = string(readTestFile(t, path))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return stored
}

// TestAnIndexAndDestinationsFromBeforeFormatStayProven: under `format`, offload
// trusts both destinations on what the index already records, a sync uploads
// nothing, and both restore what they hold.
func TestAnIndexAndDestinationsFromBeforeFormatStayProven(t *testing.T) {
	f := loadBeforeFormat(t)
	originals := readTree(t, filepath.Join(f.root, "pics"))
	delete(originals, volmark.MarkerName)
	stored := f.stored(t)

	wantContains(t, f.run(t, "offload", "--dry-run", "pics", "."),
		"mirror  satisfied for 3 of 3", "vault   satisfied for 3 of 3", "not_durable=0")
	wantContains(t, f.run(t, "sync"), "transferred=0 already_correct=3", "objects=0")
	if got := f.stored(t); !maps.Equal(got, stored) {
		t.Errorf("the sync changed what the destinations hold: %d files, want %d", len(got), len(stored))
	}
	wantContains(t, f.run(t, "verify", "mirror"), "changed=0 missing=0 unchecked=0")
	wantContains(t, f.run(t, "verify", "vault"), "mismatched=0 missing=0", "packs_mismatched=0 packs_missing=0", "lacking_key=0")

	wantContains(t, f.run(t, "offload", "pics", "."), "offloaded=3 not_durable=0")
	for _, from := range []string{"mirror", "vault"} {
		to := filepath.Join(t.TempDir(), "restored")
		f.run(t, "restore", "pics", "--from", from, "--to", to)
		restored := readTree(t, to)
		delete(restored, volmark.MarkerName)
		if !maps.Equal(restored, originals) {
			t.Errorf("restore from %s brought %d files that differ from the %d originals", from, len(restored), len(originals))
		}
	}
}
