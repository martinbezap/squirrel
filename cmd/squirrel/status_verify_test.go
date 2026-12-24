package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
