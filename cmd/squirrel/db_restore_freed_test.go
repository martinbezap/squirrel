package main

import (
	"bytes"
	"path/filepath"
	"testing"
)

// TestDBRestoreNamesTheFreedFilesItWouldForget: the snapshot was taken before
// the offload, so installing it loses the record that the files are freed. The
// commands named bring them back, after which it goes through.
func TestDBRestoreNamesTheFreedFilesItWouldForget(t *testing.T) {
	m, db, snapshot := syncedMachine(t)
	runCLI(t, "--config", m.cfgPath, "offload", "docs", ".")
	before := readFile(t, db)
	restore := []string{"--config", m.cfgPath, "db", "restore", snapshot}

	_, err := runCLIExpectErr(t, restore...)

	wantContains(t, err.Error(), "2 file(s)", "volume docs", "a.txt", "sub/b.txt", "--force")
	if !bytes.Equal(before, readFile(t, db)) {
		t.Error("the refused restore changed the index")
	}
	if kept, _ := filepath.Glob(db + ".pre-restore-*"); len(kept) != 0 {
		t.Errorf("an index was installed: %v", kept)
	}
	for _, command := range printedCommands(t, err.Error()) {
		runCLI(t, append([]string{"--config", m.cfgPath}, command...)...)
	}
	m.checkRestored(t, "docs")
	runCLI(t, restore...)
}

func TestForcedDBRestoreNamesTheFreedFiles(t *testing.T) {
	m, _, snapshot := syncedMachine(t)
	runCLI(t, "--config", m.cfgPath, "offload", "docs", ".")

	out := runCLI(t, "--config", m.cfgPath, "db", "restore", snapshot, "--force")

	wantContains(t, out, "2 file(s)", "volume docs", "a.txt", "sub/b.txt", "restored")
}

// TestDBRestoreWithoutAConfigNamesTheFreedFiles: a repair goes on with a config
// that doesn't read when --db names the index.
func TestDBRestoreWithoutAConfigNamesTheFreedFiles(t *testing.T) {
	m, db, snapshot := syncedMachine(t)
	runCLI(t, "--config", m.cfgPath, "offload", "docs", ".")
	broken := writeCheckConfig(t, "not a config")

	_, err := runCLIExpectErr(t, "--config", broken, "--db", db, "db", "restore", snapshot)

	wantContains(t, err.Error(), "2 file(s)", "volume docs", "a.txt", "squirrel restore docs --from", "--force")
}

func TestDBRestoreOfADamagedIndexSaysWhatIsUnchecked(t *testing.T) {
	m, db, snapshot := syncedMachine(t)
	writeTestFile(t, db, "not a database")
	restore := []string{"--config", m.cfgPath, "db", "restore", snapshot}

	_, err := runCLIExpectErr(t, restore...)

	wantContains(t, err.Error(), "could not check which offloaded files", "--force replaces it without the check")
	out := runCLI(t, append(restore, "--force")...)
	wantContains(t, out, "could not be checked", "restored")
}
