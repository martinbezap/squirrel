package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/store"
)

// writeOffloadConfig builds a config with one `pics` volume whose
// offload policy requires the listed targets, returning the fixture
// paths plus the volume directory. Each vault is a packed destination on a
// local disk that the volume syncs to.
func writeOffloadConfig(t *testing.T, requires []string, vaults ...string) (configFixture, string) {
	t.Helper()
	dir := t.TempDir()
	volumeDir := filepath.Join(dir, "pics")
	if err := os.MkdirAll(volumeDir, 0o755); err != nil {
		t.Fatalf("mkdir volume: %v", err)
	}
	dbPath := filepath.Join(dir, "index.db")
	configPath := filepath.Join(dir, "config.toml")
	var body strings.Builder
	fmt.Fprintf(&body, "db = %q\n\n[volumes.pics]\npath = %q\n", dbPath, volumeDir)
	if len(requires) != 0 {
		fmt.Fprintf(&body, "offload_requires = [")
		for i, r := range requires {
			if i > 0 {
				fmt.Fprint(&body, ", ")
			}
			fmt.Fprintf(&body, "%q", r)
		}
		fmt.Fprintln(&body, "]")
		fmt.Fprintln(&body, `offload_min_age = "0s"`)
	}
	if len(vaults) != 0 {
		fmt.Fprintf(&body, "sync_to = [\"%s\"]\n", strings.Join(vaults, "\", \""))
	}
	for _, v := range vaults {
		fmt.Fprintf(&body, "[destinations.%s]\ntype = \"local\"\nformat = \"encrypted\"\nroot = %q\n", v, filepath.Join(dir, v))
		if err := os.MkdirAll(filepath.Join(dir, v), 0o755); err != nil {
			t.Fatalf("mkdir vault: %v", err)
		}
	}
	if err := os.WriteFile(configPath, []byte(body.String()), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if len(vaults) != 0 {
		giveCheckedTestKey(t, configPath)
	}
	return configFixture{configPath: configPath, dbPath: dbPath}, volumeDir
}

// peerRunSpec is the run of a push to the peer node name.
func peerRunSpec(t *testing.T, s *store.Store, volumeID int64, name string) store.SyncRunSpec {
	t.Helper()
	peer, err := s.GetOrCreateOriginNode(context.Background(), name)
	if err != nil {
		t.Fatalf("GetOrCreateOriginNode(%s): %v", name, err)
	}
	return store.SyncRunSpec{VolumeID: volumeID, Destination: name, PeerNodeID: sql.NullInt64{Int64: peer.ID, Valid: true}}
}

func TestCLIOffloadRefusesWithoutPolicy(t *testing.T) {
	f, volumeDir := writeOffloadConfig(t, nil)
	writeTestFile(t, filepath.Join(volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", "pics")

	out, err := runCLIExpectErr(t, "--config", f.configPath, "offload", "pics", ".")
	if !strings.Contains(err.Error(), "offload_requires") {
		t.Fatalf("err = %v (output %s), want offload_requires refusal", err, out)
	}
	if _, statErr := os.Stat(filepath.Join(volumeDir, "a.txt")); statErr != nil {
		t.Fatalf("a.txt should be untouched: %v", statErr)
	}
}

func TestCLIOffloadHappyPath(t *testing.T) {
	f, volumeDir := writeOffloadConfig(t, []string{"vault"}, "vault")
	writeTestFile(t, filepath.Join(volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", "pics")
	runCLI(t, "--config", f.configPath, "sync", "pics", "--init")

	out := runCLI(t, "--config", f.configPath, "offload", "pics", ".")
	if !strings.Contains(out, "offloaded a.txt") || !strings.Contains(out, "offloaded=1 not_durable=0 drift=0 errors=0") {
		t.Fatalf("unexpected output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(volumeDir, "a.txt")); err == nil {
		t.Fatalf("a.txt should be deleted")
	}
}

func TestCLIOffloadDryRun(t *testing.T) {
	f, volumeDir := writeOffloadConfig(t, []string{"vault"}, "vault")
	writeTestFile(t, filepath.Join(volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", "pics")
	runCLI(t, "--config", f.configPath, "sync", "pics", "--init")

	out := runCLI(t, "--config", f.configPath, "offload", "pics", ".", "--dry-run")
	if !strings.Contains(out, "would offload a.txt") || !strings.Contains(out, "(dry-run) offloaded=1") {
		t.Fatalf("unexpected output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(volumeDir, "a.txt")); err != nil {
		t.Fatalf("a.txt should survive a dry-run: %v", err)
	}
}

// TestCLIOffloadLeavesAFreshFile: under the default offload_min_age a file that
// was just written stays, named or not, the report says how to free it, and
// status counts it as present and not offloadable.
func TestCLIOffloadLeavesAFreshFile(t *testing.T) {
	f, volumeDir := writeOffloadConfig(t, []string{"vault"}, "vault")
	body, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	writeTestFile(t, f.configPath, strings.Replace(string(body), `offload_min_age = "0s"`, "", 1))
	writeTestFile(t, filepath.Join(volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", "pics")
	runCLI(t, "--config", f.configPath, "sync", "pics", "--init")

	out := runCLI(t, "--config", f.configPath, "offload", "pics", "a.txt", "--per-file")
	for _, want := range []string{
		"1 file left: changed less than 7d ago, or dated in the future (offload_min_age)",
		"next: --older-than 1m",
		"skipped a.txt: changed too recently",
		"offloaded=0 not_durable=0",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
	if out := runCLI(t, "--config", f.configPath, "status"); !strings.Contains(out, "(0 files) of 5 B present (1 files)") {
		t.Fatalf("status counts the fresh file as offloadable:\n%s", out)
	}
	time.Sleep(20 * time.Millisecond)
	if out := runCLI(t, "--config", f.configPath, "offload", "pics", "a.txt", "--older-than", "10ms"); !strings.Contains(out, "offloaded=1") {
		t.Fatalf("--older-than does not take the place of offload_min_age:\n%s", out)
	}
}

// TestCLIOffloadReportsGateFailures: a refusal is reported in aggregate —
// which target, how many files, why in self-explaining words, what would
// clear it — with the vector coordinates one line below, and with the
// satisfied requirement named so "one target away" is legible.
func TestCLIOffloadReportsGateFailures(t *testing.T) {
	f, volumeDir := writeOffloadConfig(t, []string{"vault", "second"}, "vault", "second")
	writeTestFile(t, filepath.Join(volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", "pics")
	runCLI(t, "--config", f.configPath, "sync", "pics", "--to", "vault", "--init")

	out := runCLI(t, "--config", f.configPath, "offload", "pics", ".")
	for _, want := range []string{
		"1 file blocked by the durability gate (of 1 selected)",
		"second: 1 file — this machine has never pushed the volume to second itself",
		"next: sync it there from this machine, or take second out of offload_requires",
		"coordinates (a.txt): no successful whole-volume push",
		"vault", "satisfied for 1 of 1",
		"second", "satisfied for 0 of 1", "blocks 1 file",
		"offloaded=0 not_durable=1",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "skipped a.txt") {
		t.Fatalf("per-file refusal lines should need --per-file:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(volumeDir, "a.txt")); err != nil {
		t.Fatalf("a.txt should be untouched: %v", err)
	}
}

// TestCLIOffloadPerFileListsEveryBlockedPath: the aggregate is the
// default, but the per-file listing (with each file's exact coordinates)
// stays one flag away.
func TestCLIOffloadPerFileListsEveryBlockedPath(t *testing.T) {
	f, volumeDir := writeOffloadConfig(t, []string{"vault", "second"}, "vault", "second")
	writeTestFile(t, filepath.Join(volumeDir, "a.txt"), "alpha")
	writeTestFile(t, filepath.Join(volumeDir, "b.txt"), "bravo")
	runCLI(t, "--config", f.configPath, "index", "pics")
	runCLI(t, "--config", f.configPath, "sync", "pics", "--to", "vault", "--init")

	out := runCLI(t, "--config", f.configPath, "offload", "pics", ".", "--dry-run", "--per-file")
	for _, want := range []string{
		"skipped a.txt: not durable",
		"skipped b.txt: not durable",
		"second: this machine has never pushed the volume to second itself",
		"2 files blocked by the durability gate",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestCLIOffloadRejectsBadOlderThan(t *testing.T) {
	f, volumeDir := writeOffloadConfig(t, []string{"vault"})
	writeTestFile(t, filepath.Join(volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", "pics")

	_, err := runCLIExpectErr(t, "--config", f.configPath, "offload", "pics", "--older-than", "soon")
	if !strings.Contains(err.Error(), "--older-than") {
		t.Fatalf("err = %v, want --older-than parse error", err)
	}
}

func TestParseOlderThan(t *testing.T) {
	cases := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"", 0, false},
		{"90d", 90 * 24 * time.Hour, false},
		{"720h", 720 * time.Hour, false},
		{"1h30m", 90 * time.Minute, false},
		{"0d", 0, true},
		{"-5h", 0, true},
		{"soon", 0, true},
		{"5", 0, true},
	}
	for _, c := range cases {
		got, err := parseOlderThan(c.in)
		if c.wantErr {
			if err == nil {
				t.Fatalf("parseOlderThan(%q) = %v, want error", c.in, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Fatalf("parseOlderThan(%q) = (%v, %v), want %v", c.in, got, err, c.want)
		}
	}
}

// TestCLIOffloadFreesAFileThatOnlyGotANewTime: the next index records the time,
// without counting the file as changed, and offload frees it.
func TestCLIOffloadFreesAFileThatOnlyGotANewTime(t *testing.T) {
	f, volumeDir := writeOffloadConfig(t, []string{"vault"}, "vault")
	path := filepath.Join(volumeDir, "a.txt")
	writeTestFile(t, path, "alpha")
	runCLI(t, "--config", f.configPath, "index", "pics")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}

	if out := runCLI(t, "--config", f.configPath, "index", "pics"); !strings.Contains(out, "modified=0 unchanged=1") {
		t.Fatalf("index after a new time:\n%s", out)
	}
	runCLI(t, "--config", f.configPath, "sync", "pics", "--init")
	out := runCLI(t, "--config", f.configPath, "offload", "pics", ".")
	if !strings.Contains(out, "offloaded=1 not_durable=0 drift=0 errors=0") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}
