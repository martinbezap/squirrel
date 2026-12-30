package sync

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// databaseFiles are two databases that programs had open during the backup. The
// empty files share one content, which a packed destination restores once.
var databaseFiles = map[string]string{
	"db/blank.txt":         "",
	"db/edited.db":         "old rows",
	"db/edited.db-journal": "old journal",
	"db/edited.db-shm":     "old shared memory",
	"db/edited.db-wal":     "old changes",
	"db/same.db":           "same rows",
	"db/same.db-shm":       "",
	"db/same.db-wal":       "same changes",
	"db/shut.db":           "shut rows",
	"db/shut.db-wal":       "",
}

// backedUpDatabases pushes databaseFiles, and then lets the programs close them:
// their side files are gone, and edited.db holds newer rows.
func backedUpDatabases(t *testing.T, setup func(t *testing.T) namedCase) namedCase {
	t.Helper()
	c := setup(t)
	for rel, body := range databaseFiles {
		writeFile(t, filepath.Join(c.src, rel), body)
	}
	c.index(t)
	c.push(t)
	for rel := range databaseFiles {
		if _, side := databaseOf(rel); side {
			if err := os.Remove(filepath.Join(c.src, rel)); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeFile(t, filepath.Join(c.src, "db", "edited.db"), "newer rows")
	return c
}

func databasesUnder(t *testing.T, root string) map[string]string {
	t.Helper()
	got := contentsUnder(t, root)
	maps.DeleteFunc(got, func(rel, _ string) bool { return !strings.HasPrefix(rel, "db/") })
	return got
}

func TestRestoreLeavesOutTheSideFilesOfANewerDatabase(t *testing.T) {
	for name, setup := range namedCases() {
		t.Run(name, func(t *testing.T) {
			c := backedUpDatabases(t, setup)

			c.inBothRuns(t, []string{"db"}, func(rep Report, err error) {
				if err == nil || rep.Transfer.Errors != 4 || rep.Transfer.Transferred != 3 {
					t.Errorf("restore = (%+v, %v), want edited.db and its three side files failed and the other three restored", rep.Transfer, err)
				}
				for _, failed := range rep.Transfer.FailedFiles {
					if _, side := databaseOf(failed.Object); side && !strings.Contains(failed.Message, "it belongs to edited.db") {
						t.Errorf("%s: %q, want its database named", failed.Object, failed.Message)
					}
				}
			})

			want := maps.Clone(databaseFiles)
			maps.DeleteFunc(want, func(rel, _ string) bool { return strings.HasPrefix(rel, "db/edited.db-") })
			want["db/edited.db"] = "newer rows"
			if got := databasesUnder(t, c.src); !maps.Equal(got, want) {
				t.Errorf("the folder holds %q, want %q", got, want)
			}
		})
	}
}

func TestRestoreOfASideFileAloneLeavesItOutBesideItsDatabase(t *testing.T) {
	for name, setup := range namedCases() {
		t.Run(name, func(t *testing.T) {
			c := backedUpDatabases(t, setup)

			c.inBothRuns(t, []string{"db/edited.db-wal"}, func(rep Report, err error) {
				if err == nil || rep.Transfer.Errors != 1 || rep.Transfer.Transferred != 0 {
					t.Errorf("restore = (%+v, %v), want it left out", rep.Transfer, err)
				}
			})
			if _, err := os.Lstat(filepath.Join(c.src, "db", "edited.db-wal")); !os.IsNotExist(err) {
				t.Errorf("edited.db-wal is there (%v)", err)
			}
		})
	}
}

func TestRestoreBringsADatabaseBackWithItsSideFiles(t *testing.T) {
	for name, setup := range namedCases() {
		for way, opts := range map[string]RestoreOptions{
			"gone":     {Paths: []string{"db"}},
			"in place": {Paths: []string{"db"}, InPlace: true},
		} {
			t.Run(name+"/"+way, func(t *testing.T) {
				c := backedUpDatabases(t, setup)
				if way == "gone" {
					if err := os.Remove(filepath.Join(c.src, "db", "edited.db")); err != nil {
						t.Fatal(err)
					}
				}

				rep, err := c.restore(t, opts)

				if err != nil {
					t.Fatalf("restore = (%+v, %v)", rep.Transfer, err)
				}
				if got := databasesUnder(t, c.src); !maps.Equal(got, databaseFiles) {
					t.Errorf("the folder holds %q, want %q", got, databaseFiles)
				}
			})
		}
	}
}

// A mirror restores offloaded files first, and a side file still comes after its
// database.
func TestMirrorRestoreJudgesAnOffloadedSideFileAfterItsDatabase(t *testing.T) {
	f := setupMirrorFixtureOn(t, localBackend)
	f.write(t, "same.db", "same rows")
	f.write(t, "same.db-wal", "same changes")
	f.index(t)
	f.mustPush(t)
	ctx := context.Background()
	v, err := f.store.GetVolumeByName(ctx, f.pair.Volume.Name)
	if err != nil {
		t.Fatal(err)
	}
	row, err := f.store.GetByPath(ctx, v.ID, "same.db-wal")
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := f.store.BeginOffloadRunIfClear(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.MarkOffloaded(ctx, v.ID, "same.db-wal", row.ContentID, run); err != nil {
		t.Fatal(err)
	}
	f.remove(t, filepath.Join(f.src, "same.db-wal"))

	rep, err := f.restore(t, f.store, RestoreOptions{Paths: []string{"same.db", "same.db-wal"}})

	if err != nil || rep.Transfer.Transferred != 1 || rep.AlreadyCorrect != 1 {
		t.Fatalf("restore = (%+v, %v), want the side file back beside its database", rep.Transfer, err)
	}
}
