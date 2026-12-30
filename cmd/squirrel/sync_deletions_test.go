package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/agent"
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

// TestStatusNamesWhatAnArchiveBringsBackAfterTheAgentIndexed, at the light and the
// exit code it had before.
func TestStatusNamesWhatAnArchiveBringsBackAfterTheAgentIndexed(t *testing.T) {
	folder, squirrel := syncedFolderOf(t, pathselect.Mode{Name: pathselect.ModeArchive}, 3)
	configPath := filepath.Join(filepath.Dir(folder), "config.toml")
	writeTestFile(t, filepath.Join(folder, "trip/000.jpg"), "another picture")
	removeFile(t, filepath.Join(folder, "trip/001.jpg"))
	before, beforeErr := statusOf(t, configPath)

	runAgentUntilIndexed(t, configPath)

	after, afterErr := statusOf(t, configPath)
	const line = "  1 edited file and 1 missing in this archive, such as trip/000.jpg: the next sync brings the originals back" +
		" and keeps your version of the edited one beside it. `squirrel index pics` names them.\n"
	requireSays(t, after, line)
	if strings.Contains(before, "in this archive") || fmt.Sprint(beforeErr) != fmt.Sprint(afterErr) ||
		before[strings.LastIndex(before, "overall:"):] != after[strings.LastIndex(after, "overall:"):] {
		t.Errorf("before the index run (%v):\n%s\nafter it (%v):\n%s", beforeErr, before, afterErr, after)
	}
	conflict, _ := runCLIExpectErr(t, "--config", configPath, "sync", "pics", "--to", "nas")
	requireSays(t, conflict, "conflict trip/000.jpg")
	squirrel("index", "pics")
	if out, _ := statusOf(t, configPath); strings.Contains(out, "in this archive") {
		t.Errorf("the line stands after the sync:\n%s", out)
	}
}

// statusOf is what `status` prints, and the error that carries its exit code.
func statusOf(t *testing.T, configPath string) (string, error) {
	t.Helper()
	isolateConfig(t)
	var out bytes.Buffer
	root := newRootCmd()
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"--config", configPath, "status"})
	err := root.Execute()
	return out.String(), err
}

// runAgentUntilIndexed runs the agent's scheduler until it has indexed pics.
func runAgentUntilIndexed(t *testing.T, configPath string) {
	t.Helper()
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Volumes["pics"].IndexEvery = time.Nanosecond
	s, err := store.Open(filepath.Join(filepath.Dir(configPath), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v, err := s.GetVolumeByName(t.Context(), "pics")
	if err != nil {
		t.Fatal(err)
	}
	lastIndex := func() int64 {
		run, err := s.LatestSuccessfulIndexRun(t.Context(), v.ID)
		if err != nil {
			t.Fatal(err)
		}
		return run.ID
	}
	srv, err := agent.New(agent.Config{Token: "test-token", Version: "test", Live: config.NewLive(cfg), SchedulerTick: 10 * time.Millisecond}, s)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	before, done := lastIndex(), make(chan error, 1)
	go func() { done <- srv.RunSchedulers(ctx) }()
	for end := time.Now().Add(time.Minute); lastIndex() == before && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil || lastIndex() == before {
		t.Fatalf("the agent ran no index: %v", err)
	}
}
