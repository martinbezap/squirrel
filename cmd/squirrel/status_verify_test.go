package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/volmark"
)

// A destination that can't give a file back keeps status amber, naming the
// command, until a verify reads everything.
func TestCLIStatusAmberWhileVerifyCannotReadAFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	root := t.TempDir()
	volumeDir, destDir := filepath.Join(root, "pics"), filepath.Join(root, "dst")
	for _, dir := range []string{volumeDir, destDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	writeTestFile(t, filepath.Join(volumeDir, "a.txt"), asObject("hello"))
	cfg := filepath.Join(root, "config.toml")
	writeTestFile(t, cfg, "db = \""+filepath.Join(root, "index.db")+"\"\n"+
		"[destinations.scratch]\ntype = \"local\"\nroot = \""+destDir+"\"\nformat = \"encrypted\"\n"+
		"[volumes.pics]\npath = \""+volumeDir+"\"\nsync_to = [\"scratch\"]\n")
	writeTestKey(t, cfg)
	runCLI(t, "--config", cfg, "index", "pics")
	runCLI(t, "--config", cfg, "sync", "pics", "--init")
	runCLI(t, "--config", cfg, "verify", "scratch")

	var objects []string
	err := filepath.WalkDir(filepath.Join(destDir, "objects"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			objects = append(objects, path)
		}
		return err
	})
	if err != nil || len(objects) != 1 {
		t.Fatalf("objects = %v, err = %v, want one", objects, err)
	}
	if err := os.Chmod(objects[0], 0); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(objects[0], 0o644) })
	if _, err := runCLIExpectErr(t, "--config", cfg, "verify", "scratch"); err == nil {
		t.Fatal("verify of an unreadable object succeeded")
	}

	out, err := runCLIExpectErr(t, "--config", cfg, "status")
	var ec exitCodeError
	if !errors.As(err, &ec) || ec.code != 1 {
		t.Fatalf("status = %v, want exit code 1:\n%s", err, out)
	}
	statusLineWith(t, out, "scratch", "verify-failed")
	line := statusLineWith(t, out, "scratch: verify failed", "run `squirrel verify scratch`")
	if !strings.Contains(line, "permission denied") {
		t.Errorf("line lacks the recorded reason: %q", line)
	}

	if err := os.Chmod(objects[0], 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	runCLI(t, "--config", cfg, "verify", "scratch")
	out = runCLI(t, "--config", cfg, "status")
	if !strings.Contains(out, "overall: green") || strings.Contains(out, "verify failed") {
		t.Fatalf("want green after a full pass:\n%s", out)
	}
}

// mirrorCLI is a volume synced to the local mirror usb.
type mirrorCLI struct {
	config, volume, mirror string
}

