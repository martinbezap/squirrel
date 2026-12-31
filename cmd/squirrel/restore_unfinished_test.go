package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/volmark"
)

// destinationFormats are a mirror and a packed destination, each with what holds
// the files of docs in it.
var destinationFormats = map[string]struct {
	settings string
	files    []string
}{
	"mirror": {"format = \"mirror\"\n", []string{"docs/a.txt", "docs/sub"}},
	"packed": {"format = \"encrypted\"\n", []string{"packs"}},
}

// withReplacedDisk is a synced machine whose folder keeps the marker and has
// lost its files.
func withReplacedDisk(t *testing.T, destSettings string) lostMachine {
	t.Helper()
	m := newMachine(t, destSettings, "docs")
	m.indexAndSync(t, "--init")
	for _, rel := range []string{"a.txt", filepath.Join("sub", "b.txt")} {
		if err := os.Remove(filepath.Join(m.path("docs"), rel)); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

func (m lostMachine) run(args ...string) []string {
	return append([]string{"--config", m.cfgPath}, args...)
}

func requireUnfinishedFrom(t *testing.T, folder, want string) {
	t.Helper()
	got, err := volmark.UnfinishedRestore(folder)
	if err != nil || got != want {
		t.Fatalf("UnfinishedRestore = %q, %v; want %q", got, err, want)
	}
}

// makeUnreadable takes every permission from the files at and under the paths,
// until the returned function gives them back.
func makeUnreadable(t *testing.T, root string, paths []string) (readable func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	chmod := func(mode os.FileMode) {
		for _, p := range paths {
			err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(p)), func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				return os.Chmod(path, mode)
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	chmod(0)
	t.Cleanup(func() { chmod(0o644) })
	return func() { chmod(0o644) }
}

// TestARestoreThatCannotReadTheDestinationKeepsWaiting: index and status name
// the unfinished restore, and the same restore finishes it.
func TestARestoreThatCannotReadTheDestinationKeepsWaiting(t *testing.T) {
	for name, format := range destinationFormats {
		t.Run(name, func(t *testing.T) {
			m := withReplacedDisk(t, format.settings)
			readable := makeUnreadable(t, m.dest, format.files)
			restore := m.run("restore", "docs", "--in-place")
			const finish = "squirrel restore docs --from backup --in-place"

			_, failed := runCLIExpectErr(t, restore...)
			indexed := runCLI(t, m.run("index", "docs")...)
			status, _ := runAnyway(m.run("status"))

			requireUnfinishedFrom(t, m.path("docs"), "backup")
			wantContains(t, failed.Error(), unfinishedRestoreWarning)
			wantContains(t, indexed, "missing=0", "restore of docs is unfinished", finish)
			wantContains(t, status, "restore of docs is unfinished", finish)

			readable()
			runCLI(t, restore...)

			requireUnfinishedFrom(t, m.path("docs"), "")
			m.checkRestored(t, "docs")
		})
	}
}

// TestARestoreFromADestinationWithoutTheFilesStopsWaiting: the files stay to
// restore, from a destination which has them again.
func TestARestoreFromADestinationWithoutTheFilesStopsWaiting(t *testing.T) {
	for name, format := range destinationFormats {
		t.Run(name, func(t *testing.T) {
			m := withReplacedDisk(t, format.settings)
			putBack := holdBack(t, m.dest, format.files...)
			restore := m.run("restore", "docs", "--in-place")

			out, _ := runCLIExpectErr(t, restore...)
			indexed := runCLI(t, m.run("index", "docs")...)

			requireUnfinishedFrom(t, m.path("docs"), "")
			wantContains(t, out, "the restore no longer waits for them")
			wantContains(t, indexed, "missing=0")

			putBack()
			runCLI(t, restore...)
			m.checkRestored(t, "docs")
		})
	}
}

// TestOnlyARestoreOfTheWholeFolderInPlaceWaits sets nothing for a dry run, named
// files or another folder.
func TestOnlyARestoreOfTheWholeFolderInPlaceWaits(t *testing.T) {
	for name, args := range map[string][]string{
		"dry run":     {"--in-place", "--dry-run"},
		"named files": {"a.txt", "--in-place"},
		"elsewhere":   {"--to"},
	} {
		t.Run(name, func(t *testing.T) {
			m := withReplacedDisk(t, "format = \"mirror\"\n")
			if args[0] == "--to" {
				args = append(args, t.TempDir())
			}
			makeUnreadable(t, m.dest, destinationFormats["mirror"].files)

			_, _ = runAnyway(m.run(append([]string{"restore", "docs"}, args...)...))

			requireUnfinishedFrom(t, m.path("docs"), "")
		})
	}
}
