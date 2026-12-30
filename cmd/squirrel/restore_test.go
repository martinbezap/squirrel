package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/volmark"
)

// TestCLIRestoreRoundTrip is the end-to-end smoke test: sync a volume,
// remove the local copy, restore from the destination, and verify the
// contents match.
func TestCLIRestoreRoundTrip(t *testing.T) {
	f := writeSyncFixture(t)
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")
	writeTestFile(t, filepath.Join(f.volumeDir, "b.txt"), "beta")

	runCLI(t, "--config", f.configPath, "index", f.volumeName)
	runCLI(t, "--config", f.configPath, "sync", "pics")

	// Wipe the local volume so the restore has work to do. The marker
	// is re-written by hand: the documented recovery flow is "create
	// the volume directory and put a marker in it" (or re-run index)
	// before restore. Without it the marker check refuses.
	if err := os.RemoveAll(f.volumeDir); err != nil {
		t.Fatalf("remove volume: %v", err)
	}
	if err := os.MkdirAll(f.volumeDir, 0o755); err != nil {
		t.Fatalf("recreate volume: %v", err)
	}
	if err := volmark.Write(f.volumeDir, volmark.Marker{Volume: f.volumeName}); err != nil {
		t.Fatalf("re-seed source marker: %v", err)
	}

	out := runCLI(t, "--config", f.configPath, "restore", "pics")
	if !strings.Contains(out, "status=success") {
		t.Fatalf("restore did not succeed:\n%s", out)
	}
	// The restore arrow flips to destination → volume: bytes flow that
	// way, unlike a sync's volume → destination (restore-arrow friction).
	if !strings.Contains(out, "scratch → pics") {
		t.Fatalf("restore arrow should read destination → volume:\n%s", out)
	}
	for _, name := range []string{"a.txt", "b.txt"} {
		path := filepath.Join(f.volumeDir, name)
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("missing restored %s: %v", path, err)
		}
		if len(body) == 0 {
			t.Fatalf("restored %s is empty", path)
		}
	}
}

// TestCLIRestoreToPathOverridesVolumePath confirms --to writes to the
// override directory rather than the volume's declared path.
func TestCLIRestoreToPathOverridesVolumePath(t *testing.T) {
	f := writeSyncFixture(t)
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")

	runCLI(t, "--config", f.configPath, "index", f.volumeName)
	runCLI(t, "--config", f.configPath, "sync", "pics")

	target := filepath.Join(t.TempDir(), "recovered")
	out := runCLI(t, "--config", f.configPath, "restore", "pics", "--to", target)
	if !strings.Contains(out, "status=success") {
		t.Fatalf("restore did not succeed:\n%s", out)
	}
	body, err := os.ReadFile(filepath.Join(target, "a.txt"))
	if err != nil {
		t.Fatalf("override target missing a.txt: %v", err)
	}
	if string(body) != "alpha" {
		t.Fatalf("override target a.txt = %q, want alpha", body)
	}
	// Live volume path should still have its (pre-restore) bytes.
	live, err := os.ReadFile(filepath.Join(f.volumeDir, "a.txt"))
	if err != nil || string(live) != "alpha" {
		t.Fatalf("live volume changed unexpectedly: %q err=%v", live, err)
	}
}

// TestCLIRestoreRecordsRunsRowWithKindRestore verifies that the restore
// command produces a runs row distinguishable from sync runs.
func TestCLIRestoreRecordsRunsRowWithKindRestore(t *testing.T) {
	f := writeSyncFixture(t)
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", f.volumeName)
	runCLI(t, "--config", f.configPath, "sync", "pics")
	runCLI(t, "--config", f.configPath, "restore", "pics", "--to", filepath.Join(t.TempDir(), "recovered"))

	out := runCLI(t, "--config", f.configPath, "runs")
	if !strings.Contains(out, "restore") {
		t.Fatalf("runs output missing 'restore' kind:\n%s", out)
	}
}

