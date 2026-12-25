package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/volmark"
)

// TestCLIMirrorAfterAReset follows the reset's refusal on a mirror word for
// word, for two volumes: status is green again only for what was sent since
// the reset, and a fresh root works with --init.
func TestCLIMirrorAfterAReset(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config.toml")
	writeConfig := func(root string) {
		body := fmt.Sprintf("db = %q\n\n[destinations.arch]\ntype = \"local\"\nroot = %q\n", filepath.Join(dir, "index.db"), filepath.Join(dir, root))
		for _, volume := range []string{"docs", "pics"} {
			body += fmt.Sprintf("\n[volumes.%s]\npath = %q\nsync_to = [\"arch\"]\n", volume, filepath.Join(dir, volume))
		}
		writeTestFile(t, config, body)
	}
	run := func(args ...string) string {
		t.Helper()
		return runCLI(t, append([]string{"--config", config}, args...)...)
	}
	fails := func(args ...string) string {
		t.Helper()
		out, _ := runCLIExpectErr(t, append([]string{"--config", config}, args...)...)
		return out
	}
	writeConfig("usb")
	for _, volume := range []string{"docs", "pics"} {
		if err := os.Mkdir(filepath.Join(dir, volume), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(dir, volume, volume+".txt"), "fake "+volume)
		run("index", volume)
		run("sync", volume, "--to", "arch", "--init")
	}

	run("destination", "reset", "arch", "--yes")
	if out := fails("status"); strings.Count(out, "never-synced") != 2 {
		t.Fatalf("status after the reset:\n%s", out)
	}
	writeTestFile(t, filepath.Join(dir, "pics", "new.txt"), "another fake file")
	run("index", "pics")
	fails("sync", "pics", "--to", "arch", "--dry-run")
	refusal := fails("sync", "pics", "--to", "arch")
	if out := fails("status", "pics"); !strings.Contains(out, "[red]") {
		t.Fatalf("status after the refused sync:\n%s", out)
	}

	follow := func(volume, refusal string) {
		t.Helper()
		mirrored := filepath.Join(dir, "usb", volume)
		command := regexp.MustCompile("`squirrel (sync [^`]+)`").FindStringSubmatch(refusal)
		if command == nil || !strings.Contains(refusal, "was reset") || !strings.Contains(refusal, mirrored+"/") {
			t.Fatalf("refusal of %s:\n%s", volume, refusal)
		}
		entries, err := os.ReadDir(mirrored)
		if err != nil {
			t.Fatal(err)
		}
		away := t.TempDir()
		for _, e := range entries {
			if e.Name() != volmark.MarkerName {
				if err := os.Rename(filepath.Join(mirrored, e.Name()), filepath.Join(away, e.Name())); err != nil {
					t.Fatal(err)
				}
			}
		}
		run(strings.Fields(command[1])...)
	}
	follow("pics", refusal)
	if out := run("status", "pics"); !strings.Contains(out, "[green]") {
		t.Fatalf("status of the volume sent again:\n%s", out)
	}
	if out := fails("status", "docs"); !strings.Contains(out, "never-synced") {
		t.Fatalf("status of the volume not sent since:\n%s", out)
	}
	follow("docs", fails("sync", "docs", "--to", "arch"))
	if out := run("verify", "arch"); !strings.Contains(out, "copies=3 ") || !strings.Contains(out, "changed=0 missing=0") {
		t.Fatalf("verify:\n%s", out)
	}
	run("status")

	run("destination", "reset", "arch", "--yes")
	writeConfig("fresh")
	for _, volume := range []string{"docs", "pics"} {
		run("sync", volume, "--to", "arch", "--init")
	}
	run("status")
}
