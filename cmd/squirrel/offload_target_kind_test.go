package main

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// retargetFixture is one machine whose target "hub" the config can declare as
// a local destination or as a peer node.
type retargetFixture struct {
	t                                     *testing.T
	db, configPath, volume, root, peerURL string
}

func newRetargetFixture(t *testing.T) retargetFixture {
	t.Helper()
	dir := t.TempDir()
	f := retargetFixture{t: t, db: filepath.Join(dir, "index.db"), configPath: filepath.Join(dir, "config.toml"),
		volume: filepath.Join(dir, "pics"), root: filepath.Join(dir, "root")}
	received := filepath.Join(dir, "received")
	for _, d := range []string{f.volume, f.root, received} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	hub, err := store.OpenWithOptions(filepath.Join(dir, "hub.db"), store.OpenOptions{NodeName: "hub"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	srv, err := agent.New(agent.Config{Listen: "127.0.0.1:0", Token: "test-token", Version: "test",
		Live: config.NewLive(&config.Config{Volumes: map[string]*config.Volume{"pics": {Name: "pics", Path: received}}})}, hub)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	f.peerURL = ts.URL
	return f
}

func (f retargetFixture) declare(target string) {
	f.t.Helper()
	body := fmt.Sprintf("db = %q\nnode_name = \"lap\"\n[volumes.pics]\npath = %q\nsync_to = [\"hub\"]\noffload_requires = [\"hub\"]\n%s",
		f.db, f.volume, target)
	if err := os.WriteFile(f.configPath, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f retargetFixture) asDestination(settings ...string) {
	f.declare(fmt.Sprintf("[destinations.hub]\ntype = \"local\"\nlayout = \"packed\"\nroot = %q\n", f.root) + strings.Join(settings, ""))
}

func (f retargetFixture) asPeer(endpoint string) {
	f.declare(fmt.Sprintf("[nodes.hub]\nendpoint = %q\nauth = { bearer = \"test-token\" }\n", endpoint))
}

func (f retargetFixture) run(args ...string) string {
	f.t.Helper()
	return runCLI(f.t, append([]string{"--config", f.configPath}, args...)...)
}

// indexTwoRuns indexes a.txt and then later.txt, so a push covers a higher run
// than one made after later.txt is gone.
func (f retargetFixture) indexTwoRuns() {
	f.t.Helper()
	writeTestFile(f.t, filepath.Join(f.volume, "a.txt"), "content of a")
	f.run("index", "pics")
	writeTestFile(f.t, filepath.Join(f.volume, "later.txt"), "content added later")
	f.run("index", "pics")
}

func (f retargetFixture) dropLaterFile() {
	f.t.Helper()
	if err := os.Remove(filepath.Join(f.volume, "later.txt")); err != nil {
		f.t.Fatal(err)
	}
	f.run("index", "pics")
}

// requireUnproven checks that offload keeps a.txt and status shows no proof on
// hub.
func (f retargetFixture) requireUnproven() {
	f.t.Helper()
	out := f.run("offload", "pics", "a.txt")
	if _, err := os.Stat(filepath.Join(f.volume, "a.txt")); err != nil {
		f.t.Fatalf("offload freed a file nothing proves hub holds:\n%s", out)
	}
	if !strings.Contains(out, "a whole-volume sync to hub records the evidence here") {
		f.t.Errorf("refusal doesn't say to sync:\n%s", out)
	}
	status, _ := runCLIExpectErr(f.t, "--config", f.configPath, "status")
	var rows [][]string
	for line := range strings.SplitSeq(status, "\n") {
		if fields := strings.Fields(line); len(fields) > 2 && fields[0] == "hub" {
			rows = append(rows, fields)
		}
	}
	if len(rows) != 2 || !slices.Contains(rows[0], "no") || rows[1][2] != "unknown" {
		f.t.Errorf("status shows proof on hub:\n%s", status)
	}
	if !strings.Contains(status, "offloadable now: 0 B (0 files)") {
		f.t.Errorf("status counts a file as offloadable:\n%s", status)
	}
}

func (f retargetFixture) requireFreed() {
	f.t.Helper()
	out := f.run("offload", "pics", "a.txt")
	if _, err := os.Stat(filepath.Join(f.volume, "a.txt")); !os.IsNotExist(err) {
		f.t.Fatalf("offload after a sync kept a.txt:\n%s", out)
	}
}

// TestCLIOffloadAfterADestinationBecomesAPeer: the record of a destination
// proves nothing about a peer that takes its name, until a sync to the peer.
func TestCLIOffloadAfterADestinationBecomesAPeer(t *testing.T) {
	f := newRetargetFixture(t)
	f.asDestination()
	f.indexTwoRuns()
	f.run("sync", "pics", "--to", "hub", "--init")
	f.dropLaterFile()

	f.asPeer("http://127.0.0.1:1")
	f.requireUnproven()
	f.asPeer(f.peerURL)
	f.run("sync", "pics", "--to", "hub")
	f.requireFreed()
}

// TestCLIOffloadAfterAPeerBecomesADestination: the record of a peer proves
// nothing about a destination that takes its name, until a sync to it.
func TestCLIOffloadAfterAPeerBecomesADestination(t *testing.T) {
	f := newRetargetFixture(t)
	f.asPeer(f.peerURL)
	f.indexTwoRuns()
	f.run("sync", "pics", "--to", "hub")
	f.dropLaterFile()

	f.asDestination()
	f.requireUnproven()
	f.run("sync", "pics", "--to", "hub", "--init")
	f.requireFreed()
}

// TestCLIOffloadAsksNoKeysOfAPeer: the upload records of an encrypted
// destination, and its lost key, say nothing about a peer that takes its name.
func TestCLIOffloadAsksNoKeysOfAPeer(t *testing.T) {
	f := newRetargetFixture(t)
	key := keyFixture{t: t, configPath: f.configPath, keyPath: filepath.Join(filepath.Dir(f.configPath), "key.txt"), dbPath: f.db}
	f.asDestination("encrypted = true\n")
	key.newKeys(1)
	writeTestFile(t, filepath.Join(f.volume, "a.txt"), "content of a")
	f.run("index", "pics")
	f.run("sync", "pics", "--to", "hub", "--init")
	if err := os.Remove(key.keyPath); err != nil {
		t.Fatal(err)
	}

	f.asPeer(f.peerURL)
	f.run("sync", "pics", "--to", "hub")
	f.requireFreed()
}
