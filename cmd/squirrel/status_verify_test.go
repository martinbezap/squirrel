package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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

// mirrorCLI is a volume synced to a local mirror.
type mirrorCLI struct {
	config, volume, mirror string
}

// setupMirrorCLI writes the named files, syncs them and verifies the mirror.
func setupMirrorCLI(t *testing.T, files map[string]string) mirrorCLI {
	t.Helper()
	root := t.TempDir()
	m := mirrorCLI{
		config: filepath.Join(root, "config.toml"),
		volume: filepath.Join(root, "pics"),
		mirror: filepath.Join(root, "dst"),
	}
	for _, dir := range []string{m.volume, m.mirror} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	for name, content := range files {
		writeTestFile(t, filepath.Join(m.volume, name), content)
	}
	writeTestFile(t, m.config, "db = \""+filepath.Join(root, "index.db")+"\"\n"+
		"[destinations.usb]\ntype = \"local\"\nroot = \""+m.mirror+"\"\nlayout = \"mirror\"\n"+
		"[volumes.pics]\npath = \""+m.volume+"\"\nsync_to = [\"usb\"]\noffload_requires = [\"usb\"]\n")
	m.run(t, "index", "pics")
	m.run(t, "sync", "pics", "--init")
	m.run(t, "verify", "usb")
	return m
}

func (m mirrorCLI) run(t *testing.T, args ...string) string {
	t.Helper()
	return runCLI(t, append([]string{"--config", m.config}, args...)...)
}

// loseCopy deletes the mirror's copy of rel and has a verify pass find it.
func (m mirrorCLI) loseCopy(t *testing.T, rel string) {
	t.Helper()
	if err := os.Remove(filepath.Join(m.mirror, "pics", rel)); err != nil {
		t.Fatalf("remove copy: %v", err)
	}
	if _, err := runCLIExpectErr(t, "--config", m.config, "verify", "usb"); err == nil {
		t.Fatalf("verify passed with %s gone", rel)
	}
}

// wantAmber asserts status names the failed verify and the repair of a mirror.
func (m mirrorCLI) wantAmber(t *testing.T) {
	t.Helper()
	out, err := runCLIExpectErr(t, "--config", m.config, "status")
	var ec exitCodeError
	if !errors.As(err, &ec) || ec.code != 1 {
		t.Fatalf("status = %v, want exit code 1:\n%s", err, out)
	}
	statusLineWith(t, out, "usb: verify failed", `see "A mirror copy is gone or changed"`)
}

func (m mirrorCLI) wantGreen(t *testing.T) {
	t.Helper()
	out := m.run(t, "status")
	if !strings.Contains(out, "overall: green") || strings.Contains(out, "verify failed") {
		t.Fatalf("want green:\n%s", out)
	}
}

// A mirror lacking a copy of a file on this machine stays amber through clean
// and unrelated failed passes, until a sync writes the copy again.
func TestCLIStatusAmberUntilSyncRewritesALostCopy(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	m.loseCopy(t, "a.txt")
	m.run(t, "verify", "usb")
	m.wantAmber(t)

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
	m.wantAmber(t)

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

// An acknowledged loss of an offloaded file ends with the next clean pass.
func TestCLIStatusGreenAfterAnAcknowledgedLoss(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	if out := m.run(t, "offload", "pics", "a.txt"); !strings.Contains(out, "offloaded=1 ") {
		t.Fatalf("offload:\n%s", out)
	}
	m.loseCopy(t, "a.txt")
	m.run(t, "verify", "ack", "usb")
	m.run(t, "verify", "usb")
	m.wantGreen(t)
}
