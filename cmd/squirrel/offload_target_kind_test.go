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
	// docs, when set, is the path of a second volume.
	docs string
}

func newRetargetFixture(t *testing.T) retargetFixture {
	t.Helper()
	dir := t.TempDir()
	f := retargetFixture{t: t, db: filepath.Join(dir, "index.db"), configPath: filepath.Join(dir, "config.toml"),
		volume: filepath.Join(dir, "pics"), root: filepath.Join(dir, "root")}
	received, receivedDocs := filepath.Join(dir, "received"), filepath.Join(dir, "received-docs")
	for _, d := range []string{f.volume, f.root, received, receivedDocs} {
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
		Live: config.NewLive(&config.Config{Volumes: map[string]*config.Volume{
			"pics": {Name: "pics", Path: received, Mode: mutable}, "docs": {Name: "docs", Path: receivedDocs, Mode: mutable},
		}})}, hub)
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
	body := fmt.Sprintf("db = %q\nnode_name = \"lap\"\n[volumes.pics]\npath = %q\nsync_to = [\"hub\"]\noffload_requires = [\"hub\"]\noffload_min_age = \"0s\"\n%s",
		f.db, f.volume, target)
	if f.docs != "" {
		body += fmt.Sprintf("[volumes.docs]\npath = %q\nsync_to = [\"hub\"]\noffload_requires = [\"hub\"]\noffload_min_age = \"0s\"\n", f.docs)
	}
	if err := os.WriteFile(f.configPath, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f retargetFixture) asDestination() {
	f.asFormat("encrypted")
}

