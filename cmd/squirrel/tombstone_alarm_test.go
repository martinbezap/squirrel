package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	alarmEnded = " is no longer in alarm: every file it lost has a tombstone.\n"
	alarmStays = " is still in alarm. To end the alarm: `squirrel verify clear-alarm "
)

// removeAll deletes each of the files below root.
func removeAll(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
}

// onlyPack returns the one pack that the destination at root holds.
func onlyPack(t *testing.T, root string) string {
	t.Helper()
	packs, err := filepath.Glob(filepath.Join(root, "packs", "*"))
	packs = slices.DeleteFunc(packs, func(p string) bool { return strings.HasPrefix(filepath.Base(p), "map-") })
	if err != nil || len(packs) != 1 {
		t.Fatalf("packs = %v, %v; want one", packs, err)
	}
	return packs[0]
}

// A content that two folders offloaded is accepted once each file of it has a
// tombstone.
func TestCLITombstoneAlarmWaitsForEveryFileOfTheContent(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "copy.txt": "hello", "b.txt": "other"})
	m.run(t, "offload", "pics", "a.txt", "copy.txt")
	removeAll(t, filepath.Join(m.mirror, "pics"), "a.txt", "copy.txt")
	_, _ = runCLIExpectErr(t, "--config", m.config, "verify", "usb")

	wantContains(t, m.run(t, "tombstone", "pics", "a.txt"), "usb"+alarmStays)
	m.wantRed(t)
	wantContains(t, m.run(t, "tombstone", "pics", "copy.txt"), "usb"+alarmEnded)
	m.wantGreen(t)
}

// A mirror's later check names no loss a second time and passes, while the alarm
// stands until the file is accepted.
func TestCLITombstoneEndsAnAlarmThatALaterCheckKept(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	m.offload(t)
	m.loseCopy(t)
	wantContains(t, m.run(t, "verify", "usb"), "missing=0 ")
	m.wantRed(t)

	wantContains(t, m.run(t, "tombstone", "pics", "a.txt"), "usb"+alarmEnded)
	m.wantGreen(t)
}

// A destination without a single proven copy keeps its alarm: a check there
// could confirm nothing.
func TestCLITombstoneKeepsTheAlarmOfADestinationThatLostEverything(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello"})
	m.offload(t)
	m.loseCopy(t)

	wantContains(t, m.run(t, "tombstone", "pics", "a.txt"), "usb"+alarmStays)
	m.wantRed(t)
}

// A lost pack is accepted only once each file it holds is: one that is still on
// disk keeps the alarm. The files are indexed one by one, which fixes the order
// of their contents: the one on disk sits between the two that are accepted, so
// that judging the pack by its first or its last member would end the alarm.
func TestCLITombstoneKeepsTheAlarmOfAPackWithAFileThatIsWanted(t *testing.T) {
	m := newMachine(t, "layout = \"packed\"\nencrypted = false\n", "docs")
	docs := m.path("docs")
	removeAll(t, docs, filepath.Join("sub", "b.txt"))
	runCLI(t, "--config", m.cfgPath, "index", "docs")
	writeTestFile(t, filepath.Join(docs, "sub", "b.txt"), "docs beta")
	runCLI(t, "--config", m.cfgPath, "index", "docs")
	writeTestFile(t, filepath.Join(docs, "last.txt"), "docs last")
	m.indexAndSync(t, "--init")
	first := onlyPack(t, m.dest)
	writeTestFile(t, filepath.Join(docs, "c.txt"), "docs gamma")
	m.indexAndSync(t)
	runCLI(t, "--config", m.cfgPath, "offload", "docs", "a.txt", "last.txt")
	removeAll(t, filepath.Dir(first), filepath.Base(first))
	_, _ = runCLIExpectErr(t, "--config", m.cfgPath, "verify", "backup")

	wantContains(t, runCLI(t, "--config", m.cfgPath, "tombstone", "docs", "a.txt", "last.txt"), "backup"+alarmStays)
}

// One tombstone ends the alarm of a destination and of a machine that both lost
// the file, and a later loss raises each again.
func TestCLITombstoneEndsTheAlarmOfADestinationAndAMachine(t *testing.T) {
	f := newHubFixture(t)
	root := filepath.Join(t.TempDir(), "usb")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	config := string(readTestFile(t, f.configPath))
	writeTestFile(t, f.configPath, strings.Replace(config, "sync_to = [\"nas\"]", "sync_to = [\"nas\", \"usb\"]", 1)+
		fmt.Sprintf("[destinations.usb]\ntype = \"local\"\nroot = %q\nlayout = \"mirror\"\n", root))
	writeTestFile(t, filepath.Join(f.laptop, "kept.txt"), "kept")
	f.run("index", "pics")
	f.run("sync", "pics", "--init")

	for _, name := range []string{"a.txt", "b.txt"} {
		f.free(name)
		removeAll(t, filepath.Join(root, "pics"), name)
		f.hubRemoves(name)
		f.fails("verify", "usb")
		f.fails("verify", "nas")
		requireContains(t, f.fails("status"), "overall: red")

		requireContains(t, f.run("tombstone", "pics", name), "nas"+alarmEnded, "usb"+alarmEnded)

		out := f.run("status")
		requireContains(t, out, "overall: green", "gone forever")
		requireLacks(t, out, "verify failed", "is lost", "no proven copy")
		f.run("verify")
		requireContains(t, f.run("status"), "overall: green")
	}
}

// An index installed from a snapshot undoes the acceptance that ended an alarm:
// status stays off green until the loss is named and accepted again.
func TestCLITombstoneAlarmEndIsUndoneByARestoredIndex(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	m.offload(t)
	m.loseCopy(t)
	m.run(t, "tombstone", "pics", "a.txt")
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	m.run(t, "db", "backup", "--to", snapshot)
	m.run(t, "db", "restore", snapshot)

	out, _ := runCLIExpectErr(t, "--config", m.config, "status")
	wantContains(t, out, "1 offloaded file has no proven copy (a.txt)", "overall: amber")
	_, _ = runCLIExpectErr(t, "--config", m.config, "verify", "usb")
	m.wantRed(t)
	wantContains(t, m.run(t, "tombstone", "pics", "a.txt"), "usb"+alarmEnded)
	m.run(t, "sync", "pics")
	m.wantGreen(t)
}
