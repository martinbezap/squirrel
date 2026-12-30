package main

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// hubFixture is a laptop that requires the machine nas before it frees a file
// of pics, and nas with its agent.
type hubFixture struct {
	t                        *testing.T
	configPath, laptop, hubs string
	hub                      *store.Store
	server                   *httptest.Server
}

func newHubFixture(t *testing.T) *hubFixture {
	t.Helper()
	dir := t.TempDir()
	f := &hubFixture{t: t, configPath: filepath.Join(dir, "config.toml"),
		laptop: filepath.Join(dir, "pics"), hubs: filepath.Join(dir, "nas-pics")}
	for _, d := range []string{f.laptop, f.hubs} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	hub, err := store.OpenWithOptions(filepath.Join(dir, "nas.db"), store.OpenOptions{NodeName: "nas"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	f.hub = hub
	srv, err := agent.New(agent.Config{Listen: "127.0.0.1:0", Token: "test-token", Version: "test",
		Live: config.NewLive(&config.Config{Volumes: map[string]*config.Volume{"pics": {Name: "pics", Path: f.hubs, Mode: mutable}}})}, hub)
	if err != nil {
		t.Fatal(err)
	}
	f.server = httptest.NewServer(srv.Handler())
	t.Cleanup(f.server.Close)
	writeTestFile(t, f.configPath, fmt.Sprintf("db = %q\nnode_name = \"lap\"\n"+
		"[volumes.pics]\npath = %q\nsync_to = [\"nas\"]\noffload_requires = [\"nas\"]\noffload_min_age = \"0s\"\n"+
		"[nodes.nas]\nendpoint = %q\nauth = { bearer = \"test-token\" }\n",
		filepath.Join(dir, "index.db"), f.laptop, f.server.URL))
	return f
}

func (f *hubFixture) run(args ...string) string {
	f.t.Helper()
	return runCLI(f.t, append([]string{"--config", f.configPath}, args...)...)
}

func (f *hubFixture) fails(args ...string) string {
	f.t.Helper()
	out, _ := runCLIExpectErr(f.t, append([]string{"--config", f.configPath}, args...)...)
	return out
}

// free writes each file on the laptop, syncs it to nas and offloads it.
func (f *hubFixture) free(names ...string) {
	f.t.Helper()
	for _, name := range names {
		writeTestFile(f.t, filepath.Join(f.laptop, name), "content of "+name)
	}
	f.run("index", "pics")
	f.run("sync", "pics")
	f.run(append([]string{"offload", "pics"}, names...)...)
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(f.laptop, name)); !os.IsNotExist(err) {
			f.t.Fatalf("offload kept %s: %v", name, err)
		}
	}
}

func (f *hubFixture) hubRemoves(name string) {
	f.t.Helper()
	if err := os.Remove(filepath.Join(f.hubs, name)); err != nil {
		f.t.Fatal(err)
	}
}

func requireContains(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(out, part) {
			t.Errorf("output lacks %q:\n%s", part, out)
		}
	}
}

func requireLacks(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(out, part) {
			t.Errorf("output has %q:\n%s", part, out)
		}
	}
}

// TestCLIVerifyNoticesAFreedFileTheHubLost: verify names the file, status on
// the laptop turns red and names it, an acknowledgement ends the alarm for
// exactly that file, a tombstone turns the laptop green, and the next loss
// raises the alarm again.
func TestCLIVerifyNoticesAFreedFileTheHubLost(t *testing.T) {
	f := newHubFixture(t)
	writeTestFile(t, filepath.Join(f.laptop, "kept.txt"), "stays on the laptop")
	f.free("a.txt")
	f.free("b.txt")
	requireContains(t, f.run("verify", "nas"), "verify nas: run=", "offloaded=2 held=2 lost=0")

	f.hubRemoves("a.txt")
	out := f.fails("verify", "nas")
	requireContains(t, out, `pics/a.txt`, "the file is gone from its disk", "ALARM nas")
	requireLacks(t, out, "b.txt")

	out = f.fails("status")
	requireContains(t, out, "pics/a.txt", "overall: red")

	requireContains(t, f.run("verify", "clear-alarm", "nas"), "nas: pics/a.txt is lost there", "nas is no longer in alarm")
	requireLacks(t, f.fails("status"), "overall: red")

	out = f.run("verify", "nas")
	requireContains(t, out, "pics/a.txt: still lost, and its alarm was cleared earlier")
	requireLacks(t, out, "ALARM")
	requireContains(t, f.fails("status"), "1 offloaded file has no proven copy (a.txt)", "overall: amber")
	requireContains(t, f.run("tombstone", "pics"), "lost at nas")
	f.run("tombstone", "pics", "a.txt")
	requireContains(t, f.run("status"), "overall: green")

	f.hubRemoves("b.txt")
	out = f.fails("verify", "nas")
	requireContains(t, out, "pics/b.txt", "ALARM nas")
	out = f.fails("status")
	requireContains(t, out, "pics/b.txt", "overall: red")
	requireLacks(t, out, "a.txt")
}
