package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
)

// pullDurabilityFixture's folder with n files that the hub has too. The returned
// function runs the program with its config.
func syncedFolder(t *testing.T, n int) (folder string, squirrel func(args ...string) string) {
	t.Helper()
	return syncedFolderOf(t, mutable, n)
}

// syncedFolderOf is syncedFolder with a hub whose folder has mode.
func syncedFolderOf(t *testing.T, mode pathselect.Mode, n int) (folder string, squirrel func(args ...string) string) {
	t.Helper()
	f := newPullDurabilityFixtureOf(t, mode)
	squirrel = func(args ...string) string {
		t.Helper()
		return runCLI(t, append([]string{"--config", f.configPath}, args...)...)
	}
	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatal(err)
	}
	folder = cfg.Volumes["pics"].Path
	syncTo(t, f.configPath, "nas")
	if err := os.Mkdir(filepath.Join(folder, "trip"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		writeTestFile(t, filepath.Join(folder, fmt.Sprintf("trip/%03d.jpg", i)), fmt.Sprintf("picture %d", i))
	}
	squirrel("index", "pics")
	squirrel("sync", "pics", "--to", "nas")
	return folder, squirrel
}

// syncTo names machine as the target of the config's volume.
func syncTo(t *testing.T, configPath, machine string) {
	t.Helper()
	text, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	with := strings.Replace(string(text), "[volumes.pics]\n", fmt.Sprintf("[volumes.pics]\nsync_to = [%q]\n", machine), 1)
	if err := os.WriteFile(configPath, []byte(with), 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireSays(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
}

func TestSyncTellsOfADeletedFile(t *testing.T) {
	folder, squirrel := syncedFolder(t, 3)
	if err := os.Remove(filepath.Join(folder, "trip/001.jpg")); err != nil {
		t.Fatal(err)
	}
	squirrel("index", "pics")

	requireSays(t, squirrel("sync", "pics", "--to", "nas", "--dry-run"), "would delete trip/001.jpg on nas")
	requireSays(t, squirrel("sync", "pics", "--to", "nas"), "deleted on nas: 1", "status=success")
	if out := squirrel("sync", "pics", "--to", "nas"); strings.Contains(out, "delete") {
		t.Errorf("a sync without a deletion speaks of one:\n%s", out)
	}
}

func TestDeletionsWaitUntilAPersonConfirmsThem(t *testing.T) {
	folder, squirrel := syncedFolder(t, 60)
	for i := range 30 {
		if err := os.Remove(filepath.Join(folder, fmt.Sprintf("trip/%03d.jpg", i))); err != nil {
			t.Fatal(err)
		}
	}
	squirrel("index", "pics")
	wait := []string{"30 file(s) are gone from this machine", "`squirrel sync pics --confirm-deletions`"}

	requireSays(t, squirrel("sync", "pics", "--to", "nas"), wait...)
	out, _ := runCLIExpectErr(t, "--config", filepath.Join(filepath.Dir(folder), "config.toml"), "status")
	requireSays(t, out, append(wait, "overall: amber")...)

	requireSays(t, squirrel("sync", "pics", "--confirm-deletions", "--to", "nas"), "deleted on nas: 30")
	if out, _ := runCLIExpectErr(t, "--config", filepath.Join(filepath.Dir(folder), "config.toml"), "status"); strings.Contains(out, "--confirm-deletions") {
		t.Errorf("status still has deletions wait:\n%s", out)
	}
}

func TestConfirmingDeletionsNeedsAFolder(t *testing.T) {
	f := newPullDurabilityFixture(t)
	_, err := runCLIExpectErr(t, "--config", f.configPath, "sync", "--confirm-deletions")
	if !strings.Contains(err.Error(), "name the volume") {
		t.Errorf("err = %v, want it to ask for the volume", err)
	}
}

func TestTheAgentsRunnerCountsDeletions(t *testing.T) {
	folder, squirrel := syncedFolder(t, 3)
	if err := os.Remove(filepath.Join(folder, "trip/001.jpg")); err != nil {
		t.Fatal(err)
	}
	squirrel("index", "pics")
	root := filepath.Dir(folder)
	cfg, err := config.Load(filepath.Join(root, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(filepath.Join(root, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	rep := buildSchedulerSyncRunner(config.NewLive(cfg), s)(t.Context(), cfg.Volumes["pics"], "nas")

	if rep.Err != nil || rep.Deleted != 1 || rep.Removed != 0 {
		t.Errorf("sync = %+v, want one deletion on the hub", rep)
	}
}

func TestIndexNamesWhatAnArchiveBringsBack(t *testing.T) {
	folder, squirrel := syncedFolderOf(t, pathselect.Mode{Name: pathselect.ModeArchive}, 24)
	for i := range 22 {
		writeTestFile(t, filepath.Join(folder, fmt.Sprintf("trip/%03d.jpg", i)), "another picture")
	}
	removeFile(t, filepath.Join(folder, "trip/022.jpg"))
	if err := os.Rename(filepath.Join(folder, "trip/023.jpg"), filepath.Join(folder, "kitten.jpg")); err != nil {
		t.Fatal(err)
	}

	requireSays(t, squirrel("index", "pics"),
		"Edited: trip/000.jpg, trip/001.jpg,",
		"trip/019.jpg and 2 more. The next sync brings the originals back and keeps your versions beside them. `squirrel replace` then makes one the archived version.\n",
		"Missing: trip/022.jpg. The next sync brings them back. To delete them for good, run `squirrel delete pics <file>`.\n",
		"Renamed: trip/023.jpg to kitten.jpg. The next sync takes the old names away everywhere.\n")
}
