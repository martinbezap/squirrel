package main

import (
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestCLISyncErrorsWhenVolumeNotIndexed(t *testing.T) {
	withoutRclone(t)
	f := writeSyncFixture(t)
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")

	out, err := runCLIExpectErr(t, "--config", f.configPath, "sync", "pics")
	if !strings.Contains(err.Error(), "never been indexed") &&
		!strings.Contains(out, "never been indexed") {
		t.Fatalf("expected unindexed-volume error, got err=%v out=%q", err, out)
	}
}

func TestCLISyncHappyPath(t *testing.T) {
	withoutRclone(t)
	f := writeSyncFixture(t)
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")
	writeTestFile(t, filepath.Join(f.volumeDir, "b.txt"), "beta")

	runCLI(t, "--config", f.configPath, "index", f.volumeName)
	out := runCLI(t, "--config", f.configPath, "sync", "pics")
	if !strings.Contains(out, "status=success") {
		t.Fatalf("sync did not report success: %s", out)
	}
	if !strings.Contains(out, "transferred=2") {
		t.Fatalf("expected transferred=2 in summary: %s", out)
	}
	for _, name := range []string{"a.txt", "b.txt"} {
		path := filepath.Join(f.destDir, f.volumeName, name)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("destination missing %s: %v", path, err)
		}
	}
}

// TestCLISyncAlreadyCorrect covers F7: a second sync of an unchanged
// volume reports already_correct so an in-sync no-op is distinguishable
// from an empty one (transferred=0 alone is ambiguous).
func TestCLISyncAlreadyCorrect(t *testing.T) {
	withoutRclone(t)
	f := writeSyncFixture(t)
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")
	writeTestFile(t, filepath.Join(f.volumeDir, "b.txt"), "beta")
	runCLI(t, "--config", f.configPath, "index", f.volumeName)
	runCLI(t, "--config", f.configPath, "sync", "pics") // first sync transfers
	out := runCLI(t, "--config", f.configPath, "sync", "pics")
	if !strings.Contains(out, "transferred=0") || !strings.Contains(out, "already_correct=2") {
		t.Fatalf("second sync should report transferred=0 already_correct=2: %q", out)
	}
}

func TestCLISyncUnknownDestinationFlag(t *testing.T) {
	f := writeSyncFixture(t)
	_, err := runCLIExpectErr(t, "--config", f.configPath, "sync", "pics", "--to", "ghost")
	if !strings.Contains(err.Error(), "unknown destination") {
		t.Fatalf("expected unknown-destination error, got %v", err)
	}
}

