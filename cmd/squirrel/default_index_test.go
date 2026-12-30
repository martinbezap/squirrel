package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// isolateHome gives the test a home folder of its own and no SQUIRREL_CONFIG,
// so that the default config and index paths lie in it, and returns it.
func isolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SQUIRREL_CONFIG", "")
	return home
}

// runFor runs the command line with stdin as its input, for at most limit.
func runFor(limit time.Duration, stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	var buf syncBuf
	root := newRootCmd()
	root.SetIn(strings.NewReader(stdin))
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	return buf.String(), err
}

// writeConfigWithoutDB writes a config that declares a volume, a destination,
// a node and an agent, and no `db` line.
func writeConfigWithoutDB(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	body := fmt.Sprintf(`
[volumes.docs]
path = %q
sync_to = ["disk", "peer"]
offload_requires = ["disk"]

[destinations.disk]
type = "local"
root = %q

[nodes.peer]
endpoint = "http://127.0.0.1:1"
[nodes.peer.auth]
bearer = "x"

[agent]
scan_interval = "24h"
`, t.TempDir(), t.TempDir())
	path := filepath.Join(dir, "config.toml")
	writeTestFile(t, path, body)
	return path
}

func wantNoDefaultIndex(t *testing.T, home string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(home, ".squirrel")); !os.IsNotExist(err) {
		t.Errorf("the default index folder was touched (stat: %v)", err)
	}
}

func TestNamedConfigWithoutDBIsRefused(t *testing.T) {
	commands := [][]string{
		{"index", "docs"},
		{"sync"},
		{"status"},
		{"verify"},
		{"verify", "clear-alarm", "disk"},
		{"offload", "docs", "."},
		{"restore", "docs", "--from", "disk"},
		{"audit"},
		{"query", "abc"},
		{"runs"},
		{"runs", "fail", "1"},
		{"volumes"},
		{"hooks"},
		{"conflicts"},
		{"conflicts", "resolve", "docs", "a.txt"},
		{"destination", "reset", "disk"},
		{"key", "check"},
		{"peer-sync", "history", "docs", "peer"},
		{"peer-sync", "pull-durability", "docs", "peer"},
		{"agent"},
		{"db", "backup"},
		{"db", "check"},
		{"db", "restore", "snapshot.db"},
		{"db", "schema"},
		{"restore", "--whole-computer", "--from", "disk"},
		{"config", "check"},
	}
	for _, command := range commands {
		t.Run(strings.Join(command, " "), func(t *testing.T) {
			home := isolateHome(t)
			config := writeConfigWithoutDB(t)

			out, err := runFor(5*time.Second, "", append([]string{"--config", config}, command...)...)

			if err == nil {
				t.Fatalf("succeeded:\n%s", out)
			}
			wantContains(t, err.Error(), config, "sets no `db`", "--db")
			wantNoDefaultIndex(t, home)
		})
	}
}

func TestNamedConfigWithoutDBGoesOnWhereTheIndexIsNamed(t *testing.T) {
	home := isolateHome(t)
	config := writeConfigWithoutDB(t)
	db := filepath.Join(t.TempDir(), "index.db")

	for _, command := range [][]string{{"volumes"}, {"config", "check"}} {
		args := append([]string{"--config", config, "--db", db}, command...)
		if out, err := runFor(time.Minute, "", args...); err != nil {
			t.Errorf("%v: %v\n%s", command, err, out)
		}
	}
	wantNoDefaultIndex(t, home)
}

func TestAgentTakesItsOwnDBFromANamedConfig(t *testing.T) {
	home := isolateHome(t)
	db := filepath.Join(t.TempDir(), "agent.db")
	config := filepath.Join(t.TempDir(), "config.toml")
	writeTestFile(t, config, fmt.Sprintf("[agent]\ndb = %q\n", db))

	out, err := runFor(time.Minute, "", "--config", config, "agent")

	if err == nil || !strings.Contains(err.Error(), "nothing to run") {
		t.Fatalf("want an agent that got past its index, got %v\n%s", err, out)
	}
	if _, err := os.Stat(db); err != nil {
		t.Errorf("the agent's index: %v", err)
	}
	wantNoDefaultIndex(t, home)
}

func TestDefaultConfigWithoutDBUsesTheDefaultIndex(t *testing.T) {
	for name, writesConfig := range map[string]bool{"an empty config": true, "no config": false} {
		t.Run(name, func(t *testing.T) {
			home := isolateHome(t)
			if writesConfig {
				if err := os.MkdirAll(filepath.Join(home, ".squirrel"), 0o755); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(home, ".squirrel", "config.toml"), "")
			}

			if out, err := runFor(time.Minute, "", "volumes"); err != nil {
				t.Fatalf("volumes: %v\n%s", err, out)
			}

			if _, err := os.Stat(filepath.Join(home, ".squirrel", "index.db")); err != nil {
				t.Errorf("the default index: %v", err)
			}
		})
	}
}

// TestConfigFromTheEnvironmentIsNamed: a file named with SQUIRREL_CONFIG is held
// to what a file named with --config is.
func TestConfigFromTheEnvironmentIsNamed(t *testing.T) {
	configs := map[string]struct{ path, want string }{
		"no db line": {writeConfigWithoutDB(t), "sets no `db`"},
		"no file":    {filepath.Join(t.TempDir(), "missing.toml"), "no config at"},
	}
	for name, named := range configs {
		for _, command := range [][]string{{"volumes"}, {"runs"}, {"status"}, {"config", "check"}} {
			t.Run(name+" "+strings.Join(command, " "), func(t *testing.T) {
				home := isolateHome(t)
				t.Setenv("SQUIRREL_CONFIG", named.path)

				out, err := runFor(time.Minute, "", command...)

				if err == nil {
					t.Fatalf("succeeded:\n%s", out)
				}
				wantContains(t, err.Error(), named.path, named.want)
				wantNoDefaultIndex(t, home)
			})
		}
	}
}

func TestWholeRestoreRefusesAConfigWithoutDBBeforeItAsks(t *testing.T) {
	f := writeSyncFixture(t)
	writeTestFile(t, filepath.Join(f.volumeDir, "a.txt"), "alpha")
	runCLI(t, "--config", f.configPath, "index", f.volumeName)
	runCLI(t, "--config", f.configPath, "sync", f.volumeName)
	body, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatal(err)
	}
	withDB := fmt.Sprintf("db = %q\n", f.dbPath)
	writeTestFile(t, f.configPath, string(bytes.Replace(body, []byte(withDB), nil, 1)))
	home := isolateHome(t)

	out, err := runFor(time.Minute, "y\ny\n", "--config", f.configPath, "restore", "--whole-computer", "--from", "scratch", "--execute")

	if err == nil || !strings.Contains(err.Error(), "sets no `db`") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	for _, early := range []string{"index snapshots found", "[y/N]", "fetching"} {
		if strings.Contains(out, early) {
			t.Errorf("the restore went as far as %q:\n%s", early, out)
		}
	}
	wantNoDefaultIndex(t, home)
}
