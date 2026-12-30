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
		"format = \"encrypted\"\n"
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
		Live: config.NewLive(&config.Config{Volumes: map[string]*config.Volume{"docs": {Name: "docs", Path: received, Mode: mutable}}})}, hub)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return fmt.Sprintf("\n[nodes.other]\nendpoint = %q\nauth = { bearer = \"test-token\" }\n", ts.URL)
}

// newMachineWithOther is newMachine with a second target, "other", that the
// volume syncs to before backup, so that the index on backup records what
// other holds. from is backup's layout and requires the volume's
// offload_requires.
func newMachineWithOther(t *testing.T, from string, other otherTarget, requires string) lostMachine {
	t.Helper()
	m := newMachine(t, "format = \""+from+"\"\n", "docs")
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
	section := other(t, dir)
	writeTestFile(t, m.cfgPath, withOther+section)
	if declaresEncrypted(section) && !declaresEncrypted(string(body)) {
		giveCheckedTestKey(t, m.cfgPath)
	}
	return m
}

// renewalCommands are the commands the restore's output names for the target, as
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

type targetKind struct {
	name      string
	other     otherTarget
	encrypted bool
	from      string
}

// otherKinds are the kinds of target whose proof can free a file, each beside
// the layout of backup.
var otherKinds = []targetKind{
	{name: "encrypted", other: otherDestination("format = \"encrypted\"\n"), encrypted: true, from: "mirror"},
	{name: "mirror, restored from encrypted", other: otherDestination("format = \"mirror\"\n"), from: "encrypted"},
	{name: "sftp with a hash command", other: otherOnSFTP, from: "mirror"},
	{name: "peer", other: otherPeer, from: "mirror"},
}

