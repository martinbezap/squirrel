package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/store"
)

// otherTarget declares the target "other", which may keep its files under dir.
type otherTarget func(t *testing.T, dir string) string

func otherDestination(settings string) otherTarget {
	return func(_ *testing.T, dir string) string {
		return "\n[destinations.other]\n" + localVault(nil, dir) + settings
	}
}

func otherOnSFTP(t *testing.T, dir string) string {
	return "\n[destinations.other]\n" + sftpVault(t, dir) +
		"layout = \"packed\"\nencrypted = false\nhash_algo = \"sha256\"\n"
}

func otherPeer(t *testing.T, dir string) string {
	t.Helper()
	received := filepath.Join(dir, "docs")
	if err := os.MkdirAll(received, 0o755); err != nil {
		t.Fatal(err)
	}
	hub, err := store.OpenWithOptions(filepath.Join(dir, "hub.db"), store.OpenOptions{NodeName: "other"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	srv, err := agent.New(agent.Config{Listen: "127.0.0.1:0", Token: "test-token", Version: "test",
		Live: config.NewLive(&config.Config{Volumes: map[string]*config.Volume{"docs": {Name: "docs", Path: received}}})}, hub)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return fmt.Sprintf("\n[nodes.other]\nendpoint = %q\nauth = { bearer = \"test-token\" }\n", ts.URL)
}

// newMachineWithOther is newMachine with a second target, "other", that the
// volume syncs to before backup, so that the index on backup records what
// other holds. requires is the volume's offload_requires.
func newMachineWithOther(t *testing.T, other otherTarget, requires string) lostMachine {
	t.Helper()
	m := newMachine(t, "layout = \"mirror\"\n", "docs")
	dir := filepath.Join(m.root, "other")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	const backupOnly = "sync_to = [\"backup\"]\noffload_requires = [\"backup\"]\n"
	withOther := strings.Replace(string(body), backupOnly,
		"sync_to = [\"other\", \"backup\"]\noffload_requires = "+requires+"\n", 1)
	writeTestFile(t, m.cfgPath, withOther+other(t, dir))
	return m
}

// renewalCommands are the commands recover's output names for the target, as
// arguments of the command line.
func renewalCommands(t *testing.T, out, target string) [][]string {
	t.Helper()
	var commands [][]string
	for line := range strings.SplitSeq(out, "\n") {
		if !strings.HasPrefix(line, "  "+target+": ") {
			continue
		}
		for _, quoted := range regexp.MustCompile("`squirrel ([^`]+)`").FindAllStringSubmatch(line, -1) {
			commands = append(commands, strings.Fields(quoted[1]))
		}
	}
	if len(commands) == 0 {
		t.Fatalf("no command named to renew the proof about %s:\n%s", target, out)
	}
	return commands
}

// onDisk lists which of the volume's two first files are on disk.
func (m lostMachine) onDisk(t *testing.T, volume string) []string {
	t.Helper()
	var out []string
	for _, name := range []string{"a.txt", "sub/b.txt"} {
		switch _, err := os.Stat(filepath.Join(m.path(volume), filepath.FromSlash(name))); {
		case err == nil:
			out = append(out, name)
		case !os.IsNotExist(err):
			t.Fatal(err)
		}
	}
	return out
}

// otherStatusRows returns the fields of other's rows in `status`, the grid's
// and then the fleet's, the whole output and the command's error.
func (m lostMachine) otherStatusRows(t *testing.T) ([][]string, string, error) {
	t.Helper()
	isolateConfig(t)
	out, err := runAnyway(m.args("status"))
	var rows [][]string
	for line := range strings.SplitSeq(out, "\n") {
		if fields := strings.Fields(line); len(fields) > 3 && fields[0] == "other" {
			rows = append(rows, fields)
		}
	}
	if len(rows) != 2 {
		t.Fatalf("status has %d rows of other:\n%s", len(rows), out)
	}
	return rows, out, err
}

func runAnyway(args []string) (string, error) {
	var buf strings.Builder
	root := newRootCmd()
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs(args)
	err := root.Execute()
	return buf.String(), err
}

// otherKinds are the kinds of target whose proof can free a file.
var otherKinds = []struct {
	name      string
	other     otherTarget
	encrypted bool
}{
	{name: "packed", other: otherDestination("layout = \"packed\"\n")},
	{name: "encrypted", other: otherDestination("layout = \"packed\"\nencrypted = true\n"), encrypted: true},
	{name: "mirror", other: otherDestination("layout = \"mirror\"\n")},
	{name: "sftp with a hash command", other: otherOnSFTP},
	{name: "peer", other: otherPeer},
}

// recoverWithOther pushes to both targets, loses the machine and recovers it
// from backup, and returns what recover printed.
func recoverWithOther(t *testing.T, other otherTarget, requires string, encrypted bool) (lostMachine, string) {
	t.Helper()
	m := newMachineWithOther(t, other, requires)
	var kit string
	if encrypted {
		useFakeTerminal(t)
		kit = m.newKey(t)
	}
	m.indexAndSync(t, "--init")
	m.lose(t)
	if encrypted {
		if err := os.WriteFile(keys.Path(m.cfgPath), []byte(kit), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return m, runCLI(t, m.recoverArgs()...)
}

// TestOffloadAfterRecoverWaitsForTheOtherTarget: the index recovered from
// backup frees nothing on what it records about other, until the commands
// recover names have run. What it records about backup still counts.
func TestOffloadAfterRecoverWaitsForTheOtherTarget(t *testing.T) {
	for _, kind := range otherKinds {
		t.Run(kind.name, func(t *testing.T) {
			m, recovered := recoverWithOther(t, kind.other, `["other", "backup"]`, kind.encrypted)

			out := runCLI(t, m.args("offload", "docs", ".")...)
			if kept := m.onDisk(t, "docs"); len(kept) != 2 {
				t.Fatalf("offload after recover kept %v only:\n%s", kept, out)
			}
			wantContains(t, out, "backup  satisfied for 2 of 2", "other   satisfied for 0 of 2")

			rows, status, err := m.otherStatusRows(t)
			if err == nil || !slices.Contains(rows[0], "no") || rows[1][2] != "unknown" {
				t.Errorf("status before the renewal (%v):\n%s", err, status)
			}
			wantContains(t, status, "offloadable now: 0 B (0 files)", "overall: amber")

			for _, command := range renewalCommands(t, recovered, "other") {
				runCLI(t, m.args(command...)...)
			}
			rows, status, err = m.otherStatusRows(t)
			if err != nil || !slices.Contains(rows[0], "yes") || rows[1][2] != "same" {
				t.Errorf("status after the renewal (%v):\n%s", err, status)
			}
			out = runCLI(t, m.args("offload", "docs", ".")...)
			if kept := m.onDisk(t, "docs"); len(kept) != 0 {
				t.Errorf("offload after the renewal kept %v:\n%s", kept, out)
			}
		})
	}
}

// TestStatusAfterRecoverClaimsNothingOnATargetItOnlySyncsTo: a target outside
// offload_requires reads neither durable nor level with this machine until the
// proof about it is renewed, and holds no file back.
func TestStatusAfterRecoverClaimsNothingOnATargetItOnlySyncsTo(t *testing.T) {
	for _, kind := range otherKinds {
		t.Run(kind.name, func(t *testing.T) {
			m, recovered := recoverWithOther(t, kind.other, `["backup"]`, kind.encrypted)

			rows, status, err := m.otherStatusRows(t)
			if err != nil || slices.Contains(rows[0], "yes") || rows[1][2] != "unknown" {
				t.Errorf("status before the renewal (%v):\n%s", err, status)
			}
			wantContains(t, status, "offloadable now: 19 B (2 files)")

			for _, command := range renewalCommands(t, recovered, "other") {
				runCLI(t, m.args(command...)...)
			}
			rows, status, err = m.otherStatusRows(t)
			if err != nil || !slices.Contains(rows[0], "yes") || rows[1][2] != "same" {
				t.Errorf("status after the renewal (%v):\n%s", err, status)
			}
		})
	}
}

// loseCopyOfA removes from the destination "other" what holds docs/a.txt.
func (m lostMachine) loseCopyOfA(t *testing.T) {
	t.Helper()
	var lost int
	err := filepath.WalkDir(filepath.Join(m.root, "other"), func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		if e.Name() == "a.txt" || len(e.Name()) == 64 {
			lost++
			return os.Remove(path)
		}
		return nil
	})
	if err != nil || lost != 1 {
		t.Fatalf("lost %d copies of a.txt (%v), want one", lost, err)
	}
}

// TestRecoverKeepsNoProofOfALossFoundAfterThePush: verify found a copy gone
// from other after the last push to backup. The recovered index doesn't know,
// and neither a sync to other nor offload may treat the file as held there.
func TestRecoverKeepsNoProofOfALossFoundAfterThePush(t *testing.T) {
	for _, layout := range []string{"mirror", "packed"} {
		t.Run(layout, func(t *testing.T) {
			m := newMachineWithOther(t, otherDestination("layout = \""+layout+"\"\n"), `["other"]`)
			m.indexAndSync(t, "--init")
			m.loseCopyOfA(t)
			_, _ = runCLIExpectErr(t, "--config", m.cfgPath, "verify", "other")
			m.lose(t)

			runCLI(t, m.recoverArgs()...)
			// A packed push refuses a destination that misses a recorded pack.
			synced, _ := runAnyway(m.args("sync", "--to", "other"))
			out := runCLI(t, m.args("offload", "docs", ".")...)

			if !slices.Contains(m.onDisk(t, "docs"), "a.txt") {
				t.Fatalf("offload freed a file other lost:\n%s\n%s", synced, out)
			}
		})
	}
}

// TestRecoverSaysAnSFTPTargetNeedsAHashCommand: without one on the server the
// named commands leave the files unproven.
func TestRecoverSaysAnSFTPTargetNeedsAHashCommand(t *testing.T) {
	const caveat = "`squirrel sync --to other` (only with a hash command on its server)"
	for _, kind := range otherKinds {
		t.Run(kind.name, func(t *testing.T) {
			_, recovered := recoverWithOther(t, kind.other, `["backup"]`, kind.encrypted)

			if onSFTP := kind.name == "sftp with a hash command"; strings.Contains(recovered, caveat) != onSFTP {
				t.Errorf("caveat named = %v, want %v:\n%s", !onSFTP, onSFTP, recovered)
			}
		})
	}
}

// TestRecoverNamesTheTargetsToRenew: the plan says it before anything is
// installed, and a recovery that stops after the index is installed says it
// too. A target that never proves a file is left out.
func TestRecoverNamesTheTargetsToRenew(t *testing.T) {
	mirrorOnSFTP := func(t *testing.T, dir string) string {
		return "\n[destinations.other]\n" + sftpVault(t, dir) + "layout = \"mirror\"\nencrypted = false\n"
	}
	m := newMachineWithOther(t, otherDestination("layout = \"packed\"\n"), `["backup"]`)
	m.indexAndSync(t, "--init")
	m.lose(t)
	plan := runCLI(t, m.args("recover", "--from", "backup")...)
	renewalCommands(t, plan, "other")
	if strings.Contains(plan, "  backup: ") {
		t.Errorf("the plan asks to renew the destination recovered from:\n%s", plan)
	}

	if err := os.MkdirAll(m.path("docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(m.path("docs"), "stray.txt"), "no marker beside it")
	failed, _ := runCLIExpectErr(t, m.recoverArgs()...)
	if _, afterInstall, _ := strings.Cut(failed, "recorded recovery"); !strings.Contains(afterInstall, "  other: ") {
		t.Errorf("a recovery that failed after the install doesn't name other:\n%s", failed)
	}

	sftpMirror := newMachineWithOther(t, mirrorOnSFTP, `["backup"]`)
	sftpMirror.indexAndSync(t, "--init")
	sftpMirror.lose(t)
	if out := runCLI(t, sftpMirror.recoverArgs()...); strings.Contains(out, "  other: ") {
		t.Errorf("recover asks to renew proof a destination never gives:\n%s", out)
	}
}

// refuseProofChanges makes every index snapshot on backup refuse a change to
// its durability components.
func (m lostMachine) refuseProofChanges(t *testing.T) {
	t.Helper()
	snapshots, err := filepath.Glob(filepath.Join(m.dest, "docs", ".squirrel-index", "*.db"))
	if err != nil || len(snapshots) == 0 {
		t.Fatalf("snapshots on backup = %v, %v", snapshots, err)
	}
	for _, snapshot := range snapshots {
		db, err := sql.Open("sqlite", snapshot)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`CREATE TRIGGER refuse BEFORE UPDATE ON destination_run_ids BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		if closeErr := db.Close(); err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
	}
}

// TestRecoverThatCannotWithdrawTheProofInstallsNothing: the live index is
// never one that still counts the proof about other targets.
func TestRecoverThatCannotWithdrawTheProofInstallsNothing(t *testing.T) {
	m, _ := recoverWithOther(t, otherDestination("layout = \"packed\"\n"), `["other"]`, false)
	live, err := os.ReadFile(m.newDB)
	if err != nil {
		t.Fatal(err)
	}
	m.refuseProofChanges(t)

	out, err := runCLIExpectErr(t, m.recoverArgs()...)

	wantContains(t, err.Error(), "install recovered index", "withdraw proof")
	if now, readErr := os.ReadFile(m.newDB); readErr != nil || !bytes.Equal(now, live) {
		t.Errorf("the live index changed (%v):\n%s", readErr, out)
	}
	if kept, _ := filepath.Glob(m.newDB + ".pre-restore-*"); len(kept) != 0 {
		t.Errorf("the live index was moved aside to %v", kept)
	}
}
