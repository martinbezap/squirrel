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

// onDisk lists which of the two first files of docs are on disk.
func (m lostMachine) onDisk(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, name := range []string{"a.txt", "sub/b.txt"} {
		switch _, err := os.Stat(filepath.Join(m.path("docs"), filepath.FromSlash(name))); {
		case err == nil:
			out = append(out, name)
		case !os.IsNotExist(err):
			t.Fatal(err)
		}
	}
	return out
}

// statusRows returns the fields of the target's rows in `status`, the grid's
// and then the fleet's, the whole output and the command's error.
func (m lostMachine) statusRows(t *testing.T, target string) ([][]string, string, error) {
	t.Helper()
	isolateConfig(t)
	out, err := runAnyway(m.args("status"))
	var rows [][]string
	for line := range strings.SplitSeq(out, "\n") {
		if fields := strings.Fields(line); len(fields) > 3 && fields[0] == target {
			rows = append(rows, fields)
		}
	}
	if len(rows) != 2 {
		t.Fatalf("status has %d rows of %s:\n%s", len(rows), target, out)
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

// renew runs the commands recover's output names for each target.
func (m lostMachine) renew(t *testing.T, recovered string, targets ...string) {
	t.Helper()
	for _, target := range targets {
		for _, command := range renewalCommands(t, recovered, target) {
			runCLI(t, m.args(command...)...)
		}
	}
}

// loseIndex removes the machine's index and leaves its folders as they are.
func (m lostMachine) loseIndex(t *testing.T) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(m.home, "index.db*"))
	if err != nil || len(files) == 0 {
		t.Fatalf("index files = %v, %v", files, err)
	}
	for _, file := range files {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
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

// TestOffloadAfterRecoverWaitsForEveryTarget: the recovered index frees nothing
// on what it records about any target, the one recovered from included, until
// the commands recover names have run.
func TestOffloadAfterRecoverWaitsForEveryTarget(t *testing.T) {
	for _, kind := range otherKinds {
		t.Run(kind.name, func(t *testing.T) {
			m, recovered := recoverWithOther(t, kind.other, `["other", "backup"]`, kind.encrypted)

			out := runCLI(t, m.args("offload", "docs", ".")...)
			if kept := m.onDisk(t); len(kept) != 2 {
				t.Fatalf("offload after recover kept %v only:\n%s", kept, out)
			}
			wantContains(t, out, "backup  satisfied for 0 of 2", "other   satisfied for 0 of 2")

			rows, status, err := m.statusRows(t, "other")
			if err == nil || !slices.Contains(rows[0], "no") || rows[1][2] != "unknown" {
				t.Errorf("status before the renewal (%v):\n%s", err, status)
			}
			wantContains(t, status, "offloadable now: 0 B (0 files)", "overall: amber")

			m.renew(t, recovered, "other", "backup")
			for _, target := range []string{"other", "backup"} {
				rows, status, err = m.statusRows(t, target)
				if err != nil || !slices.Contains(rows[0], "yes") || rows[1][2] != "same" {
					t.Errorf("status of %s after the renewal (%v):\n%s", target, err, status)
				}
			}
			out = runCLI(t, m.args("offload", "docs", ".")...)
			if kept := m.onDisk(t); len(kept) != 0 {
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
			m.renew(t, recovered, "backup")

			rows, status, err := m.statusRows(t, "other")
			if err != nil || slices.Contains(rows[0], "yes") || rows[1][2] != "unknown" {
				t.Errorf("status before the renewal (%v):\n%s", err, status)
			}
			wantContains(t, status, "offloadable now: 19 B (2 files)")

			m.renew(t, recovered, "other")
			rows, status, err = m.statusRows(t, "other")
			if err != nil || !slices.Contains(rows[0], "yes") || rows[1][2] != "same" {
				t.Errorf("status after the renewal (%v):\n%s", err, status)
			}
		})
	}
}

// loseCopyOfA removes from the destination at root what holds docs/a.txt.
func loseCopyOfA(t *testing.T, root string) {
	t.Helper()
	var lost int
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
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
			loseCopyOfA(t, filepath.Join(m.root, "other"))
			_, _ = runCLIExpectErr(t, "--config", m.cfgPath, "verify", "other")
			m.lose(t)

			runCLI(t, m.recoverArgs()...)
			// A packed push refuses a destination that misses a recorded pack.
			synced, _ := runAnyway(m.args("sync", "--to", "other"))
			out := runCLI(t, m.args("offload", "docs", ".")...)

			if !slices.Contains(m.onDisk(t), "a.txt") {
				t.Fatalf("offload freed a file other lost:\n%s\n%s", synced, out)
			}
		})
	}
}