// renew runs the commands the restore's output names for each target.
func (m lostMachine) renew(t *testing.T, restored string, targets ...string) {
	t.Helper()
	for _, target := range targets {
		for _, command := range renewalCommands(t, restored, target) {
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

// restoreWithOther pushes to both targets, loses the machine and restores it
// from backup, and returns what the restore printed.
func restoreWithOther(t *testing.T, kind targetKind, requires string) (lostMachine, string) {
	t.Helper()
	m := newMachineWithOther(t, kind.from, kind.other, requires)
	var kit string
	if kind.encrypted {
		useFakeTerminal(t)
		kit = m.newKey(t)
	}
	m.indexAndSync(t, "--init")
	m.lose(t)
	if kind.encrypted {
		if err := os.WriteFile(keys.Path(m.cfgPath), []byte(kit), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return m, runCLI(t, m.wholeRestoreArgs()...)
}

// TestOffloadAfterWholeRestoreWaitsForEveryTarget: the restored index frees nothing
// on what it records about any target, the one restored from included, until
// the commands the restore names have run.
func TestOffloadAfterWholeRestoreWaitsForEveryTarget(t *testing.T) {
	for _, kind := range otherKinds {
		t.Run(kind.name, func(t *testing.T) {
			m, restored := restoreWithOther(t, kind, `["other", "backup"]`)

			out := runCLI(t, m.args("offload", "docs", ".")...)
			if kept := m.onDisk(t); len(kept) != 2 {
				t.Fatalf("offload after the restore kept %v only:\n%s", kept, out)
			}
			wantContains(t, out, "backup  satisfied for 0 of 2", "other   satisfied for 0 of 2")

			rows, status, err := m.statusRows(t, "other")
			if err == nil || !slices.Contains(rows[0], "no") || rows[1][2] != "unknown" {
				t.Errorf("status before the renewal (%v):\n%s", err, status)
			}
			wantContains(t, status, "offloadable now: 0 B (0 files)", "overall: amber")

			m.renew(t, restored, "other", "backup")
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

// TestStatusAfterWholeRestoreClaimsNothingOnATargetItOnlySyncsTo: a target outside
// offload_requires reads neither durable nor level with this machine until the
// proof about it is renewed, and holds no file back. A destination holds status
// at amber until then; another machine has no verify to ask for.
func TestStatusAfterWholeRestoreClaimsNothingOnATargetItOnlySyncsTo(t *testing.T) {
	for _, kind := range otherKinds {
		t.Run(kind.name, func(t *testing.T) {
			m, restored := restoreWithOther(t, kind, `["backup"]`)
			m.renew(t, restored, "backup")

			rows, status, err := m.statusRows(t, "other")
			if (err != nil) != (kind.name != "peer") || slices.Contains(rows[0], "yes") || rows[1][2] != "unknown" {
				t.Errorf("status before the renewal (%v):\n%s", err, status)
			}
			wantContains(t, status, "offloadable now: 19 B (2 files)")

			m.renew(t, restored, "other")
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

// TestWholeRestoreKeepsNoProofOfALossFoundAfterThePush: verify found a copy gone
// from other after the last push to backup. The restored index doesn't know,
// and neither a sync to other nor offload may treat the file as held there.
func TestWholeRestoreKeepsNoProofOfALossFoundAfterThePush(t *testing.T) {
	for _, layout := range []string{"mirror", "encrypted"} {
		t.Run(layout, func(t *testing.T) {
			m := newMachineWithOther(t, "mirror", otherDestination("format = \""+layout+"\"\n"), `["other"]`)
			m.indexAndSync(t, "--init")
			loseCopyOfA(t, filepath.Join(m.root, "other"))
			_, _ = runCLIExpectErr(t, "--config", m.cfgPath, "verify", "other")
			m.lose(t)

			runCLI(t, m.wholeRestoreArgs()...)
			// A packed push refuses a destination that misses a recorded pack.
			synced, _ := runAnyway(m.args("sync", "--to", "other"))
			out := runCLI(t, m.args("offload", "docs", ".")...)

			if !slices.Contains(m.onDisk(t), "a.txt") {
				t.Fatalf("offload freed a file other lost:\n%s\n%s", synced, out)
			}
		})
	}
}

// TestWholeRestoreFromADestinationThatLostACopyKeepsTheFile: verify found a copy gone
// from backup after the last push there, then the index alone was lost. The
// index restored from backup doesn't know, and offload keeps the file.
func TestWholeRestoreFromADestinationThatLostACopyKeepsTheFile(t *testing.T) {
	for _, layout := range []string{"mirror", "encrypted"} {
		t.Run(layout, func(t *testing.T) {
			m := newMachine(t, "format = \""+layout+"\"\n", "docs")
			m.indexAndSync(t, "--init")
			loseCopyOfA(t, m.dest)
			_, _ = runCLIExpectErr(t, "--config", m.cfgPath, "verify", "backup")
			m.loseIndex(t)

			runCLI(t, m.wholeRestoreArgs()...)
			out := runCLI(t, m.args("offload", "docs", ".")...)

			if kept := m.onDisk(t); len(kept) != 2 {
				t.Fatalf("offload after the restore kept %v only:\n%s", kept, out)
			}
			_, _ = runCLIExpectErr(t, m.args("verify", "backup")...)
			out = runCLI(t, m.args("offload", "docs", ".")...)
			if !slices.Contains(m.onDisk(t), "a.txt") {
				t.Fatalf("offload freed the file backup lost:\n%s", out)
			}
		})
	}
}

// TestVerifyAfterWholeRestoreReadsEveryMirrorCopy: the restore left no copy with a
// time, so one pass reads all 22, far more than it re-reads of verified ones.
func TestVerifyAfterWholeRestoreReadsEveryMirrorCopy(t *testing.T) {
	m := newMachine(t, "format = \"mirror\"\n", "docs")
	for i := range 20 {
		writeTestFile(t, filepath.Join(m.path("docs"), fmt.Sprintf("f%02d.txt", i)), fmt.Sprintf("file %02d", i))
	}
	m.indexAndSync(t, "--init")
	m.loseIndex(t)
	runCLI(t, m.wholeRestoreArgs()...)

	wantContains(t, runCLI(t, m.args("verify", "backup")...), "copies=22 reread=22")
	wantContains(t, runCLI(t, m.args("offload", "--dry-run", "docs", ".")...), "backup  satisfied for 22 of 22")
}

// TestPrintProofToRenew: a line for each target that can prove a file, and a
// sentence under them only where a listed target needs it.
func TestPrintProofToRenew(t *testing.T) {
	const sftp = "type = \"sftp\"\nhost = \"nas.invalid\"\nuser = \"u\"\npassword = \"p\"\n"
	const local = "type = \"local\"\n"
	cfg, err := config.Load(writeCheckConfig(t, "node_name = \"thisnode\"\n"+
		"[nodes.nas]\nendpoint = \"http://nas.invalid:7777\"\nauth = { bearer = \"t\" }\n"+
		"[nodes.idle]\nendpoint = \"http://idle.invalid:7777\"\nauth = { bearer = \"t\" }\n"+
		"[destinations.disk]\n"+local+"root = \"/nowhere/disk\"\nformat = \"mirror\"\n"+
		"[destinations.offsite]\n"+sftp+"root = \"/nowhere/offsite\"\nformat = \"encrypted\"\n"+
		"[destinations.plain]\n"+sftp+"root = \"/nowhere/plain\"\nformat = \"mirror\"\n"+
		"[destinations.unused]\n"+local+"root = \"/nowhere/unused\"\nformat = \"mirror\"\n"+
		"[volumes.docs]\npath = \"/docs\"\nsync_to = [\"nas\", \"disk\", \"offsite\", \"plain\"]\n"+
		"[volumes.photos]\npath = \"/photos\"\nsync_to = [\"nas\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	printed := func() string {
		var out strings.Builder
		printProofToRenew(&out, cfg)
		return out.String()
	}
	const notice = "\noffload frees nothing until `squirrel verify` and `squirrel sync` renew the proof the installed index holds.\n" +
		"Once every volume is restored, renew each:\n"
	const offsite = "  offsite: `squirrel verify offsite`, then `squirrel sync --to offsite` (only with a hash command on its server)\n"
	const plain = "  plain: `squirrel verify plain`, then `squirrel sync --to plain`\n"

	want := notice +
		"  nas: `squirrel restore docs --from nas --in-place`, `squirrel index docs`, " +
		"`squirrel restore photos --from nas --in-place`, `squirrel index photos`, then `squirrel sync --to nas`\n" +
		"  disk: `squirrel verify disk`, then `squirrel sync --to disk`\n" +
		offsite + plain +
		"For a machine, keep that order: without the restore and the index first, the sync can replace newer versions there with older ones. " +
		"The restore also replaces edits which no sync has carried yet, and keeps them under .squirrel-restore-history/.\n" +
		"If `verify` finds something, run it again after the sync.\n"
	if got := printed(); got != want {
		t.Errorf("printed:\n%s\nwant:\n%s", got, want)
	}
	delete(cfg.Nodes, "nas")
	delete(cfg.Destinations, "disk")
	if got := printed(); got != notice+offsite+plain+"If `verify` finds something, run it again after the sync.\n" {
		t.Errorf("printed for destinations over sftp alone:\n%s", got)
	}
}

// TestWholeRestoreNamesTheTargetsToRenew: the plan says it before anything is
// installed, and a restore that stops after the index is installed says it
// too.
func TestWholeRestoreNamesTheTargetsToRenew(t *testing.T) {
	m := newMachineWithOther(t, "mirror", otherDestination("format = \"encrypted\"\n"), `["backup"]`)
	m.indexAndSync(t, "--init")
	m.lose(t)
	plan := runCLI(t, m.args("restore", "--whole-computer", "--from", "backup")...)
	renewalCommands(t, plan, "other")
	renewalCommands(t, plan, "backup")

	if err := os.MkdirAll(m.path("docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(m.path("docs"), "stray.txt"), "no marker beside it")
	failed, _ := runCLIExpectErr(t, m.wholeRestoreArgs()...)
	if _, afterInstall, _ := strings.Cut(failed, "recorded the installed index"); !strings.Contains(afterInstall, "  other: ") {
		t.Errorf("a restore that failed after the install doesn't name other:\n%s", failed)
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

// TestWholeRestoreThatCannotWithdrawTheProofInstallsNothing: the live index is
// never one that still counts the proof about other targets.
func TestWholeRestoreThatCannotWithdrawTheProofInstallsNothing(t *testing.T) {
	m, _ := restoreWithOther(t, otherKinds[0], `["other"]`)
	live, err := os.ReadFile(m.newDB)
	if err != nil {
		t.Fatal(err)
	}
	m.refuseProofChanges(t)

	out, err := runCLIExpectErr(t, m.wholeRestoreArgs()...)

	wantContains(t, err.Error(), "install restored index", "withdraw proof")
	if now, readErr := os.ReadFile(m.newDB); readErr != nil || !bytes.Equal(now, live) {
		t.Errorf("the live index changed (%v):\n%s", readErr, out)
	}
	left, _ := filepath.Glob(m.newDB + ".*")
	if left = slices.DeleteFunc(left, isLockFile); len(left) != 0 {
		t.Errorf("left beside the live index: %v", left)
	}
}