// setupMirrorCLI writes the named files, syncs them to usb and to each spare
// mirror, and verifies usb.
func setupMirrorCLI(t *testing.T, files map[string]string, spares ...string) mirrorCLI {
	t.Helper()
	root := t.TempDir()
	m := mirrorCLI{
		config: filepath.Join(root, "config.toml"),
		volume: filepath.Join(root, "pics"),
		mirror: filepath.Join(root, "usb"),
	}
	config := "db = \"" + filepath.Join(root, "index.db") + "\"\n"
	targets := append([]string{"usb"}, spares...)
	for i, name := range targets {
		dir := filepath.Join(root, name)
		config += "[destinations." + name + "]\ntype = \"local\"\nroot = \"" + dir + "\"\nformat = \"mirror\"\n"
		targets[i] = strconv.Quote(name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	writeTestFile(t, m.config, config+"[volumes.pics]\npath = \""+m.volume+"\"\nsync_to = ["+
		strings.Join(targets, ", ")+"]\noffload_requires = [\"usb\"]\noffload_min_age = \"0s\"\n")
	if err := os.MkdirAll(m.volume, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for name, content := range files {
		writeTestFile(t, filepath.Join(m.volume, name), content)
	}
	m.run(t, "index", "pics")
	m.run(t, "sync", "pics", "--init")
	m.run(t, "verify", "usb")
	return m
}

func (m mirrorCLI) run(t *testing.T, args ...string) string {
	t.Helper()
	return runCLI(t, append([]string{"--config", m.config}, args...)...)
}

// offload frees a.txt of pics.
func (m mirrorCLI) offload(t *testing.T) {
	t.Helper()
	if out := m.run(t, "offload", "pics", "a.txt"); !strings.Contains(out, "offloaded=1 ") {
		t.Fatalf("offload:\n%s", out)
	}
}

// loseCopy deletes usb's copy of a.txt and has a verify pass find it.
func (m mirrorCLI) loseCopy(t *testing.T) {
	t.Helper()
	if err := os.Remove(filepath.Join(m.mirror, "pics", "a.txt")); err != nil {
		t.Fatalf("remove copy: %v", err)
	}
	out, err := runCLIExpectErr(t, "--config", m.config, "verify", "usb")
	if err == nil || !strings.Contains(out, "ALARM usb:") {
		t.Fatalf("verify with a copy gone = %v:\n%s", err, out)
	}
}

func (m mirrorCLI) wantRed(t *testing.T) {
	t.Helper()
	out, err := runCLIExpectErr(t, "--config", m.config, "status")
	var ec exitCodeError
	if !errors.As(err, &ec) || ec.code != 2 {
		t.Fatalf("status = %v, want exit code 2:\n%s", err, out)
	}
	statusLineWith(t, out, "usb", "alarm")
}

func (m mirrorCLI) wantGreen(t *testing.T) {
	t.Helper()
	out := m.run(t, "status")
	if !strings.Contains(out, "overall: green") || strings.Contains(out, "verify failed") {
		t.Fatalf("want green:\n%s", out)
	}
}

// A mirror lacking a copy stays red through clean and unrelated failed passes,
// until a sync writes the copy again.
func TestCLIStatusRedUntilSyncRewritesALostCopy(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	m.loseCopy(t)
	m.run(t, "verify", "usb")
	m.wantRed(t)

	marker := filepath.Join(m.mirror, "pics", volmark.MarkerName)
	if err := os.Rename(marker, marker+".aside"); err != nil {
		t.Fatalf("rename marker: %v", err)
	}
	if _, err := runCLIExpectErr(t, "--config", m.config, "verify", "usb"); err == nil {
		t.Fatal("verify passed without the volume marker")
	}
	if err := os.Rename(marker+".aside", marker); err != nil {
		t.Fatalf("rename marker back: %v", err)
	}
	m.run(t, "verify", "usb")
	m.wantRed(t)

	m.run(t, "sync", "pics")
	m.run(t, "verify", "usb")
	m.wantGreen(t)
}

// A lost copy whose content the mirror holds at another path ends with the
// next clean pass.
func TestCLIStatusGreenWhenTheMirrorHoldsALostCopyElsewhere(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "same", "twin.txt": "same"})
	m.loseCopy(t)
	m.run(t, "verify", "usb")
	m.wantGreen(t)
}

// The guide's steps for an offloaded file, `restore` from another destination
// and `index`, and then the sync the kept alarm names end in green.
func TestCLIVerifyLeadsAnOffloadedLossBackToGreen(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"}, "spare")
	m.offload(t)
	m.loseCopy(t)
	kept := m.run(t, "verify", "usb")
	m.wantRed(t)

	const push = "sync pics --to usb"
	if !strings.Contains(kept, "`squirrel "+push+"`") {
		t.Fatalf("verify does not name `squirrel %s`:\n%s", push, kept)
	}
	m.run(t, "restore", "pics", "--from", "spare", "--in-place")
	m.run(t, "index", "pics")
	m.run(t, strings.Fields(push)...)
	if out := m.run(t, "verify", "usb"); !strings.Contains(out, "standing alarm cleared") {
		t.Fatalf("verify after the repair:\n%s", out)
	}
	m.wantGreen(t)
}

// A destination no volume names has no row, so its alarm is a red line of its
// own, on every scope, until `verify clear-alarm`.
func TestCLIStatusRedWhileADestinationNoVolumeNamesIsInAlarm(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"}, "spare")
	config, err := os.ReadFile(m.config)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	untargeted := strings.Replace(string(config), `sync_to = ["usb", "spare"]`+"\n"+`offload_requires = ["usb"]`, `sync_to = ["spare"]`, 1)
	writeTestFile(t, m.config, untargeted)
	m.wantGreen(t)
	m.loseCopy(t)
	m.run(t, "verify", "usb")

	for _, scope := range [][]string{{"status"}, {"status", "pics"}} {
		out, err := runCLIExpectErr(t, append([]string{"--config", m.config}, scope...)...)
		var ec exitCodeError
		if !errors.As(err, &ec) || ec.code != 2 {
			t.Fatalf("%v = %v, want exit code 2:\n%s", scope, err, out)
		}
		statusLineWith(t, out, "usb: alarm raised ", "ago: mirror copies changed or missing; run `squirrel verify usb`")
	}

	m.run(t, "verify", "clear-alarm", "usb")
	m.wantGreen(t)
}

// wantGoneFile asserts that out has the line for the one tombstoned file and is
// green, with no verify finding left.
func wantGoneFile(t *testing.T, out string) {
	t.Helper()
	wantContains(t, out, "1 offloaded file is gone forever, which you accepted", "overall: green")
	if strings.Contains(out, "verify failed") || strings.Contains(out, "no proven copy") {
		t.Errorf("a verify finding or an amber line is left:\n%s", out)
	}
}

// wantAmberForALostFile asserts that out holds at amber for the one offloaded
// file without a copy, named first, with no verify finding left.
func wantAmberForALostFile(t *testing.T, out, first string) {
	t.Helper()
	wantContains(t, out, "1 offloaded file has no proven copy ("+first+"):", "overall: amber")
	if strings.Contains(out, "verify failed") {
		t.Errorf("a verify finding is left:\n%s", out)
	}
}

// With no copy left, the kept alarm names what was lost and the guide. `verify
// ack` ends it and leaves the folder at amber, and a tombstone turns it green
// with a line that lists the file.
func TestCLIStatusAfterAnAcknowledgedLossOfTheOnlyCopy(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	m.offload(t)
	m.loseCopy(t)
	kept := m.run(t, "verify", "usb")
	for _, want := range []string{`it still lacks "pics/a.txt": `, `"A mirror copy is gone or changed"`, "squirrel verify clear-alarm usb"} {
		if !strings.Contains(kept, want) {
			t.Errorf("verify does not say %q:\n%s", want, kept)
		}
	}
	m.run(t, "verify", "clear-alarm", "usb")
	m.run(t, "verify", "usb")
	out, _ := runCLIExpectErr(t, "--config", m.config, "status")
	wantAmberForALostFile(t, out, "a.txt")
	wantContains(t, m.run(t, "tombstone", "pics", "a.txt"), "1 offloaded file of pics has a tombstone now:")
	wantGoneFile(t, m.run(t, "status"))
	wantContains(t, m.run(t, "tombstone", "pics"), "1 offloaded file of pics is gone forever", "a.txt")
}
