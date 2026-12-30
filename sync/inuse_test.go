package sync

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/sqlitefiles/sqlitefilestest"
	"github.com/mbertschler/squirrel/store"
)

const lateRow = "insert into r values('late row')"

// sharedDatabase is a pair whose machines all have cat.db with the row "first".
func sharedDatabase(t *testing.T, mode string) (f *fleet, laptop, desktop *machine) {
	t.Helper()
	f, laptop, desktop = pair(t)
	sqlitefilestest.Make(t, laptop.path("cat.db"), mode, "first")
	laptop.syncs(t)
	desktop.syncs(t)
	return f, laptop, desktop
}

// editsDatabase adds a row to cat.db and syncs, as a program does which then
// closes.
func (m *machine) editsDatabase(t *testing.T) {
	t.Helper()
	program := sqlitefilestest.Open(t, m.path("cat.db"))
	program.Run("insert into r values('from desktop')")
	program.Close()
	m.syncs(t)
}

func requireRows(t *testing.T, path string, want ...string) {
	t.Helper()
	if got := sqlitefilestest.Rows(t, path); !slices.Equal(got, want) {
		t.Errorf("%s holds %q, want %q", path, got, want)
	}
}

func requireDatabaseLeft(t *testing.T, left []FailedFile, why string) {
	t.Helper()
	if len(left) != 1 || left[0].Object != "cat.db" || !strings.Contains(left[0].Message, why) {
		t.Errorf("left = %+v, want cat.db for %q", left, why)
	}
}

// TestASyncLeavesADatabaseInUseAlone and names it. What the program saves then is
// in the database, and once it has closed, both versions meet as a conflict.
func TestASyncLeavesADatabaseInUseAlone(t *testing.T) {
	cases := map[string]struct {
		mode  string
		holds []string
		saves string
	}{
		"a log, and idle":         {"wal", []string{"select count(*) from r"}, lateRow},
		"a transaction":           {"delete", []string{"begin immediate", lateRow}, "commit"},
		"a transaction, kept log": {"persist", []string{"begin immediate", lateRow}, "commit"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := sharedDatabase(t, c.mode)
			desktop.editsDatabase(t)
			program := sqlitefilestest.Open(t, laptop.path("cat.db"))
			program.Run(c.holds...)
			laptop.index(t)

			rep := laptop.sync(t, Options{})

			if rep.Status != store.RunStatusPartial || len(rep.Fetch.Replaced) != 0 {
				t.Errorf("sync = %s, replaced %q", rep.Status, rep.Fetch.Replaced)
			}
			requireDatabaseLeft(t, rep.Fetch.Left, "a program has it open")
			program.Run(c.saves)
			requireRows(t, laptop.path("cat.db"), "first", "late row")
			requireRows(t, f.hub.path("cat.db"), "first", "from desktop")

			program.Close()
			laptop.meets(t)
			laptop.syncs(t)
			desktop.syncs(t)
			copied := conflictCopy("laptop")
			for _, m := range []*machine{f.hub, laptop, desktop} {
				requireRows(t, m.path("cat.db"), "first", "from desktop")
				requireRows(t, m.path(copied), "first", "late row")
			}
		})
	}
}

func conflictCopy(machine string) string {
	return strings.TrimSuffix(ownName("cat", machine), ".txt") + ".db"
}

// TestAnIdleProgramWithoutALogFindsItsDatabaseReplaced: the edit arrives, and the
// program's next save fails.
func TestAnIdleProgramWithoutALogFindsItsDatabaseReplaced(t *testing.T) {
	_, laptop, desktop := sharedDatabase(t, "delete")
	desktop.editsDatabase(t)
	program := sqlitefilestest.Open(t, laptop.path("cat.db"))
	program.Run("select count(*) from r")

	laptop.syncs(t)

	if said := program.Try(lateRow); !strings.HasPrefix(said, "error: ") {
		t.Errorf("the late save said %q, want an error", said)
	}
	requireRows(t, laptop.path("cat.db"), "first", "from desktop")
}

func TestASyncRemovesNoDatabaseInUse(t *testing.T) {
	_, laptop, desktop := sharedDatabase(t, "wal")
	desktop.remove(t, "cat.db")
	desktop.syncs(t)
	program := sqlitefilestest.Open(t, laptop.path("cat.db"))
	program.Run("select count(*) from r")
	laptop.index(t)

	rep := laptop.sync(t, Options{})

	requireDatabaseLeft(t, rep.Deletions.Staying, "a program has it open")
	requireRows(t, laptop.path("cat.db"), "first")
	program.Close()
	laptop.syncs(t)
	laptop.requireNothing(t, "cat.db")
}