func (f retargetFixture) asFormat(format string) {
	f.declare(fmt.Sprintf("[destinations.hub]\ntype = \"local\"\nformat = %q\nroot = %q\n", format, f.root))
	key := filepath.Join(filepath.Dir(f.configPath), "key.txt")
	if _, err := os.Stat(key); format == "encrypted" && os.IsNotExist(err) {
		giveCheckedTestKey(f.t, f.configPath)
	}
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
	if !strings.Contains(out, "never pushed the volume to hub itself") {
		f.t.Errorf("refusal doesn't say the volume never went there:\n%s", out)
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
	f.asDestination()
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

// addAndSync writes a file into volume, indexes it and syncs it to hub.
func (f retargetFixture) addAndSync(volume, dir, name string, syncArgs ...string) {
	f.t.Helper()
	writeTestFile(f.t, filepath.Join(dir, name), "content of "+volume+"/"+name)
	f.run("index", volume)
	f.run(append([]string{"sync", volume, "--to", "hub"}, syncArgs...)...)
}

func (f retargetFixture) requireOffloads(volume, dir, name string) {
	f.t.Helper()
	out := f.run("offload", volume, name)
	if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
		f.t.Fatalf("offload kept %s/%s:\n%s", volume, name, out)
	}
}

// TestCLISyncTwoVolumesAfterAPeerBecomesADestination: the syncs to a peer
// count for no destination that takes its name, so each volume makes its first
// push there.
func TestCLISyncTwoVolumesAfterAPeerBecomesADestination(t *testing.T) {
	for _, format := range []string{"encrypted", "mirror"} {
		t.Run(format, func(t *testing.T) {
			f := newRetargetFixture(t)
			f.docs = filepath.Join(filepath.Dir(f.volume), "docs")
			if err := os.MkdirAll(f.docs, 0o755); err != nil {
				t.Fatal(err)
			}
			f.asPeer(f.peerURL)
			f.addAndSync("pics", f.volume, "a.txt")
			f.addAndSync("docs", f.docs, "b.txt")

			f.asFormat(format)
			f.run("sync", "pics", "--to", "hub", "--init")
			f.run("verify", "hub")
			out, err := runCLIExpectErr(t, "--config", f.configPath, "sync", "docs", "--to", "hub")
			if err == nil || !strings.Contains(out+err.Error(), "re-run with --init to bootstrap") {
				t.Errorf("first sync without --init: %v\n%s", err, out)
			}
			f.run("sync", "docs", "--to", "hub", "--init")
			f.requireOffloads("pics", f.volume, "a.txt")
			f.requireOffloads("docs", f.docs, "b.txt")
		})
	}
}

// TestCLISyncAfterADestinationWasAPeerForAWhile: a destination keeps its own
// history while its name belongs to a peer.
func TestCLISyncAfterADestinationWasAPeerForAWhile(t *testing.T) {
	for _, format := range []string{"encrypted", "mirror"} {
		t.Run(format, func(t *testing.T) {
			f := newRetargetFixture(t)
			f.asFormat(format)
			f.addAndSync("pics", f.volume, "a.txt", "--init")
			f.asPeer(f.peerURL)
			f.addAndSync("pics", f.volume, "b.txt")
			f.asFormat(format)
			out := f.run("offload", "pics", "a.txt")
			if _, err := os.Stat(filepath.Join(f.volume, "a.txt")); err != nil || !strings.Contains(out, "a whole-volume sync to hub records the evidence here") {
				t.Fatalf("offload on the peer's record: %v\n%s", err, out)
			}
			f.addAndSync("pics", f.volume, "c.txt")
			f.requireOffloads("pics", f.volume, "c.txt")
		})
	}
}

// TestCLIStatusNeverSyncedAfterAPeerBecomesADestination: status shows no last
// sync for a destination that only the peer of its name has had.
func TestCLIStatusNeverSyncedAfterAPeerBecomesADestination(t *testing.T) {
	f := newRetargetFixture(t)
	f.asPeer(f.peerURL)
	f.addAndSync("pics", f.volume, "a.txt")

	f.asDestination()
	status, _ := runCLIExpectErr(t, "--config", f.configPath, "status")
	if strings.Contains(status, "overall: green") {
		t.Errorf("status is green:\n%s", status)
	}
	for line := range strings.SplitSeq(status, "\n") {
		if fields := strings.Fields(line); len(fields) > 2 && fields[0] == "hub" {
			if !strings.Contains(line, "never") {
				t.Errorf("status shows a last sync to hub:\n%s", status)
			}
			return
		}
	}
	t.Errorf("status has no row of hub:\n%s", status)
}

// TestCLIRestoreFromADestinationThatWasAPeer: the peer stays in the index, and
// --from names the destination the config declares.
func TestCLIRestoreFromADestinationThatWasAPeer(t *testing.T) {
	f := newRetargetFixture(t)
	f.asPeer(f.peerURL)
	f.addAndSync("pics", f.volume, "a.txt")
	f.asDestination()
	f.addAndSync("pics", f.volume, "b.txt", "--init")

	target := filepath.Join(t.TempDir(), "restored")
	f.run("restore", "pics", "--from", "hub", "--to", target)
	if _, err := os.Stat(filepath.Join(target, "a.txt")); err != nil {
		t.Fatalf("restore from hub: %v", err)
	}
}

// TestCLIOffloadRefusesANameGoneFromTheConfig: the target and its sync_to are
// taken out, and its name stays in offload_requires. The whole offload is
// refused, whether the name was a node or a disk.
func TestCLIOffloadRefusesANameGoneFromTheConfig(t *testing.T) {
	before := map[string]func(retargetFixture){
		"a node": func(f retargetFixture) {
			f.asPeer(f.peerURL)
			f.addAndSync("pics", f.volume, "a.txt")
		},
		"a disk": func(f retargetFixture) {
			f.asDestination()
			f.addAndSync("pics", f.volume, "a.txt", "--init")
		},
	}
	for was, sendThere := range before {
		t.Run(was, func(t *testing.T) {
			f := newRetargetFixture(t)
			sendThere(f)

			f.gone()
			for _, args := range [][]string{{"a.txt"}, {"a.txt", "--dry-run"}} {
				out, err := runCLIExpectErr(t, append([]string{"--config", f.configPath, "offload", "pics"}, args...)...)
				want := `offload_requires target "hub" is declared neither as a destination nor as a node, so nothing is freed`
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("offload %v: %v\n%s", args, err, out)
				}
			}
			if _, err := os.Stat(filepath.Join(f.volume, "a.txt")); err != nil {
				t.Errorf("offload freed a file on the proof of a name the config doesn't declare: %v", err)
			}
			if runs := f.run("runs"); strings.Contains(runs, "offload") {
				t.Errorf("a refused offload opened a run:\n%s", runs)
			}
		})
	}
}

// gone declares the volume with hub still required and nothing else of it.
func (f retargetFixture) gone() {
	f.t.Helper()
	body := fmt.Sprintf("db = %q\nnode_name = \"lap\"\n[volumes.pics]\npath = %q\noffload_requires = [\"hub\"]\n", f.db, f.volume)
	if err := os.WriteFile(f.configPath, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// TestCLIOffloadKeepsFileDeletedOnTheHub: the command asks the node it syncs to,
// and keeps a file that is gone from the node's disk.
func TestCLIOffloadKeepsFileDeletedOnTheHub(t *testing.T) {
	f := newRetargetFixture(t)
	f.asPeer(f.peerURL)
	f.addAndSync("pics", f.volume, "a.txt")
	if err := os.Remove(filepath.Join(filepath.Dir(f.volume), "received", "a.txt")); err != nil {
		t.Fatal(err)
	}

	out := f.run("offload", "pics", "a.txt")
	if _, err := os.Stat(filepath.Join(f.volume, "a.txt")); err != nil {
		t.Fatalf("offload freed a file that hub no longer has:\n%s", out)
	}
	if !strings.Contains(out, "hub no longer has this file as this machine sent it") {
		t.Errorf("refusal doesn't say hub lacks the file:\n%s", out)
	}
}