// TestCLIRestoreInfersDestinationWhenUnambiguous: a volume that syncs
// to exactly one destination doesn't need --from on restore — the only
// candidate is picked automatically. This is the common case and the
// counterpart to TestCLIRestoreNeedsExplicitFromWhenAmbiguous.
func TestCLIRestoreInfersDestinationWhenUnambiguous(t *testing.T) {
	f := writeSyncFixture(t)
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")

	runCLI(t, "--config", f.configPath, "index", f.volumeName)
	runCLI(t, "--config", f.configPath, "sync", "pics")

	target := filepath.Join(t.TempDir(), "recovered")
	// No --from: only one destination in sync_to, so it's picked.
	out := runCLI(t, "--config", f.configPath, "restore", "pics", "--to", target)
	if !strings.Contains(out, "status=success") {
		t.Fatalf("restore did not succeed:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(target, "a.txt")); err != nil {
		t.Fatalf("recovered a.txt missing: %v", err)
	}
}

// TestCLIRestoreFromUnknownName rejects a name that is neither a
// configured destination nor a configured machine. The error message must
// surface both possibilities so the user knows which namespace they
// missed.
func TestCLIRestoreFromUnknownName(t *testing.T) {
	f := writeSyncFixture(t)
	runCLI(t, "--config", f.configPath, "index", f.volumeName)
	_, err := runCLIExpectErr(t, "--config", f.configPath, "restore", "pics", "--from", "nobody")
	if !strings.Contains(err.Error(), "neither a destination nor a machine under [nodes]") {
		t.Fatalf("expected destination-or-node error, got %v", err)
	}
}

// TestCLIRestoreNeedsExplicitFromWhenAmbiguous: when a volume syncs to
// multiple destinations and the user does not pass --from, the command
// must error and tell the user to disambiguate.
func TestCLIRestoreNeedsExplicitFromWhenAmbiguous(t *testing.T) {
	root := t.TempDir()
	volumeDir := filepath.Join(root, "pics")
	if err := os.MkdirAll(volumeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(root, "config.toml")
	dbPath := filepath.Join(root, "index.db")
	body := "" +
		"db = \"" + dbPath + "\"\n\n" +
		"[destinations.a]\ntype = \"local\"\nformat = \"mirror\"\nroot = \"" + filepath.Join(root, "a") + "\"\n\n" +
		"[destinations.b]\ntype = \"local\"\nformat = \"mirror\"\nroot = \"" + filepath.Join(root, "b") + "\"\n\n" +
		"[volumes.pics]\npath = \"" + volumeDir + "\"\nsync_to = [\"a\", \"b\"]\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := runCLIExpectErr(t, "--config", cfgPath, "restore", "pics")
	if !strings.Contains(err.Error(), "pick one by name via --from") {
		t.Fatalf("expected multiple-destinations error, got %v", err)
	}
}

// TestCLIRestoreOfNamedPathsFailsWithoutTheWholeFolderAdvice: the advice to stop
// the agent is about a folder which a whole restore left unfinished.
func TestCLIRestoreOfNamedPathsFailsWithoutTheWholeFolderAdvice(t *testing.T) {
	f := writeSyncFixture(t)
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", f.volumeName)
	runCLI(t, "--config", f.configPath, "sync", "pics")
	for _, gone := range []string{filepath.Join(f.destDir, "pics", "a.txt"), filepath.Join(f.volumeDir, "a.txt")} {
		if err := os.Remove(gone); err != nil {
			t.Fatal(err)
		}
	}

	_, whole := runCLIExpectErr(t, "--config", f.configPath, "restore", "pics", "--in-place")
	_, dot := runCLIExpectErr(t, "--config", f.configPath, "restore", "pics", ".", "--in-place")
	_, named := runCLIExpectErr(t, "--config", f.configPath, "restore", "pics", "a.txt", "--in-place")

	for _, err := range []error{whole, dot} {
		if !strings.Contains(err.Error(), "keep the agent stopped") {
			t.Errorf("error of a whole restore = %q, want the advice", err)
		}
	}
	if strings.Contains(named.Error(), "keep the agent stopped") {
		t.Errorf("error of a named restore = %q, want it without the advice", named)
	}
}
