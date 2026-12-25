package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const restoredProofNotice = "offload frees nothing until `squirrel verify` and `squirrel sync` renew the proof"

// syncedWithSnapshot is a machine synced to backup, and a snapshot of its index
// taken since.
func syncedWithSnapshot(t *testing.T) (m lostMachine, snapshot string) {
	t.Helper()
	m = newMachine(t, "layout = \"mirror\"\n", "docs")
	m.indexAndSync(t, "--init")
	snapshot = filepath.Join(m.root, "snapshot.db")
	runCLI(t, "--config", m.cfgPath, "db", "backup", "--to", snapshot)
	return m, snapshot
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// TestDBRestoreKeepsNoProofOfALossFoundSinceTheSnapshot: verify found a copy
// gone from backup after the snapshot was taken. The restored snapshot doesn't
// know, offload keeps the file, and the snapshot file stays as it was.
func TestDBRestoreKeepsNoProofOfALossFoundSinceTheSnapshot(t *testing.T) {
	m, snapshot := syncedWithSnapshot(t)
	passed := readTestFile(t, snapshot)
	loseCopyOfA(t, m.dest)
	_, _ = runCLIExpectErr(t, "--config", m.cfgPath, "verify", "backup")

	restored := runCLI(t, "--config", m.cfgPath, "db", "restore", snapshot)
	out := runCLI(t, "--config", m.cfgPath, "offload", "docs", ".")

	if kept := m.onDisk(t); len(kept) != 2 {
		t.Fatalf("offload after db restore kept %v only:\n%s", kept, out)
	}
	wantContains(t, restored, restoredProofNotice)
	renewalCommands(t, restored, "backup")
	if !bytes.Equal(readTestFile(t, snapshot), passed) {
		t.Error("db restore changed the snapshot file it was given")
	}
}

// TestDBRestoreFreesAgainOnceRenewed: the named commands renew the proof.
func TestDBRestoreFreesAgainOnceRenewed(t *testing.T) {
	m, snapshot := syncedWithSnapshot(t)

	restored := runCLI(t, "--config", m.cfgPath, "db", "restore", snapshot)
	for _, command := range renewalCommands(t, restored, "backup") {
		runCLI(t, append([]string{"--config", m.cfgPath}, command...)...)
	}
	out := runCLI(t, "--config", m.cfgPath, "offload", "docs", ".")

	if kept := m.onDisk(t); len(kept) != 0 {
		t.Errorf("offload after the renewal kept %v:\n%s", kept, out)
	}
}

func TestDBRestoreWithoutAConfigSaysProofMustBeRenewed(t *testing.T) {
	_, snapshot := syncedWithSnapshot(t)

	out := runCLI(t, "--db", filepath.Join(t.TempDir(), "index.db"), "db", "restore", snapshot)

	wantContains(t, out, restoredProofNotice)
}

// TestStatusAfterDBRestoreStaysAmberUntilVerified: the restored index records
// the restore as a run of its own, which counts as no sync and no failure.
func TestStatusAfterDBRestoreStaysAmberUntilVerified(t *testing.T) {
	m, snapshot := syncedWithSnapshot(t)
	restored := runCLI(t, "--config", m.cfgPath, "db", "restore", snapshot)
	wantContains(t, restored, "recorded the installed index as run ")

	isolateConfig(t)
	out, err := runAnyway([]string{"--config", m.cfgPath, "status"})
	if err == nil {
		t.Errorf("status is green before a verify:\n%s", out)
	}
	wantContains(t, out, "backup: not checked since the index was restored", "unverified")
	wantContains(t, runCLI(t, "--config", m.cfgPath, "runs"), " audit ")
	if failed := runCLI(t, "--config", m.cfgPath, "runs", "--failed"); strings.Contains(failed, " audit ") {
		t.Errorf("the run of the restore is listed as failed:\n%s", failed)
	}

	runCLI(t, "--config", m.cfgPath, "verify", "backup")
	wantContains(t, runCLI(t, "--config", m.cfgPath, "status"), "overall: green")
}
