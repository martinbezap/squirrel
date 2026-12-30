package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/sync"
)

// wholeComputerConfig writes a config with one volume syncing to a local
// destination and one peer, which is the smallest shape `restore --whole-computer` has an
// opinion about: something to restore, somewhere to restore it from, and
// somebody to re-pair with.
func wholeComputerConfig(t *testing.T) (cfgPath, destRoot string) {
	t.Helper()
	dir := t.TempDir()
	photos := filepath.Join(dir, "photos")
	dest := filepath.Join(dir, "dest")
	peer := filepath.Join(dir, "peer-mount")
	for _, d := range []string{photos, dest, peer} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	body := "" +
		"node_name = \"thisnode\"\n\n" +
		"[volumes.photos]\npath = \"" + photos + "\"\nsync_to = [\"scratch\"]\n\n" +
		"[destinations.scratch]\ntype = \"local\"\nformat = \"mirror\"\nroot = \"" + dest + "\"\n\n" +
		"[nodes.peer]\nendpoint = \"https://peer.home:8443\"\n" +
		"[nodes.peer.auth]\nbearer = \"tok\"\n"
	return writeCheckConfig(t, dbLine(t)+body), dest
}

// seedSnapshots plants ride-along snapshot files where the destination's
// per-volume .squirrel-index/ directory lives, which is what discovery
// reads. Contents do not matter: nothing in the discovery path opens them.
func seedSnapshots(t *testing.T, destRoot, volume string, names ...string) {
	t.Helper()
	dir := filepath.Join(destRoot, volume, ".squirrel-index")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		writeTestFile(t, filepath.Join(dir, n), "not-a-real-db")
	}
}

// TestWholeRestoreRequiresDestination: the flow cannot start without knowing
// where to look, and the error names the candidates rather than leaving an
// operator mid-disaster to grep their own config.
func TestWholeRestoreRequiresDestination(t *testing.T) {
	cfgPath, _ := wholeComputerConfig(t)
	out, err := runCLIExpectErr(t, "--config", cfgPath, "restore", "--whole-computer")
	joined := out + err.Error()
	if !strings.Contains(joined, "--from is required") || !strings.Contains(joined, "scratch") {
		t.Fatalf("error should demand --from and list the destinations:\n%s", joined)
	}
}

// TestWholeRestoreRejectsPeerNode: a machine holds no index copy to install, and
// the refusal names the command that brings files back from one.
func TestWholeRestoreRejectsPeerNode(t *testing.T) {
	cfgPath, _ := wholeComputerConfig(t)
	out, err := runCLIExpectErr(t, "--config", cfgPath, "restore", "--whole-computer", "--from", "peer")
	joined := out + err.Error()
	if !strings.Contains(joined, "is a machine") || !strings.Contains(joined, "squirrel restore <folder> --from peer") {
		t.Fatalf("error should name the restore from the machine:\n%s", joined)
	}
}

// TestWholeRestoreWithoutSnapshotsExplains: a destination holding bytes but no
// catalog is a real state, and the message has to say what is still
// possible rather than only what failed.
func TestWholeRestoreWithoutSnapshotsExplains(t *testing.T) {
	cfgPath, _ := wholeComputerConfig(t)
	out, err := runCLIExpectErr(t, "--config", cfgPath, "restore", "--whole-computer", "--from", "scratch")
	joined := out + err.Error()
	if !strings.Contains(joined, "no index snapshots found") {
		t.Fatalf("want a no-snapshots explanation:\n%s", joined)
	}
	if !strings.Contains(joined, "squirrel restore") {
		t.Fatalf("message should still name the by-hand path that remains open:\n%s", joined)
	}
}

// TestWholeRestoreDryRunTouchesNothing is the safety property that matters most:
// the default invocation reports the whole plan and stops. An operator who
// runs `squirrel restore --whole-computer --from X` to find out what is there must not
// discover they have started a restore.
func TestWholeRestoreDryRunTouchesNothing(t *testing.T) {
	cfgPath, destRoot := wholeComputerConfig(t)
	newest := "index-20260807T120000.000Z-run-42.db"
	seedSnapshots(t, destRoot, "photos", "index-20260101T090000.000Z-run-7.db", newest)

	out := runCLI(t, "--config", cfgPath, "restore", "--whole-computer", "--from", "scratch")

	for _, want := range []string{
		"phase 1", "phase 2", "phase 3",
		newest,
		filepath.Join(filepath.Dir(destRoot), "photos"),
		"Nothing has been touched",
		"--execute",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("plan output missing %q:\n%s", want, out)
		}
	}
	// The newest snapshot is the default choice and is marked as such.
	if !strings.Contains(out, "> photos  "+newest) {
		t.Errorf("newest snapshot should be marked as the chosen one:\n%s", out)
	}
}

// TestWholeRestoreRejectsUnknownSnapshot: naming a snapshot that is not there
// stops before any fetch, and says how to see the real list.
func TestWholeRestoreRejectsUnknownSnapshot(t *testing.T) {
	cfgPath, destRoot := wholeComputerConfig(t)
	seedSnapshots(t, destRoot, "photos", "index-20260807T120000.000Z-run-42.db")

	out, err := runCLIExpectErr(t, "--config", cfgPath, "restore", "--whole-computer", "--from", "scratch",
		"--snapshot", "index-nope.db")
	joined := out + err.Error()
	if !strings.Contains(joined, "not found") || !strings.Contains(joined, "--snapshot") {
		t.Fatalf("want a not-found error that points at the listing:\n%s", joined)
	}
}

