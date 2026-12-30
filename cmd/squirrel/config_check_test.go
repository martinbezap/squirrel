package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/keys"
)

// dbLine is the `db` line a config named with --config needs, naming an index
// of this test's own.
func dbLine(t *testing.T) string {
	t.Helper()
	return "db = " + strconv.Quote(filepath.Join(t.TempDir(), "index.db")) + "\n"
}

// writeCheckConfig writes body to a config.toml in a fresh temp dir and
// returns its path.
func writeCheckConfig(t *testing.T, body string) string {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if declaresEncrypted(body) {
		writeTestKey(t, configPath)
	}
	return configPath
}

func TestCLIConfigCheckAffirmative(t *testing.T) {
	dir := t.TempDir()
	photos := filepath.Join(dir, "photos")
	dest := filepath.Join(dir, "dest")
	nodePath := filepath.Join(dir, "peer-mount")
	for _, d := range []string{photos, dest, nodePath} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(photos, "a.jpg"), "x")

	body := "" +
		"node_name = \"thisnode\"\n\n" +
		"[volumes.photos]\npath = \"" + photos + "\"\nsync_to = [\"scratch\"]\n\n" +
		"[destinations.scratch]\ntype = \"local\"\nformat = \"mirror\"\nroot = \"" + dest + "\"\n\n" +
		"[nodes.peer]\nendpoint = \"https://peer.home:8443\"\n" +
		"[nodes.peer.auth]\nbearer = \"tok\"\n"
	cfgPath := writeCheckConfig(t, dbLine(t)+body)

	out := runCLI(t, "--config", cfgPath, "config", "check")
	if !strings.Contains(out, "1 volumes, 1 destinations, 1 nodes — all resolvable") {
		t.Fatalf("missing affirmative summary:\n%s", out)
	}
}

func TestCLIConfigCheckEmptyVolumeWarns(t *testing.T) {
	dir := t.TempDir()
	photos := filepath.Join(dir, "photos")
	if err := os.MkdirAll(photos, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "[volumes.photos]\npath = \"" + photos + "\"\n"
	cfgPath := writeCheckConfig(t, dbLine(t)+body)

	out := runCLI(t, "--config", cfgPath, "config", "check")
	if !strings.Contains(out, "warn") || !strings.Contains(out, "empty") {
		t.Fatalf("expected empty-volume warning:\n%s", out)
	}
	if !strings.Contains(out, "resolvable, 1 warning") {
		t.Fatalf("expected warning summary:\n%s", out)
	}
}

func TestCLIConfigCheckMissingVolumeFails(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "not-there")
	body := "[volumes.photos]\npath = \"" + missing + "\"\n"
	cfgPath := writeCheckConfig(t, dbLine(t)+body)

	out, err := runCLIExpectErr(t, "--config", cfgPath, "config", "check")
	if !strings.Contains(out, "does not exist") {
		t.Fatalf("expected does-not-exist line:\n%s", out)
	}
	if !strings.Contains(err.Error(), "problem") {
		t.Fatalf("expected problem error, got %v", err)
	}
}

// TestCLIConfigCheckOffloadSFTPMirror exercises the offload_requires
// satisfiability check (F21): an sftp mirror can never yield offload
// evidence, so naming it is a fatal misconfiguration.
//
// The rejection now lands at config load (#155's
// rejectUnsatisfiableOffloadRequires), ahead of `config check`'s own
// per-target classification, so what a user sees from `config check` is the
// load error. Either way the command must name the target, explain why it can
// never gate, and exit non-zero — that contract is what this pins.
func TestCLIConfigCheckOffloadSFTPMirror(t *testing.T) {
	dir := t.TempDir()
	docs := filepath.Join(dir, "docs")
	if err := os.MkdirAll(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(docs, "d.txt"), "x")
	body := "" +
		"[volumes.docs]\npath = \"" + docs + "\"\noffload_requires = [\"cloudbox\"]\n\n" +
		"[destinations.cloudbox]\ntype = \"sftp\"\nhost = \"h\"\nuser = \"u\"\nroot = \"/data\"\nformat = \"mirror\"\n"
	cfgPath := writeCheckConfig(t, body)

	out, err := runCLIExpectErr(t, "--config", cfgPath, "config", "check")
	if !strings.Contains(out, "cloudbox") || !strings.Contains(out, "can never satisfy the durability gate") {
		t.Fatalf("expected an unsatisfiable-offload problem naming cloudbox:\n%s", out)
	}
	if err == nil {
		t.Fatal("expected a non-zero exit for an unsatisfiable offload_requires")
	}
}

// TestCLIConfigCheckOffloadTargetOutsideSyncToWarns: a required name the
// volume doesn't sync to is a warning, declared or not, and the check still
// passes.
func TestCLIConfigCheckOffloadTargetOutsideSyncToWarns(t *testing.T) {
	const (
		unsynced   = "this machine doesn't sync the volume there, so offload frees nothing new on it; add it to sync_to or take it out of offload_requires"
		undeclared = "this config declares no destination or node of that name, so offload frees nothing; declare it, or take it out of offload_requires"
	)
	for name, declared := range map[string]string{
		"undeclared":  "",
		"destination": "[destinations.elsewhere]\ntype = \"local\"\nformat = \"mirror\"\nroot = \"/tmp\"\n",
		"node":        "node_name = \"here\"\n[nodes.elsewhere]\nendpoint = \"https://elsewhere:8443\"\n[nodes.elsewhere.auth]\nbearer = \"tok\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			docs := t.TempDir()
			writeTestFile(t, filepath.Join(docs, "d.txt"), "x")
			volume := "[volumes.docs]\npath = \"" + docs + "\"\noffload_requires = [\"elsewhere\"]\n"
			head, tables := "", declared
			if rest, ok := strings.CutPrefix(declared, "node_name = \"here\"\n"); ok {
				head, tables = "node_name = \"here\"\n", rest
			}
			want := unsynced
			if declared == "" {
				want = undeclared
			}
			out := runCLI(t, "--config", writeCheckConfig(t, dbLine(t)+head+volume+tables), "config", "check")
			if !strings.Contains(out, "warn  docs → elsewhere  "+want) || !strings.Contains(out, "resolvable, 1 warning") {
				t.Fatalf("expected one warning on elsewhere:\n%s", out)
			}
		})
	}
}

