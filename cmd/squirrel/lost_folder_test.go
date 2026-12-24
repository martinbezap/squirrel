package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/volmark"
)

// newSplitMachine indexes and syncs a machine whose photos go to "backup" and
// whose docs go only to "other", a destination of the given layout, with a
// volume that syncs nowhere and one that syncs only to a kopia repository.
// The photos are pushed first, so the index on "backup" holds no record of
// what "other" received.
func newSplitMachine(t *testing.T, layout string) lostMachine {
	t.Helper()
	m := newMachine(t, "layout = \"packed\"\n", "docs", "photos")
	body, err := os.ReadFile(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	config := strings.Replace(string(body), "sync_to = [\"backup\"]\noffload_requires = [\"backup\"]", "sync_to = [\"other\"]", 1)
	config += "\n[destinations.other]\ntype = \"local\"\nroot = \"" + m.otherDest() + "\"\nlayout = \"" + layout + "\"\n" +
		"\n[destinations.vault]\ntype = \"kopia\"\nroot = \"" + filepath.Join(m.root, "repo") + "\"\npassword = \"throwaway\"\n" +
		"\n[volumes.scratch]\npath = \"" + m.path("scratch") + "\"\n" +
		"\n[volumes.snapshots]\npath = \"" + m.path("snapshots") + "\"\nsync_to = [\"vault\"]\n"
	writeTestFile(t, m.cfgPath, config)
	if err := os.MkdirAll(m.otherDest(), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"photos", "docs"} {
		runCLI(t, "--config", m.cfgPath, "index", v)
		runCLI(t, "--config", m.cfgPath, "sync", v, "--init")
	}
	return m
}

func (m lostMachine) otherDest() string { return filepath.Join(m.root, "other-dest") }

// emptyFolder removes the volume's folder and, unless missing is wanted,
// creates it again without anything in it.
func (m lostMachine) emptyFolder(t *testing.T, volume string, missing bool) {
	t.Helper()
	if err := os.RemoveAll(m.path(volume)); err != nil {
		t.Fatal(err)
	}
	if missing {
		return
	}
	if err := os.MkdirAll(m.path(volume), 0o755); err != nil {
		t.Fatal(err)
	}
}

var folderStates = map[string]bool{"missing folder": true, "empty folder": false}

// TestRecoverNamesTheVolumesItLeavesOut: the plan and the end of a recovery
// name each volume that does not sync to the destination, and the command they
// give for one brings its files back.
func TestRecoverNamesTheVolumesItLeavesOut(t *testing.T) {
	commands := map[string]struct {
		line string
		args []string
	}{
		"packed": {"docs: run `squirrel recover --from other --execute`", []string{"recover", "--from", "other", "--execute", "--yes"}},
		"mirror": {"docs: run `squirrel restore docs --from other`", []string{"restore", "docs", "--from", "other"}},
	}
	for layout, command := range commands {
		for state, missing := range folderStates {
			t.Run(layout+" with "+state, func(t *testing.T) {
				m := newSplitMachine(t, layout)
				m.lose(t)
				if !missing {
					m.emptyFolder(t, "docs", false)
				}

				plan := runCLI(t, m.args("recover", "--from", "backup")...)
				out := runCLI(t, m.recoverArgs()...)
				checkLeftOut(t, plan, out, command.line, "scratch: it syncs nowhere", "snapshots: it syncs to vault")

				then := runCLI(t, m.args(command.args...)...)
				m.checkRestored(t, "docs")
				m.checkRestored(t, "photos")
				if strings.Contains(then, "photos: ") {
					t.Errorf("the command for docs sends the user back to photos:\n%s", then)
				}
			})
		}
	}
}

func checkLeftOut(t *testing.T, plan, out string, lines ...string) {
	t.Helper()
	_, ending, _ := strings.Cut(out, "recovery complete")
	for _, want := range lines {
		if !strings.Contains(plan, want) || !strings.Contains(ending, want) {
			t.Errorf("want %q in the plan and after the end:\n%s\n%s", want, plan, out)
		}
	}
	if strings.Contains(plan, "photos: ") {
		t.Errorf("plan lists the restored volume as left out:\n%s", plan)
	}
}

// TestRestoreBringsBackALostFolder: a folder that is missing or empty is
// restored as it is, and indexing it first records nothing as missing.
func TestRestoreBringsBackALostFolder(t *testing.T) {
	for name, missing := range folderStates {
		t.Run(name, func(t *testing.T) {
			m := newSplitMachine(t, "packed")
			m.emptyFolder(t, "docs", missing)

			out, err := runCLIExpectErr(t, "--config", m.cfgPath, "index", "docs")
			if !missing && !strings.Contains(err.Error(), "`squirrel restore docs`") {
				t.Errorf("index = %v; want it to point at restore\n%s", err, out)
			}
			runCLI(t, "--config", m.cfgPath, "restore", "docs")

			m.checkRestored(t, "docs")
			if marker, err := volmark.Read(m.path("docs")); err != nil || marker.Volume != "docs" {
				t.Errorf("marker = %+v, %v; want volume docs", marker, err)
			}
			if out := runCLI(t, "--config", m.cfgPath, "index", "docs"); !strings.Contains(out, "unchanged=2 missing=0") {
				t.Errorf("index after the restore:\n%s", out)
			}
		})
	}
}

// TestFolderHoldingOtherFilesIsLeftAlone: a folder without a marker that
// holds none of the volume's files is neither indexed nor restored into, and
// neither refusal leads to the other.
func TestFolderHoldingOtherFilesIsLeftAlone(t *testing.T) {
	m := newSplitMachine(t, "packed")
	m.emptyFolder(t, "docs", false)
	writeTestFile(t, filepath.Join(m.path("docs"), "a.txt.new"), "saved after the loss")

	if _, err := runCLIExpectErr(t, "--config", m.cfgPath, "index", "docs"); !strings.Contains(err.Error(), "move anything the folder holds elsewhere") {
		t.Errorf("index = %v", err)
	}
	out, _ := runCLIExpectErr(t, "--config", m.cfgPath, "restore", "docs", "--in-place")
	if !strings.Contains(out, "move the files elsewhere first") || strings.Contains(out, "squirrel index") {
		t.Errorf("restore refusal:\n%s", out)
	}
	if _, err := os.Lstat(filepath.Join(m.path("docs"), "a.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused restore wrote a.txt (err=%v)", err)
	}
}

// TestFailedRestoreLeavesALostFolderUnclaimed: a restore that places nothing
// keeps index refusing the folder, and works once its cause is gone.
func TestFailedRestoreLeavesALostFolderUnclaimed(t *testing.T) {
	m := newSplitMachine(t, "packed")
	m.emptyFolder(t, "docs", true)
	away := m.otherDest() + ".away"
	if err := os.Rename(m.otherDest(), away); err != nil {
		t.Fatal(err)
	}

	runCLIExpectErr(t, "--config", m.cfgPath, "restore", "docs")

	runCLIExpectErr(t, "--config", m.cfgPath, "index", "docs")
	if err := os.Rename(away, m.otherDest()); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "--config", m.cfgPath, "restore", "docs")
	m.checkRestored(t, "docs")
}

// TestStatusFlagsAMissingFolder: a volume whose folder is gone reads amber.
func TestStatusFlagsAMissingFolder(t *testing.T) {
	m := newSplitMachine(t, "packed")
	healthy := runCLI(t, "--config", m.cfgPath, "status", "docs")
	m.emptyFolder(t, "docs", true)

	out, _ := runCLIExpectErr(t, "--config", m.cfgPath, "status", "docs")

	if !strings.Contains(healthy, "[green]") {
		t.Errorf("status before the loss:\n%s", healthy)
	}
	if !strings.Contains(out, "[amber]") || !strings.Contains(out, "index: folder missing") {
		t.Errorf("status of a missing folder:\n%s", out)
	}
}