// TestAConflictLeavesADatabaseInUseAtItsName: the program has written its changes
// into the database, so that the push sends them.
func TestAConflictLeavesADatabaseInUseAtItsName(t *testing.T) {
	f, laptop, desktop := sharedDatabase(t, "wal")
	desktop.editsDatabase(t)
	program := sqlitefilestest.Open(t, laptop.path("cat.db"))
	program.Run(lateRow, "pragma wal_checkpoint(truncate)")
	laptop.index(t)

	var listed []int
	for range 3 {
		rep := laptop.sync(t, Options{})
		if c := rep.NodeConflicts; len(c) != 1 || c[0].Renamed || !strings.Contains(c[0].Why, "a program has it open") {
			t.Fatalf("conflicts = %+v, want one which stays at its name", c)
		}
		if _, err := laptop.store.GetByPath(context.Background(), laptop.volumeID(t), "cat.db"); err != nil {
			t.Errorf("cat.db after the sync: %v, want it still listed", err)
		}
		laptop.index(t)
		rows, err := laptop.store.ListHistoryByPath(context.Background(), laptop.volumeID(t), "cat.db")
		if err != nil {
			t.Fatal(err)
		}
		listed = append(listed, len(rows))
	}

	if listed[2] != listed[0] {
		t.Errorf("the index has %v rows for cat.db after each sync, want no more after the third than after the first", listed)
	}
	requireRows(t, laptop.path("cat.db"), "first", "late row")
	program.Close()
	laptop.index(t)
	laptop.sync(t, Options{})
	laptop.syncs(t)
	desktop.syncs(t)
	for _, m := range []*machine{f.hub, laptop, desktop} {
		requireRows(t, m.path("cat.db"), "first", "from desktop")
		requireRows(t, m.path(conflictCopy("laptop")), "first", "late row")
	}
}

// TestAProgramWhichOpensADatabaseWhileItMovesKeepsIt: the second look, by the
// renamed file, sees the program.
func TestAProgramWhichOpensADatabaseWhileItMovesKeepsIt(t *testing.T) {
	_, laptop, desktop := sharedDatabase(t, "wal")
	desktop.editsDatabase(t)
	var program *sqlitefilestest.Program
	beforeRename = func() {
		program = sqlitefilestest.Open(t, laptop.path("cat.db"))
		program.Run("select count(*) from r")
	}
	t.Cleanup(func() { beforeRename = func() {} })
	laptop.index(t)

	rep := laptop.sync(t, Options{})

	if program == nil {
		t.Fatal("nothing was about to move")
	}
	requireDatabaseLeft(t, rep.Fetch.Left, "a program has it open")
	program.Run(lateRow)
	requireRows(t, laptop.path("cat.db"), "first", "late row")
}

func TestNothingArrivesBesideALogWithWrites(t *testing.T) {
	_, laptop, desktop := pair(t)
	laptop.write(t, "cat.db-wal", "what a crash left")
	sqlitefilestest.Make(t, desktop.path("cat.db"), "delete", "first")
	desktop.syncs(t)
	laptop.index(t)

	rep := laptop.sync(t, Options{})

	requireDatabaseLeft(t, rep.Fetch.Left, "cat.db-wal holds writes")
	laptop.requireNothing(t, "cat.db")
	laptop.write(t, "cat.db-wal", "")
	laptop.syncs(t)
	requireRows(t, laptop.path("cat.db"), "first")
}

// TestSideFilesStayOnTheirMachine: no push sends them, also not as a deletion,
// and no machine takes a -wal or -shm file which the hub has of its own.
func TestSideFilesStayOnTheirMachine(t *testing.T) {
	f, laptop, desktop := pair(t)
	for _, rel := range []string{"cat.db", "cat.db-wal", "cat.db-shm", "cat.db-journal", "notes-journal"} {
		laptop.write(t, rel, "\x00"+rel)
	}
	f.hub.adds(t, "dog.db-wal", "\x00log")
	f.hub.adds(t, "dog.db-shm", "shared memory")
	laptop.syncs(t)
	desktop.syncs(t)

	travels := map[string]string{"plan.txt": "plan", "cat.db": "\x00cat.db", "notes-journal": "\x00notes-journal"}
	requireEverywhere(t, travels, desktop)
	requireEverywhere(t, map[string]string{"plan.txt": "plan", "cat.db": "\x00cat.db", "notes-journal": "\x00notes-journal",
		"dog.db-wal": "\x00log", "dog.db-shm": "shared memory"}, f.hub)

	laptop.write(t, "dog.db-wal", "\x00log")
	laptop.syncs(t)
	if _, err := agent.Delete(context.Background(), f.hub.store, f.hub.vol, agent.DeleteOptions{Paths: []string{"dog.db-wal"}, Operator: "test"}); err != nil {
		t.Fatal(err)
	}
	laptop.syncs(t)
	laptop.requireContent(t, "dog.db-wal", "\x00log")
}

// TestARestoreFromAMachineAsksForNoLog, which the hub never got. A journal which
// the index lists is asked for, and reported as the hub lacks it.
func TestARestoreFromAMachineAsksForNoLog(t *testing.T) {
	f, laptop, _ := pair(t)
	for _, rel := range []string{"cat.db", "cat.db-wal", "cat.db-shm", "cat.db-journal"} {
		laptop.write(t, rel, "\x00"+rel)
	}
	laptop.syncs(t)
	for _, rel := range []string{"plan.txt", "cat.db", "cat.db-wal", "cat.db-shm", "cat.db-journal"} {
		laptop.remove(t, rel)
	}

	rep, _ := RestoreFromNode(t.Context(), laptop.store, laptop.vol, f.node, RestoreOptions{InPlace: true})

	if failed := rep.Transfer.FailedFiles; len(failed) != 1 || failed[0].Object != "cat.db-journal" {
		t.Errorf("failed = %+v, want the journal alone", failed)
	}
	laptop.requireFiles(t, map[string]string{"plan.txt": "plan", "cat.db": "\x00cat.db"})
}
