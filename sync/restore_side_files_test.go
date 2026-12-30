package sync

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/sqlitefiles/sqlitefilestest"
)

// databaseCases are the three kinds of backup a restore reads.
func databaseCases() map[string]func(t *testing.T) namedCase {
	return map[string]func(t *testing.T) namedCase{
		"mirror":    namedCases()["mirror"],
		"encrypted": namedCases()["encrypted"],
		"another machine": func(t *testing.T) namedCase {
			f, laptop, _ := pair(t)
			return namedCase{laptop.vol.Path, laptop.index, func(t *testing.T) { laptop.syncs(t) },
				func(t *testing.T, opts RestoreOptions) (Report, error) {
					return RestoreFromNode(t.Context(), laptop.store, laptop.vol, f.node, opts)
				}}
		},
	}
}

// crashes adds a row to the database, which stays in the files beside it.
func crashes(t *testing.T, database string) {
	t.Helper()
	program := sqlitefilestest.Open(t, database)
	program.Run("insert into r values('later')")
	program.Kill()
}

// TestARestoreMovesTheLogBesideADatabaseAway, so that the restored database
// opens without the writes of another one, and the old one with its own.
func TestARestoreMovesTheLogBesideADatabaseAway(t *testing.T) {
	for name, setup := range databaseCases() {
		t.Run(name, func(t *testing.T) {
			c := setup(t)
			database := filepath.Join(c.src, "cat.db")
			sqlitefilestest.Make(t, database, "wal", "backup")
			c.index(t)
			c.push(t)
			program := sqlitefilestest.Open(t, database)
			program.Run("insert into r values('edited')")
			program.Close()
			crashes(t, database)

			rep, err := c.restore(t, RestoreOptions{InPlace: true, Paths: []string{"cat.db"}})

			requireReplacedWarning(t, rep, err, 3)
			requireRows(t, database, "backup")
			requireRows(t, filepath.Join(c.src, RestoreHistoryDirName, "run-"+strconv.FormatInt(rep.RunID, 10), "cat.db"), "backup", "edited", "later")

			crashes(t, database)
			if err := os.Remove(database); err != nil {
				t.Fatal(err)
			}
			if _, err := c.restore(t, RestoreOptions{DryRun: true, Paths: []string{"cat.db"}}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(database + "-wal"); err != nil {
				t.Fatalf("after a dry run: %v", err)
			}

			rep, err = c.restore(t, RestoreOptions{Paths: []string{"cat.db"}})

			requireReplacedWarning(t, rep, err, 2)
			requireRows(t, database, "backup")
		})
	}
}

// TestRestoreInPlaceLeavesOutASideFileWhoseDatabaseNobodyNamed. copy.txt gives
// another machine the log's bytes, as no sync sends it a log.
func TestRestoreInPlaceLeavesOutASideFileWhoseDatabaseNobodyNamed(t *testing.T) {
	for name, setup := range databaseCases() {
		t.Run(name, func(t *testing.T) {
			c := setup(t)
			database := filepath.Join(c.src, "n.db")
			writeFile(t, database, "old rows")
			writeFile(t, database+"-wal", "old log")
			writeFile(t, filepath.Join(c.src, "copy.txt"), "old log")
			c.index(t)
			c.push(t)
			writeFile(t, database, "newer rows")
			if err := os.Remove(database + "-wal"); err != nil {
				t.Fatal(err)
			}

			for _, dryRun := range []bool{true, false} {
				rep, err := c.restore(t, RestoreOptions{InPlace: true, DryRun: dryRun, Paths: []string{"n.db-wal"}})

				if err == nil || len(rep.Transfer.FailedFiles) != 1 || !strings.Contains(rep.Transfer.FailedFiles[0].Message, "it belongs to n.db") {
					t.Errorf("dry run %v: restore = (%+v, %v), want the log left out", dryRun, rep.Transfer, err)
				}
			}
			if _, err := os.Lstat(database + "-wal"); !os.IsNotExist(err) {
				t.Errorf("n.db-wal is there (%v)", err)
			}
		})
	}
}

// TestARestoredDatabaseKeepsItsRestoredLog, whichever of the two is placed
// first, and the old two are together in the history.
func TestARestoredDatabaseKeepsItsRestoredLog(t *testing.T) {
	inOrder := []string{"cat.db", "cat.db-wal"}
	for name, placed := range map[string][]string{"the database first": inOrder, "the log first": {"cat.db-wal", "cat.db"}} {
		for _, gone := range []bool{false, true} {
			t.Run(name+", gone="+strconv.FormatBool(gone), func(t *testing.T) {
				vol := &config.Volume{Name: "pics", Path: t.TempDir()}
				writeFile(t, filepath.Join(vol.Path, "cat.db-wal"), "old log")
				if !gone {
					writeFile(t, filepath.Join(vol.Path, "cat.db"), "old database")
				}
				opts := RestoreOptions{InPlace: !gone, Paths: inOrder}
				pl := newRestorePlacer(vol, restoreRun{id: 7, inPlace: true}, opts)
				if gone {
					pl.preserve = false
				}
				rep := &Report{}

				for _, rel := range inOrder {
					if pl.settled(rep, rel, 3, blake3Of("new")) {
						t.Fatalf("%s is settled: %+v", rel, rep.Transfer.FailedFiles)
					}
				}
				for _, rel := range placed {
					if _, err := pl.place(rel, strings.NewReader("new"), nil, time.Unix(1, 0)); err != nil {
						t.Fatal(err)
					}
				}

				for _, rel := range inOrder {
					if got := readFile(t, filepath.Join(vol.Path, rel)); got != "new" {
						t.Errorf("%s = %q, want the restored one", rel, got)
					}
				}
				history := filepath.Join(vol.Path, RestoreHistoryDirName, "run-7")
				if got := readFile(t, filepath.Join(history, "cat.db-wal")); got != "old log" {
					t.Errorf("the history holds the log %q", got)
				}
				if !gone && readFile(t, filepath.Join(history, "cat.db")) != "old database" {
					t.Error("the history lacks the old database")
				}
			})
		}
	}
}

// TestASyncLeavesTheLogBesideAFileItBrings, one without writes which no program
// holds: only a restore moves it.
func TestASyncLeavesTheLogBesideAFileItBrings(t *testing.T) {
	_, laptop, desktop := pair(t)
	desktop.write(t, "cat.db-wal", "\x00log")
	for _, version := range []string{"arrived", "replaced"} {
		laptop.write(t, "cat.db", version)
		laptop.syncs(t)

		desktop.syncs(t)

		desktop.requireContent(t, "cat.db", version)
		desktop.requireContent(t, "cat.db-wal", "\x00log")
	}
}
