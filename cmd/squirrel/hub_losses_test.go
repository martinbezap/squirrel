package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// hubAndLaptop is syncedFolder with the hub's side of it as well.
type hubAndLaptop struct {
	folder, hubFolder string
	laptop, hub       func(args ...string) string
	hubConfig         string
}

func newHubAndLaptop(t *testing.T, files int) hubAndLaptop {
	t.Helper()
	folder, laptop := syncedFolder(t, files)
	root := filepath.Dir(folder)
	h := hubAndLaptop{folder: folder, hubFolder: filepath.Join(root, "recv", "pics"), laptop: laptop,
		hubConfig: filepath.Join(root, "hub.toml")}
	config := fmt.Sprintf("db = %q\n\n[volumes.pics]\npath = %q\n", filepath.Join(root, "recv.db"), h.hubFolder)
	writeTestFile(t, h.hubConfig, config)
	h.hub = func(args ...string) string {
		t.Helper()
		return runCLI(t, append([]string{"--config", h.hubConfig}, args...)...)
	}
	h.hub("index", "pics")
	return h
}

func (h hubAndLaptop) hubStatus(t *testing.T) string {
	t.Helper()
	isolateConfig(t)
	var out strings.Builder
	root := newRootCmd()
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"--config", h.hubConfig, "status"})
	_ = root.Execute()
	return out.String()
}

func requireSaysNothingOfALoss(t *testing.T, out string) {
	t.Helper()
	if strings.Contains(out, "files lost") || strings.Contains(out, "gone from this disk") {
		t.Errorf("the output speaks of a loss:\n%s", out)
	}
}

func requireFile(t *testing.T, path string, want bool) {
	t.Helper()
	if _, err := os.Stat(path); (err == nil) != want {
		t.Errorf("%s is there = %t, want %t", path, err == nil, want)
	}
}

func removeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func TestAFileRemovedOnTheHubComesBackAndStaysReported(t *testing.T) {
	h := newHubAndLaptop(t, 3)
	removeFile(t, filepath.Join(h.hubFolder, "trip/001.jpg"))

	requireSays(t, h.hub("index", "pics"), "missing=1",
		"warning: files of pics are gone from this disk without `squirrel delete`: \"trip/001.jpg\".")
	h.laptop("sync", "pics", "--to", "nas")
	requireFile(t, filepath.Join(h.hubFolder, "trip/001.jpg"), true)
	h.hub("index", "pics")
	requireSays(t, h.hubStatus(t), "nas: files lost", `"pics/trip/001.jpg"`, "`squirrel verify clear-alarm nas`", "overall: red")

	removeFile(t, filepath.Join(h.hubFolder, "trip/002.jpg"))
	requireSays(t, h.hub("index", "pics"), "trip/002.jpg")
	requireSays(t, h.hubStatus(t), `"pics/trip/001.jpg" and 1 more`)

	requireSays(t, h.hub("verify", "clear-alarm", "nas"), "nas is no longer in alarm")
	requireSaysNothingOfALoss(t, h.hubStatus(t))
}

func TestAFileRenamedOnTheHubIsNoLoss(t *testing.T) {
	h := newHubAndLaptop(t, 2)
	if err := os.Rename(filepath.Join(h.hubFolder, "trip/001.jpg"), filepath.Join(h.hubFolder, "cat.jpg")); err != nil {
		t.Fatal(err)
	}

	requireSaysNothingOfALoss(t, h.hub("index", "pics"))
	requireSaysNothingOfALoss(t, h.hubStatus(t))
}

func TestAFileDeletedOnTheLaptopIsNoLossOnTheHub(t *testing.T) {
	h := newHubAndLaptop(t, 2)
	removeFile(t, filepath.Join(h.folder, "trip/001.jpg"))
	h.laptop("index", "pics")
	h.laptop("sync", "pics", "--to", "nas")

	requireFile(t, filepath.Join(h.hubFolder, "trip/001.jpg"), false)
	requireSaysNothingOfALoss(t, h.hub("index", "pics"))
	requireSaysNothingOfALoss(t, h.hubStatus(t))
}