// TestCLIConfigCheckOffloadTargetInSyncToIsOK: the volume syncs to the target
// it requires.
func TestCLIConfigCheckOffloadTargetInSyncToIsOK(t *testing.T) {
	docs := t.TempDir()
	writeTestFile(t, filepath.Join(docs, "d.txt"), "x")
	body := "[volumes.docs]\npath = \"" + docs + "\"\nsync_to = [\"usb\"]\noffload_requires = [\"usb\"]\n" +
		"[destinations.usb]\ntype = \"local\"\nformat = \"mirror\"\nroot = \"" + t.TempDir() + "\"\n"
	out := runCLI(t, "--config", writeCheckConfig(t, dbLine(t)+body), "config", "check")
	if !strings.Contains(out, "ok    docs → usb") || !strings.Contains(out, "all resolvable") {
		t.Fatalf("expected usb ok:\n%s", out)
	}
}

// TestCLIConfigCheckReadOnly guards principle 2: `config check` must not
// mutate anything. The config declares a db path that must never be
// created by a check.
func TestCLIConfigCheckReadOnly(t *testing.T) {
	dir := t.TempDir()
	photos := filepath.Join(dir, "photos")
	if err := os.MkdirAll(photos, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(photos, "a.jpg"), "x")
	dbPath := filepath.Join(dir, "index.db")
	body := "db = \"" + dbPath + "\"\n\n[volumes.photos]\npath = \"" + photos + "\"\n"
	cfgPath := writeCheckConfig(t, body)

	runCLI(t, "--config", cfgPath, "config", "check")
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("config check created the database at %s (must be read-only)", dbPath)
	}
}

func TestCLIConfigCheckReportsTheKeyFile(t *testing.T) {
	configPath := writeCheckConfig(t, dbLine(t))
	keyPath := filepath.Join(filepath.Dir(configPath), "key.txt")
	if out := runCLI(t, "--config", configPath, "config", "check"); strings.Contains(out, "key file") {
		t.Fatalf("no key file and no encryption should add no section:\n%s", out)
	}

	content, err := keys.AddKey(nil, time.Now())
	if err != nil {
		t.Fatalf("AddKey: %v", err)
	}
	if err := keys.Write(keyPath, content); err != nil {
		t.Fatalf("keys.Write: %v", err)
	}
	wantContains(t, runCLI(t, "--config", configPath, "config", "check"), "ok    "+keyPath+"  1 key\n")

	if err := os.Chmod(keyPath, 0o604); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	wantContains(t, runCLI(t, "--config", configPath, "config", "check"), "warn  other users can read the key file", "1 warning")

	writeTestFile(t, keyPath, "not a key\n")
	if err := os.Chmod(keyPath, 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	wantContains(t, runCLI(t, "--config", configPath, "config", "check"), "warn  key file "+keyPath+": line 1")

}

// A verify_warn_after shorter than the time between two checks warns where an
// agent runs them.
func TestCLIConfigCheckWarnAfterShorterThanTheCadence(t *testing.T) {
	dir := t.TempDir()
	docs := filepath.Join(dir, "docs")
	if err := os.MkdirAll(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(docs, "a.txt"), "x")
	config := func(requires, keys, agent string) string {
		return "db = \"" + filepath.Join(dir, "index.db") + "\"\n\n" +
			"[volumes.docs]\npath = \"" + docs + "\"\nsync_to = [\"usb\"]\n" + requires + "\n" +
			"[destinations.usb]\ntype = \"local\"\nformat = \"mirror\"\nroot = \"" + filepath.Join(dir, "usb") + "\"\n" + keys + agent
	}
	const offloads = "offload_requires = [\"usb\"]\n"
	const warning = "warn  usb  local mirror  verify_warn_after (48h0m0s) is shorter than the 168h0m0s between two checks, " +
		"so status can turn amber before the next check is due; raise verify_warn_after or lower verify_every"
	cases := []struct {
		name, requires, keys, agent string
		warns                       bool
	}{
		{"shorter than the weekly default", offloads, "verify_warn_after = \"48h\"\n", "[agent]\n", true},
		{"without an [agent] block", offloads, "verify_warn_after = \"48h\"\n", "", false},
		{"as long as the cadence", offloads, "verify_warn_after = \"168h\"\n", "[agent]\n", false},
		{"a shorter cadence", offloads, "verify_warn_after = \"48h\"\nverify_every = \"24h\"\n", "[agent]\n", false},
		{"no folder offloads", "", "verify_warn_after = \"48h\"\nverify_every = \"168h\"\n", "[agent]\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := runCLI(t, "--config", writeCheckConfig(t, config(tc.requires, tc.keys, tc.agent)), "config", "check")
			if got := strings.Contains(out, warning); got != tc.warns {
				t.Errorf("warns = %v, want %v:\n%s", got, tc.warns, out)
			}
			if tc.warns {
				wantContains(t, out, "resolvable, 1 warning")
			}
		})
	}
}
