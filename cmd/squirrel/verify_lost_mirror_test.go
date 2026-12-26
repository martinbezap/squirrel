package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// freedMirror is freedMachine with a mirror as backup.
func freedMirror(t *testing.T) lostMachine {
	t.Helper()
	m, _ := freedMachine(t, packedShape{name: "mirror", settings: "layout = \"mirror\"\n"})
	return m
}

// moveCopyAside moves the mirror's copy of the docs file name off backup, and
// returns how to put it back.
func (m lostMachine) moveCopyAside(t *testing.T, name string) (putBack func()) {
	t.Helper()
	at := filepath.Join(m.dest, "docs", filepath.FromSlash(name))
	aside := filepath.Join(t.TempDir(), "aside")
	if err := os.Rename(at, aside); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Rename(aside, at); err != nil {
			t.Fatal(err)
		}
	}
}

// TestVerifyAckNamesTheMirrorCopiesItCovers: each `verify ack` names what it
// newly covers, and a copy lost at a path where a later version was written
// reads as an earlier version.
func TestVerifyAckNamesTheMirrorCopiesItCovers(t *testing.T) {
	m := freedMirror(t)
	config := []string{"--config", m.cfgPath}
	m.moveCopyAside(t, "a.txt")
	_, _ = runCLIExpectErr(t, append(config, "verify", "backup")...)
	wantContains(t, runCLI(t, append(config, "verify", "ack", "backup")...),
		"verify backup: copy docs/a.txt: lost, and now acknowledged")

	m.moveCopyAside(t, "sub/b.txt")
	writeTestFile(t, filepath.Join(m.path("docs"), "sub", "b.txt"), "docs beta, rewritten")
	m.indexAndSync(t)

	verified, _ := runCLIExpectErr(t, append(config, "verify", "backup")...)
	wantContains(t, verified, `error: an earlier version of docs/sub/b.txt on "backup" is lost`)
	if strings.Contains(verified, "copy docs/sub/b.txt") {
		t.Errorf("verify names a path that holds a good file:\n%s", verified)
	}
	wantContains(t, runCLI(t, append(config, "verify", "backup")...),
		"standing alarm stays", `an earlier version of "docs/sub/b.txt"`)

	acked := runCLI(t, append(config, "verify", "ack", "backup")...)
	wantContains(t, acked, "verify backup: an earlier version of docs/sub/b.txt: lost, and now acknowledged")
	if strings.Contains(acked, "a.txt") {
		t.Errorf("the acknowledgement names a copy an earlier one covered:\n%s", acked)
	}
}

// TestAnOldSnapshotHidesNoMirrorLoss: a snapshot holds an acknowledged loss,
// the copy comes back and is lost again, and the snapshot is installed. The
// next verify names it, and one more `verify ack` ends the alarm.
func TestAnOldSnapshotHidesNoMirrorLoss(t *testing.T) {
	m := freedMirror(t)
	run := func(args ...string) string { return runCLI(t, append([]string{"--config", m.cfgPath}, args...)...) }
	verifyFails := func() string {
		out, _ := runCLIExpectErr(t, "--config", m.cfgPath, "verify", "backup")
		return out
	}
	putBack := m.moveCopyAside(t, "a.txt")
	verifyFails()
	run("verify", "ack", "backup")
	snapshot := filepath.Join(m.root, "snapshot.db")
	run("db", "backup", "--to", snapshot)
	putBack()
	run("verify", "backup")
	m.moveCopyAside(t, "a.txt")

	run("db", "restore", snapshot)
	run("sync")

	wantContains(t, verifyFails(), `error: copy docs/a.txt on "backup": recorded as stored but absent`)
	wantContains(t, run("verify", "ack", "backup"), "copy docs/a.txt: lost, and now acknowledged")
}
