package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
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

// TestDBRestoreThatCannotWithdrawTheProofChangesNothing: neither the live index
// nor the snapshot, and nothing is left beside them.
func TestDBRestoreThatCannotWithdrawTheProofChangesNothing(t *testing.T) {
	m, snapshot := syncedWithSnapshot(t)
	refuseChangesToProof(t, snapshot)
	live := filepath.Join(m.home, "index.db")
	liveBefore, passed := readTestFile(t, live), readTestFile(t, snapshot)
	beside := besideLiveIndex(t, m)

	_, err := runCLIExpectErr(t, "--config", m.cfgPath, "db", "restore", snapshot)

	wantContains(t, err.Error(), "withdraw proof")
	if !bytes.Equal(readTestFile(t, live), liveBefore) || !bytes.Equal(readTestFile(t, snapshot), passed) {
		t.Error("the live index or the snapshot changed")
	}
	if now := besideLiveIndex(t, m); !slices.Equal(now, beside) {
		t.Errorf("beside the live index: %v, want %v", now, beside)
	}
}

func besideLiveIndex(t *testing.T, m lostMachine) []string {
	t.Helper()
	entries, err := os.ReadDir(m.home)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