func TestAHubFolderThatIsAwayLosesNothing(t *testing.T) {
	h := newHubAndLaptop(t, 2)
	if err := os.Rename(h.hubFolder, h.hubFolder+"-away"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(h.hubFolder, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, command := range [][]string{{"index", "pics"}, {"delete", "pics", "trip"}} {
		_, err := runCLIExpectErr(t, append([]string{"--config", h.hubConfig}, command...)...)
		requireSays(t, err.Error(), "marker")
	}
	requireSaysNothingOfALoss(t, h.hubStatus(t))
	h.laptop("index", "pics")
	requireFile(t, filepath.Join(h.folder, "trip/001.jpg"), true)
}

func TestDeleteOnTheHubReachesTheLaptopAndCanBeUndone(t *testing.T) {
	h := newHubAndLaptop(t, 3)

	requireSays(t, h.hub("delete", "pics", "trip", "--dry-run"), "would delete  trip/000.jpg", "would delete  trip/002.jpg")
	requireFile(t, filepath.Join(h.hubFolder, "trip/000.jpg"), true)

	out := h.hub("delete", "pics", "trip")
	requireSays(t, out, "deleted  trip/000.jpg", "3 file(s) of pics deleted here", "&& squirrel index pics")
	requireFile(t, filepath.Join(h.hubFolder, "trip"), false)
	requireSaysNothingOfALoss(t, h.hub("index", "pics"))
	requireSaysNothingOfALoss(t, h.hubStatus(t))
	h.laptop("sync", "pics", "--to", "nas")
	requireFile(t, filepath.Join(h.folder, "trip/000.jpg"), false)

	kept, err := filepath.Glob(filepath.Join(h.hubFolder, ".squirrel-history", "run-*", "trip", "000.jpg"))
	if err != nil || len(kept) != 1 {
		t.Fatalf("history copies = %q, %v", kept, err)
	}
	content, err := os.ReadFile(kept[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(h.hubFolder, "trip"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(h.hubFolder, "trip/000.jpg"), string(content))
	h.hub("index", "pics")
	h.laptop("sync", "pics", "--to", "nas")
	requireFile(t, filepath.Join(h.folder, "trip/000.jpg"), true)
	requireFile(t, filepath.Join(h.folder, "trip/001.jpg"), false)
}

func TestDeleteLeavesWhatIsNotTheListedFile(t *testing.T) {
	h := newHubAndLaptop(t, 3)
	writeTestFile(t, filepath.Join(h.hubFolder, "trip/000.jpg"), "changed on the hub")
	removeFile(t, filepath.Join(h.hubFolder, "trip/001.jpg"))

	out, err := runCLIExpectErr(t, "--config", h.hubConfig, "delete", "pics", "trip/000.jpg", "trip/001.jpg", "nothing.jpg")

	requireSays(t, out, "left  trip/000.jpg", "left  trip/001.jpg", "nothing.jpg: the index of pics has no file there")
	requireSays(t, err.Error(), "3 of the named files or paths were not deleted")
	requireFile(t, filepath.Join(h.hubFolder, "trip/000.jpg"), true)
}

func TestDeleteKeepsOffABusyFolderAndRecordsItsRun(t *testing.T) {
	h := newHubAndLaptop(t, 2)
	s, err := store.Open(filepath.Join(filepath.Dir(h.folder), "recv.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v, err := s.GetVolumeByName(t.Context(), "pics")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := s.LockVolume(v.ID)
	if err != nil {
		t.Fatal(err)
	}

	_, err = runCLIExpectErr(t, "--config", h.hubConfig, "delete", "pics", "trip")
	requireSays(t, err.Error(), "an index run or a sync is writing into it")
	requireFile(t, filepath.Join(h.hubFolder, "trip/000.jpg"), true)
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	h.hub("delete", "pics", "trip")

	runs, err := s.ListRuns(t.Context(), store.ListRunsOpts{Limit: 1, Descending: true})
	if err != nil {
		t.Fatal(err)
	}
	if r := runs[0]; r.Kind != store.RunKindAudit || r.Status != store.RunStatusSuccess || r.FileCount != 2 {
		t.Errorf("run = %+v, want a successful audit run of 2 files", r)
	}
	requireSays(t, h.hub("runs"), "audit")
	trail, err := s.ListRunAudit(t.Context(), runs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if trail[0].Transition != store.TransitionDelete || trail[0].Operator.String == "" {
		t.Errorf("audit trail = %+v, want a delete entry with its operator", trail)
	}
}

func TestDeleteOnALaptopGoesThroughTheHub(t *testing.T) {
	h := newHubAndLaptop(t, 3)
	writeTestFile(t, filepath.Join(h.folder, "trip/001.jpg"), "edited since the index run")
	config := filepath.Join(filepath.Dir(h.folder), "config.toml")

	requireSays(t, h.laptop("delete", "--dry-run", "pics", "trip/000.jpg"), "would delete on nas  trip/000.jpg")
	requireFile(t, filepath.Join(h.hubFolder, "trip/000.jpg"), true)
	out, err := runCLIExpectErr(t, "--config", config, "delete", "pics", "trip/000.jpg", "trip/001.jpg")

	requireSays(t, out, "left  trip/001.jpg: it has changed here since the last index run",
		"deleted on nas  trip/000.jpg", "nas keeps them in the history of the folder", "deleted here, as on another machine: 1")
	requireSays(t, err.Error(), "1 of the named files or paths were not deleted")
	requireFile(t, filepath.Join(h.folder, "trip/000.jpg"), false)
	requireFile(t, filepath.Join(h.hubFolder, "trip/000.jpg"), false)
	requireFile(t, filepath.Join(h.folder, "trip/001.jpg"), true)
	requireFile(t, filepath.Join(h.hubFolder, "trip/001.jpg"), true)
}

func TestDeleteOnALaptopWithoutItsHubChangesNothing(t *testing.T) {
	h := newHubAndLaptop(t, 2)
	config := filepath.Join(filepath.Dir(h.folder), "config.toml")
	text, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, config, regexp.MustCompile(`endpoint = ".*"`).ReplaceAllString(string(text), `endpoint = "http://127.0.0.1:1"`))

	_, err = runCLIExpectErr(t, "--config", config, "delete", "pics", "trip")

	requireSays(t, err.Error(), "delete on nas: post /v1/sync/delete")
	requireFile(t, filepath.Join(h.folder, "trip/000.jpg"), true)
	requireFile(t, filepath.Join(h.hubFolder, "trip/000.jpg"), true)
}

func TestDeleteNeedsAHub(t *testing.T) {
	isolateConfig(t)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "pics"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "pics", "cat.jpg"), "a cat")
	config := filepath.Join(root, "config.toml")
	writeTestFile(t, config, fmt.Sprintf("db = %q\n\n[volumes.pics]\npath = %q\n", filepath.Join(root, "index.db"), filepath.Join(root, "pics")))
	runCLI(t, "--config", config, "index", "pics")

	_, err := runCLIExpectErr(t, "--config", config, "delete", "pics", "cat.jpg")

	requireSays(t, err.Error(), "syncs to no other machine", "delete the files as usual")
	requireFile(t, filepath.Join(root, "pics", "cat.jpg"), true)
}

func TestARemovedFileIsNoLossOnAMachineThatIsNoHub(t *testing.T) {
	h := newHubAndLaptop(t, 2)
	removeFile(t, filepath.Join(h.folder, "trip/001.jpg"))

	requireSaysNothingOfALoss(t, h.laptop("index", "pics"))
}

func TestASyncSaysWhatItsScanFoundLost(t *testing.T) {
	h := newHubAndLaptop(t, 2)
	receiveOnce(t, filepath.Join(filepath.Dir(h.folder), "index.db"), "pics")
	removeFile(t, filepath.Join(h.folder, "trip/001.jpg"))
	writeTestFile(t, filepath.Join(h.hubFolder, "new.jpg"), "made on the hub")
	h.hub("index", "pics")

	requireSays(t, h.laptop("sync", "pics", "--to", "nas"),
		"warning: files of pics are gone from this disk without `squirrel delete`: \"trip/001.jpg\"")
}

// receiveOnce records that another machine has synced the volume to this one.
func receiveOnce(t *testing.T, dbPath, volume string) {
	t.Helper()
	ctx := t.Context()
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v, err := s.GetVolumeByName(ctx, volume)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := s.GetOrCreatePeerNode(ctx, "desktop", "peer://desktop", false)
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.BeginPeerSyncRun(ctx, v.ID, peer.ID, 1, "desktop")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, run, store.RunStatusSuccess, "", 0); err != nil {
		t.Fatal(err)
	}
}
