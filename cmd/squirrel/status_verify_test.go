package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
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
	writeTestFile(t, filepath.Join(volumeDir, "a.txt"), "hello")
	cfg := filepath.Join(root, "config.toml")
	writeTestFile(t, cfg, "db = \""+filepath.Join(root, "index.db")+"\"\n"+
		"[destinations.scratch]\ntype = \"local\"\nroot = \""+destDir+"\"\nlayout = \"packed\"\npack_threshold = \"1B\"\n"+
		"[volumes.pics]\npath = \""+volumeDir+"\"\nsync_to = [\"scratch\"]\n")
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
		config += "[destinations." + name + "]\ntype = \"local\"\nroot = \"" + dir + "\"\nlayout = \"mirror\"\n"
		targets[i] = strconv.Quote(name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	writeTestFile(t, m.config, config+"[volumes.pics]\npath = \""+m.volume+"\"\nsync_to = ["+
		strings.Join(targets, ", ")+"]\noffload_requires = [\"usb\"]\n")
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

func (m mirrorCLI) offload(t *testing.T, rel string) {
	t.Helper()
	if out := m.run(t, "offload", "pics", rel); !strings.Contains(out, "offloaded=1 ") {
		t.Fatalf("offload:\n%s", out)
	}
}

// loseCopy deletes usb's copy of rel and has a verify pass find it.
func (m mirrorCLI) loseCopy(t *testing.T, rel string) {
	t.Helper()
	if err := os.Remove(filepath.Join(m.mirror, "pics", rel)); err != nil {
		t.Fatalf("remove copy: %v", err)
	}
	out, err := runCLIExpectErr(t, "--config", m.config, "verify", "usb")
	if err == nil || !strings.Contains(out, "ALARM usb:") {
		t.Fatalf("verify with %s gone = %v:\n%s", rel, err, out)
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
	m.loseCopy(t, "a.txt")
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
	m.loseCopy(t, "a.txt")
	m.run(t, "verify", "usb")
	m.wantGreen(t)
}

// The commands the kept alarm names bring an offloaded file back from another
// destination and end in green.
func TestCLIVerifyLeadsAnOffloadedLossBackToGreen(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"}, "spare")
	m.offload(t, "a.txt")
	m.loseCopy(t, "a.txt")
	kept := m.run(t, "verify", "usb")
	m.wantRed(t)

	quoted := regexp.MustCompile("`squirrel ([^`]+)`")
	commands := map[string]string{}
	for _, match := range quoted.FindAllStringSubmatch(kept, -1) {
		command := strings.ReplaceAll(match[1], "<other destination>", "spare")
		verb, _, _ := strings.Cut(command, " ")
		commands[verb] = command
	}
	for _, verb := range []string{"restore", "index", "sync"} {
		if commands[verb] == "" {
			t.Fatalf("verify names no `squirrel %s`:\n%s", verb, kept)
		}
		m.run(t, strings.Fields(commands[verb])...)
	}
	if out := m.run(t, "verify", "usb"); !strings.Contains(out, "standing alarm cleared") {
		t.Fatalf("verify after the repair:\n%s", out)
	}
	m.wantGreen(t)
}

// With no copy left, the kept alarm names what was lost and `verify ack` ends
// it.
func TestCLIStatusGreenAfterAnAcknowledgedLoss(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	m.offload(t, "a.txt")
	m.loseCopy(t, "a.txt")
	kept := m.run(t, "verify", "usb")
	for _, want := range []string{`the copy "pics/a.txt" it lost`, "squirrel verify ack usb"} {
		if !strings.Contains(kept, want) {
			t.Errorf("verify does not say %q:\n%s", want, kept)
		}
	}
	m.run(t, "verify", "ack", "usb")
	m.run(t, "verify", "usb")
	m.wantGreen(t)
}

// A key file that opens nothing on an encrypted destination keeps status amber
// until the key is back and a pass succeeded.
func TestCLIStatusAmberWhileNoKeyOpensTheDestination(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	f.newKeys(1)
	f.push("one")
	f.squirrel("verify", "vault")
	kit := f.keyFile()
	f.setKeyFile(newKeyPool(t)['X']+"\n", 0o600)
	var verify bytes.Buffer
	if err := f.run(strings.NewReader(""), &verify, "verify", "vault"); err == nil || !strings.Contains(verify.String(), "no key in ") {
		t.Fatalf("verify with another key: %v\n%s", err, verify.String())
	}

	var status bytes.Buffer
	err := f.run(strings.NewReader(""), &status, "status")
	var ec exitCodeError
	if !errors.As(err, &ec) || ec.code != 1 {
		t.Fatalf("status = %v, want exit code 1:\n%s", err, status.String())
	}
	statusLineWith(t, status.String(), "vault: verify failed", "no key in ")

	f.setKeyFile(kit, 0o600)
	f.squirrel("verify", "vault")
	if out := f.squirrel("status"); strings.Contains(out, "verify failed") || !strings.Contains(out, "overall: green") {
		t.Fatalf("want green after a pass with the key back:\n%s", out)
	}
}
