package sqlitefiles_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/sqlitefiles"
	"github.com/mbertschler/squirrel/sqlitefiles/sqlitefilestest"
)

// requireInUse requires that the database at path is in use for the reason which
// holds want, or in none at all where want is empty.
func requireInUse(t *testing.T, path, want string) {
	t.Helper()
	switch err := sqlitefiles.InUse(path, path); {
	case want == "" && err != nil:
		t.Errorf("%s is in use: %v", filepath.Base(path), err)
	case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
		t.Errorf("%s: %v, want %q", filepath.Base(path), err, want)
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func database(t *testing.T, mode string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cat.db")
	sqlitefilestest.Make(t, path, mode, "first")
	return path
}

// TestAProgramWithAWalDatabaseHasIt from its first statement to its close, also
// while it is idle.
func TestAProgramWithAWalDatabaseHasIt(t *testing.T) {
	path := database(t, "wal")
	program := sqlitefilestest.Open(t, path)
	requireInUse(t, path, "")
	program.Run("select count(*) from r")
	requireInUse(t, path, "a program has it open")
	program.Close()
	requireInUse(t, path, "")
}

// TestATransactionIsSeenByItsLock: until the commit the journal starts with zero
// bytes, and only the lock tells.
func TestATransactionIsSeenByItsLock(t *testing.T) {
	for _, mode := range []string{"delete", "persist"} {
		t.Run(mode, func(t *testing.T) {
			path := database(t, mode)
			program := sqlitefilestest.Open(t, path)
			program.Run("begin immediate", "insert into r values('second')")
			journal, err := os.ReadFile(path + "-journal")
			if err != nil || len(journal) == 0 || journal[0] != 0 {
				t.Fatalf("journal of %d bytes, %v, want one which starts with a zero byte", len(journal), err)
			}
			requireInUse(t, path, "a program has it open")
			program.Run("commit")
			requireInUse(t, path, "")
		})
	}
}

// TestASavedJournalInPersistModeStartsWithZero, so it holds nothing.
func TestASavedJournalInPersistModeStartsWithZero(t *testing.T) {
	path := database(t, "persist")
	journal, err := os.ReadFile(path + "-journal")
	if err != nil || len(journal) == 0 || journal[0] != 0 {
		t.Fatalf("journal of %d bytes, %v, want one which starts with a zero byte", len(journal), err)
	}
	requireInUse(t, path, "")
}

// TestWhatACrashLeftHoldsWrites, until a program has opened and closed the database.
func TestWhatACrashLeftHoldsWrites(t *testing.T) {
	path := database(t, "wal")
	program := sqlitefilestest.Open(t, path)
	program.Run("insert into r values('late')")
	program.Kill()
	requireInUse(t, path, "cat.db-wal holds writes")

	next := sqlitefilestest.Open(t, path)
	next.Run("select count(*) from r")
	next.Close()
	requireInUse(t, path, "")
}

func TestWhatLiesBesideADatabase(t *testing.T) {
	cases := map[string]struct{ suffix, body, want string }{
		"an empty log":          {"-wal", "", ""},
		"a log with content":    {"-wal", "7", "-wal holds writes"},
		"a zeroed journal":      {"-journal", "\x00\x00journal", ""},
		"a hot journal":         {"-journal", "\xd9journal", "-journal holds writes"},
		"shared memory alone":   {"-shm", "7", ""},
		"a file of no database": {"-backup", "7", ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cat.db")
			write(t, path, "no database")
			write(t, path+c.suffix, c.body)
			requireInUse(t, path, c.want)
		})
	}
}

func TestWhatCannotBeReadCountsAsInUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cat.db")
	write(t, path, "no database")
	write(t, path+"-wal", "")
	if err := sqlitefiles.InUse(path+".gone", path); err == nil {
		t.Error("a database which can't be opened is not in use")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	write(t, path+"-journal", "\x00")
	if err := os.Chmod(path+"-journal", 0); err != nil {
		t.Fatal(err)
	}
	requireInUse(t, path, "-journal holds writes")
}

// TestNamesWhichLeaveNoRoomForASideFile, and folders named like one, hold nothing.
func TestNamesWhichLeaveNoRoomForASideFile(t *testing.T) {
	long := filepath.Join(t.TempDir(), strings.Repeat("x", 255))
	write(t, long, "a file")
	requireInUse(t, long, "")

	path := filepath.Join(t.TempDir(), "cat")
	write(t, path, "a file")
	for _, suffix := range []string{"-wal", "-journal"} {
		if err := os.Mkdir(path+suffix, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	requireInUse(t, path, "")
	requireInUse(t, filepath.Join(long, "below-a-file"), "")
}

func TestSideFiles(t *testing.T) {
	there := map[string]bool{"a/cat.db": true}
	for rel, want := range map[string]bool{
		"a/cat.db": false, "a/cat.db-wal": true, "a/cat.db-shm": true, "a/cat.db-journal": true,
		"alone-wal": true, "alone-shm": true, "trip-journal": false, "cat.db-journal": false, "-wal/cat": false,
	} {
		if got := sqlitefiles.SideFile(rel, there); got != want {
			t.Errorf("SideFile(%q) = %v, want %v", rel, got, want)
		}
	}
}
