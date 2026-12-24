package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/volmark"
)

// lostMachine is one machine's volumes and index, synced to a native local
// mirror that outlives it.
type lostMachine struct {
	cfgPath string
	home    string
	dest    string
	newDB   string
	volumes []string
}

// loseMachine indexes and syncs the volumes in one sync invocation, then
// deletes everything the machine held, leaving the config and the
// destination.
func loseMachine(t *testing.T, volumes ...string) lostMachine {
	t.Helper()
	return loseMachineAfter(t, "", nil, volumes...)
}

// loseMachineAfter is loseMachine with extra settings for the destination,
// and beforeLoss run on the synced machine.
func loseMachineAfter(t *testing.T, destSettings string, beforeLoss func(lostMachine), volumes ...string) lostMachine {
	t.Helper()
	root := t.TempDir()
	m := lostMachine{
		home:    filepath.Join(root, "machine"),
		dest:    filepath.Join(root, "dest"),
		newDB:   filepath.Join(root, "new-machine", "index.db"),
		volumes: volumes,
	}
	if err := os.MkdirAll(m.dest, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "node_name = \"thisnode\"\n" +
		"db = \"" + filepath.Join(m.home, "index.db") + "\"\n\n" +
		"[destinations.backup]\ntype = \"local\"\nroot = \"" + m.dest + "\"\n" + destSettings
	for _, v := range volumes {
		if err := os.MkdirAll(filepath.Join(m.path(v), "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(m.path(v), "a.txt"), v+" alpha")
		writeTestFile(t, filepath.Join(m.path(v), "sub", "b.txt"), v+" beta")
		body += "\n[volumes." + v + "]\npath = \"" + m.path(v) + "\"\nsync_to = [\"backup\"]\noffload_requires = [\"backup\"]\n"
	}
	m.cfgPath = writeCheckConfig(t, body)
	for _, v := range volumes {
		runCLI(t, "--config", m.cfgPath, "index", v)
	}
	runCLI(t, "--config", m.cfgPath, "sync", "--init")
	if beforeLoss != nil {
		beforeLoss(m)
	}
	if err := os.RemoveAll(m.home); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m lostMachine) path(volume string) string { return filepath.Join(m.home, volume) }

// args prefixes a command line with the new machine's config and index.
func (m lostMachine) args(args ...string) []string {
	return append([]string{"--config", m.cfgPath, "--db", m.newDB}, args...)
}

func (m lostMachine) recoverArgs() []string {
	return m.args("recover", "--from", "backup", "--execute", "--yes")
}

func (m lostMachine) checkRestored(t *testing.T, volume string) {
	t.Helper()
	m.checkTree(t, volume, m.path(volume))
}

// checkTree asserts that dir holds every file the volume had.
func (m lostMachine) checkTree(t *testing.T, volume, dir string) {
	t.Helper()
	for rel, want := range map[string]string{"a.txt": volume + " alpha", "sub/b.txt": volume + " beta"} {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil || string(got) != want {
			t.Errorf("%s/%s = %q, %v; want %q", volume, rel, got, err, want)
		}
	}
}

// TestRecoverOnANewMachine: with only the config, one recover run brings
// back every file of every volume, whether its folder is missing or empty,
// and an index that records each volume's sync, so the next one goes through.
func TestRecoverOnANewMachine(t *testing.T) {
	m := loseMachine(t, "docs", "photos")
	t.Setenv("TMPDIR", "/nonexistent")
	if err := os.MkdirAll(m.path("photos"), 0o755); err != nil {
		t.Fatal(err)
	}

	out := runCLI(t, m.recoverArgs()...)

	if !strings.Contains(out, "recovery complete") {
		t.Errorf("recovery did not complete:\n%s", out)
	}
	for _, v := range m.volumes {
		m.checkRestored(t, v)
		marker, err := volmark.Read(m.path(v))
		if err != nil || marker.Volume != v || marker.Node != "thisnode" {
			t.Errorf("%s marker = %+v, %v; want volume %s of node thisnode", v, marker, err, v)
		}
	}
	runCLI(t, m.args("sync")...)
}

// TestRecoverBringsBackOffloadedFiles: the index a new machine recovers
// holds files offloaded on the lost one, and recover brings them back like
// the rest, as does a restore filtered by the node they came from. "docs"
// is offloaded whole and "photos" in part.
func TestRecoverBringsBackOffloadedFiles(t *testing.T) {
	for _, tc := range []struct{ name, destSettings string }{
		{"mirror", ""},
		{"packed", "layout = \"packed\"\npack_threshold = \"10B\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := loseMachineAfter(t, tc.destSettings, func(m lostMachine) {
				runCLI(t, "--config", m.cfgPath, "offload", "docs", ".")
				runCLI(t, "--config", m.cfgPath, "offload", "photos", "sub")
				for _, gone := range []string{"docs/a.txt", "docs/sub/b.txt", "photos/sub/b.txt"} {
					if _, err := os.Stat(filepath.Join(m.home, gone)); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("%s was not offloaded (err=%v)", gone, err)
					}
				}
				runCLI(t, "--config", m.cfgPath, "sync")
			}, "docs", "photos")

			runCLI(t, m.recoverArgs()...)

			for _, v := range m.volumes {
				m.checkRestored(t, v)
				scratch := t.TempDir()
				runCLI(t, m.args("restore", v, "--from", "thisnode", "--to", scratch)...)
				m.checkTree(t, v, scratch)
			}
		})
	}
}

