package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A loss on a drive says nothing about the copy a machine was given later, so
// the file stays unclear for as long as that machine may hold it.
func TestCLITombstoneUnclearWhileAMachineOutsideTheConfigMayHoldTheFile(t *testing.T) {
	for _, drive := range []string{"retired", "kept"} {
		t.Run(drive, func(t *testing.T) {
			f := newHubFixture(t)
			freeFromHubAfterALossOnADrive(t, f, drive == "kept")

			out := f.fails("status")
			requireContains(t, out, "1 offloaded file has no proven copy (a.txt)", "overall: amber")
			requireLacks(t, out, "accepted")
			out = f.run("tombstone", "pics")
			requireContains(t, out, "maybe at nas (not in the config)", "a.txt")
			requireLacks(t, out, "gone forever")
			requireContains(t, f.run("tombstone", "pics", "--yes"), "No file of pics got a tombstone.")
			requireContains(t, f.fails("status"), "overall: amber")

			requireContains(t, f.run("tombstone", "pics", "a.txt", "--yes"), "1 offloaded file of pics has a tombstone now:")
			requireContains(t, f.run("tombstone", "pics"), "1 offloaded file of pics is gone forever:")
		})
	}
}

// freeFromHubAfterALossOnADrive loses the drive's copy of a.txt and accepts
// that with `verify ack`, then frees the file at nas and takes nas out of the
// config. The drive stays in the config only if keepDrive is set.
func freeFromHubAfterALossOnADrive(t *testing.T, f *hubFixture, keepDrive bool) {
	t.Helper()
	withHub := string(readTestFile(t, f.configPath))
	root := filepath.Join(t.TempDir(), "usb")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	drive := fmt.Sprintf("[destinations.usb]\ntype = \"local\"\nroot = %q\nlayout = \"mirror\"\n", root)
	writeTestFile(t, f.configPath, strings.Replace(withHub,
		"sync_to = [\"nas\"]\noffload_requires = [\"nas\"]\n", "sync_to = [\"usb\"]\n", 1)+drive)
	writeTestFile(t, filepath.Join(f.laptop, "a.txt"), "content of a.txt")
	f.run("index", "pics")
	f.run("sync", "pics", "--init")
	if err := os.Remove(filepath.Join(root, "pics", "a.txt")); err != nil {
		t.Fatal(err)
	}
	f.fails("verify", "usb")
	f.run("verify", "ack", "usb")

	if keepDrive {
		withHub += drive
	}
	writeTestFile(t, f.configPath, withHub)
	f.run("sync", "pics")
	f.run("offload", "pics", "a.txt")

	gone := withoutNas(withHub)
	if keepDrive {
		gone += drive
	}
	writeTestFile(t, f.configPath, gone)
}

// withoutNas is a hubFixture config as it reads once nas has left it.
func withoutNas(config string) string {
	config, _, _ = strings.Cut(config, "[nodes.nas]")
	return strings.Replace(config, "sync_to = [\"nas\"]\noffload_requires = [\"nas\"]\n", "", 1)
}

// The only copy lost stays named after its alarm ended, until it has a
// tombstone, and the next offload of the same file needs one of its own.
func TestCLITombstoneCountsForTheOffloadItWasPlacedFor(t *testing.T) {
	f := newHubFixture(t)
	dir := filepath.Dir(f.configPath)
	nasConfig := filepath.Join(dir, "nas.toml")
	writeTestFile(t, nasConfig, fmt.Sprintf("db = %q\nnode_name = \"nas\"\n[volumes.pics]\npath = %q\n",
		filepath.Join(dir, "nas.db"), f.hubs))
	loseAndAck := func() {
		f.free("a.txt")
		f.hubRemoves("a.txt")
		runCLI(t, "--config", nasConfig, "index", "pics")
		f.fails("verify", "nas")
		f.run("verify", "ack", "nas")
		f.run("verify", "nas")
	}
	wantAmber := func() {
		out := f.fails("status")
		requireContains(t, out, "1 offloaded file has no proven copy (a.txt)", "overall: amber")
		requireLacks(t, out, "accepted")
	}

	loseAndAck()
	wantAmber()
	requireContains(t, f.run("tombstone", "pics", "--yes"), "1 offloaded file of pics has a tombstone now:", "a.txt")
	wantGoneFile(t, f.run("status"))

	f.free("a.txt")
	config := string(readTestFile(t, f.configPath))
	writeTestFile(t, f.configPath, withoutNas(config))
	wantAmber()
	writeTestFile(t, f.configPath, config)

	loseAndAck()
	wantAmber()
	requireContains(t, f.run("tombstone", "pics"), "no longer counts")
	f.run("tombstone", "pics", "--yes")
	wantGoneFile(t, f.run("status"))
}

// A tombstone for the only copy a mirror lost ends the alarm, and the next
// check turns status green.
func TestCLITombstoneEndsAnAlarmAboutNothingElse(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	m.offload(t)
	m.loseCopy(t)

	wantContains(t, m.run(t, "tombstone", "pics", "--yes"), "usb is no longer in alarm", "run `squirrel verify usb`")
	m.run(t, "verify", "usb")
	wantGoneFile(t, m.run(t, "status"))
}

// On a packed destination the alarm ends only where every file in the lost pack
// has a tombstone.
func TestCLITombstoneAndALostPack(t *testing.T) {
	for name, tc := range map[string]struct{ offload, says string }{
		"every file offloaded":     {".", "backup is no longer in alarm, but it has no copy left"},
		"one file still on a disk": {"a.txt", "backup stays in alarm: it also lost copies of files without a tombstone"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, "layout = \"packed\"\nencrypted = false\n", "docs")
			m.indexAndSync(t, "--init")
			runCLI(t, "--config", m.cfgPath, "offload", "docs", tc.offload)
			m.loseObjectsAndPacks(t)
			_, _ = runCLIExpectErr(t, "--config", m.cfgPath, "verify", "backup")

			wantContains(t, runCLI(t, "--config", m.cfgPath, "tombstone", "docs", "--yes"), tc.says)
		})
	}
}

// A tombstone for the only copy a machine lost ends that machine's alarm, and
// the next check turns status green.
func TestCLITombstoneEndsTheAlarmOfAMachine(t *testing.T) {
	f := newHubFixture(t)
	f.free("a.txt")
	f.hubRemoves("a.txt")
	f.fails("verify", "nas")

	requireContains(t, f.run("tombstone", "pics", "--yes"), "nas is no longer in alarm")
	f.run("verify", "nas")
	wantGoneFile(t, f.run("status"))
}

// A mirror that lost its only file has nothing a check could confirm, so the
// output names the reset.
func TestCLITombstoneOnAMirrorThatHasNoCopyLeft(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello"})
	m.offload(t)
	m.loseCopy(t)

	wantContains(t, m.run(t, "tombstone", "pics", "--yes"),
		"usb is no longer in alarm, but it has no copy left. Run `squirrel destination reset usb --dry-run`")
	m.run(t, "destination", "reset", "usb", "--yes")
	wantContains(t, m.run(t, "tombstone", "pics"), "1 offloaded file of pics is gone forever:", "a.txt")
}
