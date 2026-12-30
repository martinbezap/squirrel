package main

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
)

func TestAFolderWithoutAModeStaysBehindAlone(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"lap/docs", "lap/pics", "hub/docs", "hub/pics", "disk"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	hubVolumes := func(pics pathselect.Mode) *config.Config {
		return &config.Config{Path: "hub.toml", Volumes: map[string]*config.Volume{
			"docs": {Name: "docs", Path: filepath.Join(root, "hub/docs"), Mode: mutable},
			"pics": {Name: "pics", Path: filepath.Join(root, "hub/pics"), Mode: pics},
		}}
	}
	live := config.NewLive(hubVolumes(mutable))
	hub, err := store.OpenWithOptions(filepath.Join(root, "hub.db"), store.OpenOptions{NodeName: "hub"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	srv, err := agent.New(agent.Config{Listen: "127.0.0.1:0", Token: "test-token", Version: "test", Live: live}, hub)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	configPath := writeCheckConfig(t, fmt.Sprintf("node_name = \"lap\"\ndb = %q\n"+
		"[volumes.docs]\npath = %q\nsync_to = [\"hub\"]\n"+
		"[volumes.pics]\npath = %q\nsync_to = [\"hub\", \"disk\"]\n"+
		"[destinations.disk]\ntype = \"local\"\nformat = \"mirror\"\nroot = %q\n"+
		"[nodes.hub]\nendpoint = %q\nauth = { bearer = \"test-token\" }\n",
		filepath.Join(root, "index.db"), filepath.Join(root, "lap/docs"), filepath.Join(root, "lap/pics"),
		filepath.Join(root, "disk"), ts.URL))
	squirrel := func(args ...string) string {
		t.Helper()
		return runCLI(t, append([]string{"--config", configPath}, args...)...)
	}
	writeTestFile(t, filepath.Join(root, "lap/pics/cat.jpg"), "a cat")
	squirrel("index", "pics")
	squirrel("index", "docs")
	squirrel("sync", "pics", "--to", "disk", "--init")
	squirrel("sync", "pics", "--to", "hub")

	live.Store(hubVolumes(pathselect.Mode{}))
	writeTestFile(t, filepath.Join(root, "lap/pics/dog.jpg"), "a dog")
	writeTestFile(t, filepath.Join(root, "lap/docs/plan.txt"), "a plan")
	squirrel("index", "pics")
	squirrel("index", "docs")
	out, _ := runCLIExpectErr(t, "--config", configPath, "sync")
	requireSays(t, out, "hub has no mode for pics. Add `mode = \"archive\"`", "[volumes.pics]", "hub.toml",
		"Nothing was sent or fetched", "docs → hub  status=success", "pics → disk  status=success")
	requireFile(t, filepath.Join(root, "hub/docs/plan.txt"), true)
	requireFile(t, filepath.Join(root, "hub/pics/dog.jpg"), false)

	removeFile(t, filepath.Join(root, "lap/pics/cat.jpg"))
	requireSays(t, squirrel("restore", "pics", "cat.jpg", "--from", "hub", "--in-place"), "status=success")
	requireFile(t, filepath.Join(root, "lap/pics/cat.jpg"), true)
	out, _ = runCLIExpectErr(t, "--config", configPath, "status")
	requireSays(t, out, "pics", "docs", "overall: ")
}
