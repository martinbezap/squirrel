package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIStatusNamesWhatTheIndexCouldNotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks bypassed when running as root")
	}
	for _, unreadable := range []string{"secret.jpg", "2026"} {
		t.Run(unreadable, func(t *testing.T) {
			cfg := writeStatusConfig(t)
			vol := filepath.Join(filepath.Dir(cfg), "pics")
			runCLI(t, "--config", cfg, "index", "pics")
			runCLI(t, "--config", cfg, "sync", "pics", "--init")

			path := filepath.Join(vol, unreadable)
			if unreadable == "2026" {
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
			} else {
				writeTestFile(t, path, "only copy")
			}
			if err := os.Chmod(path, 0); err != nil {
				t.Fatalf("chmod: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
			_, _ = runCLIExpectErr(t, "--config", cfg, "index", "pics")

			out, err := runCLIExpectErr(t, "--config", cfg, "status")
			want := `incomplete: couldn't read 1 path: "` + unreadable + `"; deletions in this folder wait`
			if err == nil || !strings.Contains(out, want) || !strings.Contains(out, "overall: amber") {
				t.Fatalf("status (err %v), want amber with %q:\n%s", err, want, out)
			}

			if err := os.Chmod(path, 0o755); err != nil {
				t.Fatalf("chmod: %v", err)
			}
			runCLI(t, "--config", cfg, "index", "pics")
			runCLI(t, "--config", cfg, "sync", "pics")
			if out := runCLI(t, "--config", cfg, "status"); !strings.Contains(out, "overall: green") {
				t.Fatalf("status after a good index, want green:\n%s", out)
			}
		})
	}
}

func TestCLIStatusNamesAFailedIndex(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks bypassed when running as root")
	}
	for name, indexedBefore := range map[string]bool{"first": false, "later": true} {
		t.Run(name, func(t *testing.T) {
			cfg := writeStatusConfig(t)
			vol := filepath.Join(filepath.Dir(cfg), "pics")
			if indexedBefore {
				runCLI(t, "--config", cfg, "index", "pics")
				runCLI(t, "--config", cfg, "sync", "pics", "--init")
			}
			if err := os.Chmod(vol, 0); err != nil {
				t.Fatalf("chmod: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(vol, 0o755) })
			_, _ = runCLIExpectErr(t, "--config", cfg, "index", "pics")

			out, err := runCLIExpectErr(t, "--config", cfg, "status")
			if err == nil || !strings.Contains(out, "failing: read marker: ") || !strings.Contains(out, "overall: amber") {
				t.Fatalf("status (err %v), want amber and failing:\n%s", err, out)
			}
		})
	}
}
