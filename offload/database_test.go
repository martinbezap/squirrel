package offload

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/sqlitefiles/sqlitefilestest"
	"github.com/mbertschler/squirrel/store"
)

// TestOffloadPicksNoSideFile, also not where one is named.
func TestOffloadPicksNoSideFile(t *testing.T) {
	s, root := setupStore(t), t.TempDir()
	for _, name := range []string{"cat.db", "cat.db-shm", "notes-journal"} {
		writeFile(t, filepath.Join(root, name), "content of "+name)
	}
	for _, empty := range []string{"cat.db-wal", "cat.db-journal"} {
		writeFile(t, filepath.Join(root, empty), "")
	}
	volume := indexVolume(t, s, root)
	seedVector(t, s, testVolume(t, s).ID, "t1", selfNode(t, s).ID, volume.RunID)
	opts := requireT1(holdsAll("t1"))
	opts.Paths = []string{"."}

	rep, err := Offload(context.Background(), s, root, opts)

	if err != nil || rep.Offloaded != 2 {
		t.Fatalf("offload = %+v, %v, want cat.db and notes-journal", rep, err)
	}
	mustBeGone(t, filepath.Join(root, "cat.db"))
	mustBeGone(t, filepath.Join(root, "notes-journal"))
	for _, side := range []string{"cat.db-wal", "cat.db-shm", "cat.db-journal"} {
		mustExist(t, filepath.Join(root, side))
	}
}

// TestOffloadLeavesADatabaseInUseAlone and says why.
func TestOffloadLeavesADatabaseInUseAlone(t *testing.T) {
	s, root := setupStore(t), t.TempDir()
	path := filepath.Join(root, "cat.db")
	sqlitefilestest.Make(t, path, "wal", "first")
	volume := indexVolume(t, s, root)
	recordPush(t, s, testVolume(t, s).ID, "t1")
	seedVector(t, s, testVolume(t, s).ID, "t1", selfNode(t, s).ID, volume.RunID)
	program := sqlitefilestest.Open(t, path)
	program.Run("select count(*) from r")
	opts := requireT1(holdsAll("t1"))
	opts.Paths = []string{"cat.db"}

	rep, err := Offload(context.Background(), s, root, opts)

	if res := oneResult(t, rep, "cat.db", OutcomeDrift); err != nil || !strings.Contains(res.Detail, "a program has it open") {
		t.Errorf("offload = %q, %v", res.Detail, err)
	}
	mustExist(t, path)
	if row := rowAt(t, s, testVolume(t, s).ID, "cat.db"); row.Status != store.StatusPresent {
		t.Errorf("row = %s, want present", row.Status)
	}
	program.Close()
	if rep, err := Offload(context.Background(), s, root, opts); err != nil || rep.Offloaded != 1 {
		t.Errorf("offload after the close = %+v, %v", rep, err)
	}
}

// TestOffloadKeepsADatabaseWhoseWritesLieBesideIt: a crash left them, and
// nobody has a lock.
func TestOffloadKeepsADatabaseWhoseWritesLieBesideIt(t *testing.T) {
	s, root := pushedToT1(t, "cat.db", "cat.db-wal")

	rep, err := Offload(context.Background(), s, root, requireT1(holdsAll("t1")))

	res := oneResult(t, rep, "cat.db", OutcomeDrift)
	if err != nil || res.Detail != "cat.db-wal holds writes which the database may lack" {
		t.Errorf("offload = %q, %v", res.Detail, err)
	}
	mustExist(t, filepath.Join(root, "cat.db"))
}