// TestCLISyncKopiaDestination drives `squirrel sync` against a
// kopia-typed destination through a fake kopia binary on PATH, pinning
// the wiring end to end: PairsFor accepts the destination as a sync_to
// target, the handler runs connect → snapshot create → verify, and the
// per-pair output line renders the snapshot's own numbers.
func TestCLISyncKopiaDestination(t *testing.T) {
	requireRcloneCLI(t)
	if runtime.GOOS == "windows" {
		t.Skip("fake kopia shim is a POSIX shell script")
	}
	root := t.TempDir()
	volumeDir := filepath.Join(root, "pics")
	if err := os.MkdirAll(volumeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(volumeDir, "a.txt"), "alpha")

	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	shim := "#!/bin/sh\n" + `case "$1 $2" in
"repository connect"|"snapshot verify") exit 0 ;;
"snapshot create") echo '{"id":"snap123","rootEntry":{"summ":{"size":5,"files":1}}}' ;;
*) echo "unexpected kopia subcommand: $*" >&2; exit 64 ;;
esac
`
	writeTestFile(t, filepath.Join(binDir, "kopia"), shim)
	if err := os.Chmod(filepath.Join(binDir, "kopia"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	configPath := filepath.Join(root, "config.toml")
	writeTestFile(t, configPath, `
db = "`+filepath.Join(root, "index.db")+`"

[destinations.mirror]
type     = "kopia"
root     = "`+filepath.Join(root, "repo")+`"
password = "hunter2"

[volumes.pics]
path    = "`+volumeDir+`"
sync_to = ["mirror"]
`)

	runCLI(t, "--config", configPath, "index", "pics")
	out := runCLI(t, "--config", configPath, "sync", "pics")
	if !strings.Contains(out, "pics → mirror") || !strings.Contains(out, "status=success") {
		t.Fatalf("sync did not report success for the kopia pair:\n%s", out)
	}
	if !strings.Contains(out, "snapshot=snap123") || !strings.Contains(out, "verified=true") {
		t.Fatalf("output missing the kopia snapshot summary:\n%s", out)
	}
	// F11b: a kopia-only sync never touches rclone, so it must not print
	// the "rclone.conf updated" line.
	if strings.Contains(out, "rclone.conf updated") {
		t.Fatalf("kopia-only sync should not log an rclone.conf update:\n%s", out)
	}
}

func TestCLISyncRequiresConfig(t *testing.T) {
	// No config file at the chosen --config path: sync errors with a
	// pointer to the missing file instead of a generic IO error.
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "no-config.toml")
	_, err := runCLIExpectErr(t, "--config", missing, "sync", "pics")
	if !strings.Contains(err.Error(), "no config at") {
		t.Fatalf("expected missing-config error, got %v", err)
	}
}

// TestCLISyncDryRun is the CLI counterpart to the dry-run sync test in
// sync/. We verify (a) the command succeeds and prints a report, (b)
// nothing lands at the destination, and (c) no new runs row is recorded.
func TestCLISyncDryRun(t *testing.T) {
	withoutRclone(t)
	f := writeSyncFixture(t)
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", f.volumeName)

	runsBefore := runCLI(t, "--config", f.configPath, "runs")
	out := runCLI(t, "--config", f.configPath, "sync", "pics", "--dry-run")
	if !strings.Contains(out, "pics → scratch") {
		t.Fatalf("dry-run did not print pair line:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(f.destDir, f.volumeName, "a.txt")); err == nil {
		t.Fatalf("dry-run wrote to destination; want no-op")
	}
	runsAfter := runCLI(t, "--config", f.configPath, "runs")
	if runsBefore != runsAfter {
		t.Fatalf("dry-run added a runs row:\nbefore:\n%s\nafter:\n%s", runsBefore, runsAfter)
	}
}

// TestCLISyncMissingExplicitConfigErrors checks the tryLoadConfig
// disambiguation: a user-supplied --config path that doesn't exist must
// be an error rather than silently degrading to no-config behavior.
// This also indirectly covers the path-validation message format.
func TestCLISyncMissingExplicitConfigErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.toml")
	_, err := runCLIExpectErr(t, "--config", missing, "query", "--db", filepath.Join(t.TempDir(), "x.db"), "abc")
	if !strings.Contains(err.Error(), "no config at") {
		t.Fatalf("expected missing-config error when --config is explicit, got %v", err)
	}
}

func TestCLISyncRunsRowVisibleViaRunsCommand(t *testing.T) {
	withoutRclone(t)
	f := writeSyncFixture(t)
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")

	runCLI(t, "--config", f.configPath, "index", f.volumeName)
	runCLI(t, "--config", f.configPath, "sync", "pics")

	// `squirrel runs` should now show one sync row with destination=scratch.
	out := runCLI(t, "--config", f.configPath, "runs")
	if !strings.Contains(out, "sync") {
		t.Fatalf("runs output missing 'sync' kind: %s", out)
	}
	if !strings.Contains(out, "scratch") {
		t.Fatalf("runs output missing 'scratch' destination: %s", out)
	}
}

// TestSyncKeepsOneLocalSnapshotPerInvocation: one sync leaves one local index
// snapshot, its last, so `keep` reaches back over earlier syncs even when it is
// lower than the number of pairs, while every destination and volume gets a
// snapshot from each pair's own run.
func TestSyncKeepsOneLocalSnapshotPerInvocation(t *testing.T) {
	withoutRclone(t)
	root := t.TempDir()
	body := "db = \"" + filepath.Join(root, "index.db") + "\"\n\n[backups]\nkeep = 2\n"
	volumes, destinations := []string{"docs", "photos"}, []string{"first", "second"}
	for _, d := range destinations {
		dir := filepath.Join(root, d)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		body += "\n[destinations." + d + "]\ntype = \"local\"\nroot = \"" + dir + "\"\n"
	}
	for _, v := range volumes {
		dir := filepath.Join(root, "volumes", v)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(dir, "a.txt"), v)
		body += "\n[volumes." + v + "]\npath = \"" + dir + "\"\nsync_to = [\"first\", \"second\"]\n"
	}
	cfgPath := writeCheckConfig(t, body)
	for _, v := range volumes {
		runCLI(t, "--config", cfgPath, "index", v)
	}

	runCLI(t, "--config", cfgPath, "sync", "--init")
	runCLI(t, "--config", cfgPath, "sync")

	snapshotsIn := func(dir ...string) []string {
		matches, err := filepath.Glob(filepath.Join(append(dir, "index-*.db")...))
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, len(matches))
		for i, m := range matches {
			names[i] = filepath.Base(m)
		}
		return names
	}
	uploaded := map[string]bool{}
	for _, v := range volumes {
		for _, d := range destinations {
			names := snapshotsIn(root, d, v, ".squirrel-index")
			if len(names) != 2 {
				t.Fatalf("%s/%s snapshots = %v, want one from each sync", d, v, names)
			}
			for _, n := range names {
				uploaded[n] = true
			}
		}
	}
	oldestFirst := slices.Sorted(maps.Keys(uploaded))
	if len(oldestFirst) != 8 {
		t.Fatalf("uploaded snapshots = %v, want one per pair and sync", oldestFirst)
	}
	lastOfEach := []string{oldestFirst[3], oldestFirst[7]}
	if local := snapshotsIn(root, "backups"); !slices.Equal(local, lastOfEach) {
		t.Errorf("local snapshots = %v, want the last one of each sync %v", local, lastOfEach)
	}
}
