package sync

import (
	"strconv"
	"strings"
	"testing"
)

// TestRestoreSaysWhatItReplaced pins that a restore into the folder, from a
// mirror or a packed destination, counts the files on disk it replaced and
// names where the old ones are.
func TestRestoreSaysWhatItReplaced(t *testing.T) {
	t.Run("mirror", func(t *testing.T) {
		f := setupMirrorFixtureOn(t, localBackend)
		f.write(t, "a.txt", "alpha")
		f.write(t, "b.txt", "beta")
		f.index(t)
		f.mustPush(t)
		f.write(t, "b.txt", "local edit")

		rep, err := f.restore(t, f.store, RestoreOptions{InPlace: true})

		requireReplacedWarning(t, rep, err, 1)
	})
	t.Run("packed", func(t *testing.T) {
		f, _ := pushed(t, "1B", map[string]string{"a.txt": "alpha", "b.txt": "beta"})
		f.write(t, "a.txt", "local edit")
		f.write(t, "b.txt", "another local edit")

		rep, err := f.restore(t, RestoreOptions{InPlace: true})

		requireReplacedWarning(t, rep, err, 2)
	})
}

func requireReplacedWarning(t *testing.T, rep Report, err error, files int) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	want := "replaced or moved away " + strconv.Itoa(files) + " file(s) on disk; the old ones are in " +
		RestoreHistoryDirName + "/run-" + strconv.FormatInt(rep.RunID, 10) + "/"
	if got := strings.Join(rep.Warnings, "\n"); got != want {
		t.Errorf("warnings = %q, want %q", got, want)
	}
}