// TestRecoverRefusesAnOccupiedFolder: a folder recover may not claim stops
// phase 2 before any folder is created or any volume restored.
func TestRecoverRefusesAnOccupiedFolder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		file   string
		body   string
		reason string
	}{
		{"files without a marker", "mine.txt", "keep me", "holds mine.txt"},
		{"marker of another volume", volmark.MarkerName, `{"volume":"music"}`, `names "music"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := loseMachine(t, "docs", "photos")
			if err := os.MkdirAll(m.path("photos"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(m.path("photos"), tc.file), tc.body)

			out, err := runCLIExpectErr(t, m.recoverArgs()...)

			if !strings.Contains(err.Error(), tc.reason) || !strings.Contains(err.Error(), "photos") {
				t.Errorf("error = %v; want it to name photos and say %q", err, tc.reason)
			}
			if strings.Contains(out, "restoring ") {
				t.Errorf("a volume was restored before the refusal:\n%s", out)
			}
			if _, err := os.Stat(m.path("docs")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("docs folder was created before the refusal (err=%v)", err)
			}
			entries, err := os.ReadDir(m.path("photos"))
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			got, err := os.ReadFile(filepath.Join(m.path("photos"), tc.file))
			if !slices.Equal(names, []string{tc.file}) || err != nil || string(got) != tc.body {
				t.Errorf("photos = %v with %q (%v); want it untouched", names, got, err)
			}

			if err := os.Remove(filepath.Join(m.path("photos"), tc.file)); err != nil {
				t.Fatal(err)
			}
			runCLI(t, m.recoverArgs()...)
			m.checkRestored(t, "docs")
			m.checkRestored(t, "photos")
		})
	}
}

// TestRecoverFailedVolumeIsFinishedWithRestore pins the advice recover gives
// when a restore fails halfway: a second recover run is refused at the first
// restored volume, and `restore` finishes the failed volume and the rest.
func TestRecoverFailedVolumeIsFinishedWithRestore(t *testing.T) {
	m := loseMachine(t, "docs", "music", "photos")
	copyOnDest := filepath.Join(m.dest, "music", "sub", "b.txt")
	writeTestFile(t, copyOnDest, "damaged")

	_, err := runCLIExpectErr(t, m.recoverArgs()...)
	for _, want := range []string{"restore music", "squirrel restore <volume> --from backup", "--in-place"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v; want it to mention %q", err, want)
		}
	}
	writeTestFile(t, copyOnDest, "music beta")

	_, err = runCLIExpectErr(t, m.recoverArgs()...)
	if !strings.Contains(err.Error(), "restore docs") {
		t.Errorf("second run error = %v; want a refusal at docs", err)
	}

	runCLI(t, m.args("restore", "music", "--from", "backup", "--in-place")...)
	runCLI(t, m.args("restore", "photos", "--from", "backup")...)
	for _, v := range m.volumes {
		m.checkRestored(t, v)
	}
}
