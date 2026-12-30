package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCLIPackedOnLocal: a packed destination on a local disk, holding a file
// in a pack or as an object of its own, syncs, verifies and restores, and
// the sync fingerprints what it landed.
func TestCLIPackedOnLocal(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"pack", "alpha"},
		{"object", asObject("alpha")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := writeSyncFixture(t)
			cfg, err := os.ReadFile(f.configPath)
			if err != nil {
				t.Fatal(err)
			}
			cfg = []byte(strings.Replace(string(cfg), `format = "mirror"`, `format = "encrypted"`, 1))
			if err := os.WriteFile(f.configPath, cfg, 0o600); err != nil {
				t.Fatal(err)
			}
			writeTestKey(t, f.configPath)
			if err := os.RemoveAll(filepath.Join(f.destDir, f.volumeName)); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), tc.content)
			runCLI(t, "--config", f.configPath, "index", f.volumeName)

			out := runCLI(t, "--config", f.configPath, "sync", "pics", "--init")
			if !strings.Contains(out, "status=success") || !strings.Contains(out, "fingerprints=1") {
				t.Fatalf("sync output = %q, want a fingerprinted success", out)
			}
			if out := runCLI(t, "--config", f.configPath, "verify", "scratch"); !strings.Contains(out, "mismatched=0 missing=0") {
				t.Fatalf("verify output = %q, want a clean pass", out)
			}
			to := t.TempDir()
			runCLI(t, "--config", f.configPath, "restore", "pics", "--from", "scratch", "--to", to)
			if got, err := os.ReadFile(filepath.Join(to, "a.txt")); err != nil || string(got) != tc.content {
				t.Fatalf("restored a.txt holds %d bytes, %v; want %d", len(got), err, len(tc.content))
			}
		})
	}
}