// TestRecoverFromADestinationThatLostACopyKeepsTheFile: verify found a copy gone
// from backup after the last push there, then the index alone was lost. The
// index recovered from backup doesn't know, and offload keeps the file.
func TestRecoverFromADestinationThatLostACopyKeepsTheFile(t *testing.T) {
	for _, layout := range []string{"mirror", "packed"} {
		t.Run(layout, func(t *testing.T) {
			m := newMachine(t, "layout = \""+layout+"\"\n", "docs")
			m.indexAndSync(t, "--init")
			loseCopyOfA(t, m.dest)
			_, _ = runCLIExpectErr(t, "--config", m.cfgPath, "verify", "backup")
			m.loseIndex(t)

			runCLI(t, m.recoverArgs()...)
			out := runCLI(t, m.args("offload", "docs", ".")...)

			if kept := m.onDisk(t); len(kept) != 2 {
				t.Fatalf("offload after recover kept %v only:\n%s", kept, out)
			}
			_, _ = runCLIExpectErr(t, m.args("verify", "backup")...)
			out = runCLI(t, m.args("offload", "docs", ".")...)
			if !slices.Contains(m.onDisk(t), "a.txt") {
				t.Fatalf("offload freed the file backup lost:\n%s", out)
			}
		})
	}
}

// TestRecoverFromAHealthyDestinationFreesAgainOnceRenewed: the commands named
// for the destination recovered from renew its proof.
func TestRecoverFromAHealthyDestinationFreesAgainOnceRenewed(t *testing.T) {
	for _, layout := range []string{"mirror", "packed"} {
		t.Run(layout, func(t *testing.T) {
			m := newMachine(t, "layout = \""+layout+"\"\n", "docs")
			m.indexAndSync(t, "--init")
			m.loseIndex(t)

			m.renew(t, runCLI(t, m.recoverArgs()...), "backup")
			out := runCLI(t, m.args("offload", "docs", ".")...)

			if kept := m.onDisk(t); len(kept) != 0 {
				t.Errorf("offload after the renewal kept %v:\n%s", kept, out)
			}
		})
	}
}

// recoveredMirror recovers from backup a mirror of 22 files, far more than one
// pass re-reads of verified copies.
func recoveredMirror(t *testing.T) lostMachine {
	t.Helper()
	m := newMachine(t, "layout = \"mirror\"\n", "docs")
	for i := range 20 {
		writeTestFile(t, filepath.Join(m.path("docs"), fmt.Sprintf("f%02d.txt", i)), fmt.Sprintf("file %02d", i))
	}
	m.indexAndSync(t, "--init")
	m.loseIndex(t)
	runCLI(t, m.recoverArgs()...)
	return m
}

// TestVerifyAfterRecoverReadsEveryMirrorCopy: the recovery left no copy with a
// time, so one pass reads them all.
func TestVerifyAfterRecoverReadsEveryMirrorCopy(t *testing.T) {
	m := recoveredMirror(t)

	wantContains(t, runCLI(t, m.args("verify", "backup")...), "copies=22 reread=22")
	wantContains(t, runCLI(t, m.args("offload", "--dry-run", "docs", ".")...), "backup  satisfied for 22 of 22")
}

// TestMirrorCopyUnreadAfterRecoverWaitsForALaterPass: while a copy can't be
// read, status and offload count only what has been read back.
func TestMirrorCopyUnreadAfterRecoverWaitsForALaterPass(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file without permission")
	}
	m := recoveredMirror(t)
	unreadable := filepath.Join(m.dest, "docs", "f07.txt")
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	offload := func() string { return runCLI(t, m.args("offload", "--dry-run", "docs", ".")...) }

	_, _ = runCLIExpectErr(t, m.args("verify", "backup")...)
	rows, status, _ := m.statusRows(t, "backup")
	if !slices.Contains(rows[0], "no") {
		t.Errorf("status after a failed pass:\n%s", status)
	}
	wantContains(t, status, "offloadable now: 0 B (0 files)", "overall: amber")
	wantContains(t, offload(), "backup  satisfied for 0 of 22")

	runCLI(t, m.args("sync", "--to", "backup")...)
	_, status, _ = m.statusRows(t, "backup")
	wantContains(t, status, "(21 files) of", "overall: amber")
	wantContains(t, offload(), "backup  satisfied for 21 of 22")

	if err := os.Chmod(unreadable, 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, m.args("verify", "backup")...)
	_, status, err := m.statusRows(t, "backup")
	if err != nil {
		t.Errorf("status after a complete pass (%v):\n%s", err, status)
	}
	wantContains(t, status, "(22 files) of", "overall: green")
	wantContains(t, offload(), "backup  satisfied for 22 of 22")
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
	renewalCommands(t, plan, "backup")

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
		refuseChangesToProof(t, snapshot)
	}
}

func refuseChangesToProof(t *testing.T, snapshot string) {
	t.Helper()
	db, err := sql.Open("sqlite", snapshot)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TRIGGER refuse BEFORE UPDATE ON destination_run_ids BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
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
