package sync

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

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
func crashes(t *testing.T, database, row string) {
	t.Helper()
	program := sqlitefilestest.Open(t, database)
	program.Run("insert into r values('" + row + "')")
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
			crashes(t, database, "later")

			rep, err := c.restore(t, RestoreOptions{InPlace: true, Paths: []string{"cat.db"}})

			requireReplacedWarning(t, rep, err, 3)
			requireRows(t, database, "backup")
			requireRows(t, filepath.Join(c.src, RestoreHistoryDirName, "run-"+strconv.FormatInt(rep.RunID, 10), "cat.db"), "backup", "edited", "later")

			crashes(t, database, "later")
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

			rep, err := c.restore(t, RestoreOptions{InPlace: true, Paths: []string{"n.db-wal"}})

			if err == nil || len(rep.Transfer.FailedFiles) != 1 || !strings.Contains(rep.Transfer.FailedFiles[0].Message, "it belongs to n.db") {
				t.Errorf("restore = (%+v, %v), want the log left out", rep.Transfer, err)
			}
			if _, err := os.Lstat(database + "-wal"); !os.IsNotExist(err) {
				t.Errorf("n.db-wal is there (%v)", err)
			}
		})
	}
}

// losingBackups are the three kinds of backup, each with a way to keep the file
// which holds body from arriving: damaged, or with a transfer that breaks.
func losingBackups() map[string]func(t *testing.T) (namedCase, func(body string)) {
	return map[string]func(t *testing.T) (namedCase, func(string)){
		"mirror": func(t *testing.T) (namedCase, func(string)) {
			f := setupMirrorFixtureOn(t, localBackend)
			return namedCase{f.src, f.index, func(t *testing.T) { f.mustPush(t) },
					func(t *testing.T, opts RestoreOptions) (Report, error) { return f.restore(t, f.store, opts) }},
				func(string) { damageInPlace(t, f.dest("cat.db")) }
		},
		"encrypted": func(t *testing.T) (namedCase, func(string)) {
			f := setupNativeContentFixture(t, localContent, encryptedThreshold).emptyRoot(t)
			return namedCase{f.src, f.index, f.mustInit, f.restore},
				func(body string) { damageInPlace(t, f.sealedObjectPath(t, body)) }
		},
		"another machine": func(t *testing.T) (namedCase, func(string)) {
			f, laptop, _ := pair(t)
			c := namedCase{laptop.vol.Path, laptop.index, func(t *testing.T) { laptop.syncs(t) },
				func(t *testing.T, opts RestoreOptions) (Report, error) {
					return RestoreFromNode(t.Context(), laptop.store, laptop.vol, f.node, opts)
				}}
			return c, func(body string) { f.breaksTransferOf(body) }
		},
	}
}

// breaksTransferOf ends the hub's answer early when it is asked for body.
func (f *fleet) breaksTransferOf(body string) {
	hash := []byte(hex.EncodeToString(blake3Of(body)))
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		asked, err := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(asked))
		if err != nil || r.URL.Path != "/v1/sync/fetch" || !bytes.Contains(asked, hash) {
			return false
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = io.WriteString(w, "half")
		return true
	}
}

// TestALogStaysOutWhenItsDatabaseDoesNotArrive, so that the database which
// stays keeps its own log and the newest rows.
func TestALogStaysOutWhenItsDatabaseDoesNotArrive(t *testing.T) {
	for name, setup := range losingBackups() {
		t.Run(name, func(t *testing.T) {
			c, loses := setup(t)
			database := filepath.Join(c.src, "cat.db")
			sqlitefilestest.Make(t, database, "wal", "first")
			crashes(t, database, "backed up")
			writeFile(t, filepath.Join(c.src, "copy.bin"), readFile(t, database+"-wal"))
			backedUp := readFile(t, database)
			c.index(t)
			c.push(t)
			program := sqlitefilestest.Open(t, database)
			program.Run("insert into r values('edited')")
			program.Close()
			crashes(t, database, "newest")
			pair := []string{database, database + "-wal", database + "-shm"}
			before := []string{readFile(t, pair[0]), readFile(t, pair[1]), readFile(t, pair[2])}
			loses(backedUp)

			rep, err := c.restore(t, RestoreOptions{InPlace: true, Paths: []string{"cat.db", "cat.db-wal"}})

			var failed []string
			for _, file := range rep.Transfer.FailedFiles {
				failed = append(failed, file.Object)
			}
			if slices.Sort(failed); err == nil || !slices.Equal(failed, []string{"cat.db", "cat.db-wal"}) {
				t.Errorf("restore = (%+v, %v), want both named as failed", rep.Transfer, err)
			}
			if !slices.Equal(before, []string{readFile(t, pair[0]), readFile(t, pair[1]), readFile(t, pair[2])}) {
				t.Error("the database or a file beside it changed")
			}
			requireRows(t, database, "backed up", "edited", "first", "newest")
			if _, err := os.Stat(filepath.Join(c.src, RestoreHistoryDirName)); !os.IsNotExist(err) {
				t.Errorf("a file moved to the history (%v)", err)
			}
		})
	}
}

// TestSideFilesGoBackWhereTheirDatabaseCannotMove, such as a locked one.
func TestSideFilesGoBackWhereTheirDatabaseCannotMove(t *testing.T) {
	vol := &config.Volume{Name: "pics", Path: t.TempDir()}
	writeFile(t, filepath.Join(vol.Path, "cat.db-wal"), "log")
	pl := newRestorePlacer(vol, restoreRun{id: 7, inPlace: true}, RestoreOptions{})
	refused := errors.New("refused")

	err := pl.moveSideFiles("cat.db", func() error { return refused })

	if !errors.Is(err, refused) || readFile(t, filepath.Join(vol.Path, "cat.db-wal")) != "log" || len(pl.replaced) != 0 {
		t.Errorf("moveSideFiles = %v, moved %v; want the log back at its path", err, pl.replaced)
	}
}

// TestADatabaseAndItsLogBothArrive, in either order of a packed backup, which
// restores a file above the pack threshold ahead of a smaller one.
func TestADatabaseAndItsLogBothArrive(t *testing.T) {
	large := strings.Repeat("large", 100)
	for name, backup := range map[string]map[string]string{
		"the database in front": {"cat.db": large, "cat.db-wal": "log"},
		"the log in front":      {"cat.db": "rows", "cat.db-wal": large},
	} {
		for way, gone := range map[string]bool{"in place": false, "gone": true} {
			t.Run(name+"/"+way, func(t *testing.T) {
				f, _ := pushed(t, "64B", backup)
				database := filepath.Join(f.src, "cat.db")
				writeFile(t, database+"-wal", "old log")
				writeFile(t, database, "old rows")
				if gone {
					if err := os.Remove(database); err != nil {
						t.Fatal(err)
					}
				}

				rep, err := f.restore(t, RestoreOptions{InPlace: !gone, Paths: []string{"cat.db", "cat.db-wal"}})

				if err != nil {
					t.Fatalf("restore = (%+v, %v)", rep.Transfer, err)
				}
				for rel, body := range backup {
					if got := readFile(t, filepath.Join(f.src, rel)); got != body {
						t.Errorf("%s = %q, want the restored one", rel, got)
					}
				}
				history := filepath.Join(f.src, RestoreHistoryDirName, "run-"+strconv.FormatInt(rep.RunID, 10))
				if got := readFile(t, filepath.Join(history, "cat.db-wal")); got != "old log" {
					t.Errorf("the history holds the log %q", got)
				}
				if !gone && readFile(t, filepath.Join(history, "cat.db")) != "old rows" {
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