// TestChooseSnapshotPrefersNewest pins the default that the whole flow
// leans on. Discovery sorts newest-first, so "the newest" is the head —
// but an explicit request always wins over it.
func TestChooseSnapshotPrefersNewest(t *testing.T) {
	older := sync.IndexSnapshot{Volume: "photos", Name: "old.db", TakenAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	newer := sync.IndexSnapshot{Volume: "photos", Name: "new.db", TakenAt: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}
	snaps := []sync.IndexSnapshot{newer, older}

	got, err := chooseSnapshot(snaps, "", "scratch")
	if err != nil {
		t.Fatalf("chooseSnapshot: %v", err)
	}
	if got.Name != "new.db" {
		t.Errorf("default = %q, want the newest", got.Name)
	}
	if got, err = chooseSnapshot(snaps, "old.db", "scratch"); err != nil || got.Name != "old.db" {
		t.Errorf("explicit choice = %q (%v), want old.db", got.Name, err)
	}
}

// TestSnapshotAgeUnknownIsSaid: a filename that carries no timestamp must
// not render as fresh. In a whole-computer restore, "how old is this catalog" is the
// question the operator is actually asking.
func TestSnapshotAgeUnknownIsSaid(t *testing.T) {
	got := snapshotAge(sync.IndexSnapshot{Name: "hand-copied.db"}, time.Now())
	if !strings.Contains(got, "unknown") {
		t.Errorf("age of an unparsed name = %q, want it to say so", got)
	}
}

// TestWholeRestoreDeclinedPhaseStopsTheSequence is the regression guard for the
// worst failure this command could have: a declined confirmation that lets
// the sequence carry on. Continuing past a "no" on phase 1 would restore
// volumes against an index that was never installed, and would print
// "restore complete" over work the operator explicitly refused.
func TestWholeRestoreDeclinedPhaseStopsTheSequence(t *testing.T) {
	cfgPath, destRoot := wholeComputerConfig(t)
	seedSnapshots(t, destRoot, "photos", "index-20260807T120000.000Z-run-42.db")

	var buf bytes.Buffer
	root := newRootCmd()
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetIn(strings.NewReader("n\n"))
	root.SetArgs([]string{"--config", cfgPath, "restore", "--whole-computer", "--from", "scratch", "--execute"})
	if err := root.Execute(); err != nil {
		t.Fatalf("declining a phase should not be an error: %v\n%s", err, buf.String())
	}

	out := buf.String()
	if strings.Contains(out, "restore complete") {
		t.Errorf("declined phase 1 still claimed completion:\n%s", out)
	}
	if strings.Contains(out, "phase 2:") || strings.Contains(out, "restoring ") {
		t.Errorf("declined phase 1 still went on to phase 2:\n%s", out)
	}
	if !strings.Contains(out, "stopped") {
		t.Errorf("declining should say the sequence stopped:\n%s", out)
	}
}

// TestConfirmPhaseTreatsAnythingButYesAsNo pins the half of the
// stop-the-sequence property that needs no destination: what counts as consent,
// and what counts as an answer. EOF is the case that matters most — a restore
// driven from a script with no stdin must fail, not proceed on an unanswered
// question.
func TestConfirmPhaseTreatsAnythingButYesAsNo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stdin string
		want  bool
	}{
		{"yes", "yes\n", true},
		{"y", "y\n", true},
		{"Y uppercase", "Y\n", true},
		{"y with spaces", "  y  \n", true},
		{"no", "n\n", false},
		{"empty line", "\n", false},
		{"EOF, nothing at all", "", false},
		{"unrelated word", "maybe\n", false},
		{"yes without a line break", "y", true},
		{"no without a line break", "n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newRootCmd()
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetIn(strings.NewReader(tc.stdin))
			got, err := confirmPhase(cmd, wholeComputerOptions{}, "proceed?", "nothing has changed")
			if got != tc.want {
				t.Errorf("confirmPhase(%q) = %v, want %v", tc.stdin, got, tc.want)
			}
			if (err != nil) != (tc.stdin == "") {
				t.Errorf("confirmPhase(%q) error = %v, want one for a missing answer alone", tc.stdin, err)
			}
		})
	}
}

// TestWholeRestoreWithoutAnAnswerBeforeTheIndexFails: phase 1 asks first, so a
// run which reads no answer there has changed nothing and says so once.
func TestWholeRestoreWithoutAnAnswerBeforeTheIndexFails(t *testing.T) {
	cfgPath, destRoot := wholeComputerConfig(t)
	seedSnapshots(t, destRoot, "photos", "index-20260807T120000.000Z-run-42.db")

	out, err := runCLIExpectErr(t, "--config", cfgPath, "restore", "--whole-computer", "--from", "scratch", "--execute")

	wantContains(t, err.Error(), "no answer read, so nothing has changed", "run the same command again and answer, or pass --yes")
	if strings.Count(out, "no answer read") > 1 {
		t.Errorf("the missing answer is said twice:\n%s", out)
	}
	if strings.Contains(out, "phase 2:") || strings.Contains(out, "fetching ") {
		t.Errorf("the run went on without an answer:\n%s", out)
	}
}

// TestConfirmPhaseAssumeOK: --yes is the rehearsed-restore escape hatch and
// must not consult stdin at all.
func TestConfirmPhaseAssumeOK(t *testing.T) {
	cmd := newRootCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetIn(strings.NewReader("n\n"))
	if ok, err := confirmPhase(cmd, wholeComputerOptions{AssumeOK: true}, "proceed?", "nothing has changed"); !ok || err != nil {
		t.Error("--yes should answer yes without reading stdin")
	}
}
