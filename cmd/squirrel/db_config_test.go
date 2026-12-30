package main

import (
	"bytes"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// folderContent is every file below dir with its content.
func folderContent(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := fs.WalkDir(os.DirFS(dir), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := os.ReadFile(filepath.Join(dir, path))
		files[path] = string(content)
		return err
	})
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	return files
}

// unreadableConfigs are a --config that doesn't parse and one that doesn't
// exist, each with what its error says.
func unreadableConfigs(t *testing.T) map[string]struct{ path, want string } {
	t.Helper()
	broken := filepath.Join(t.TempDir(), "broken.toml")
	writeTestFile(t, broken, "db = [\n")
	return map[string]struct{ path, want string }{
		"broken":  {broken, "parse "},
		"missing": {filepath.Join(t.TempDir(), "missing.toml"), "no config at"},
	}
}

// snapshotOfAnIndex takes a snapshot of a new index, to restore from.
func snapshotOfAnIndex(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	snapshot := filepath.Join(dir, "snapshot.db")
	out, err := runFor(time.Minute, "", "--db", filepath.Join(dir, "index.db"), "db", "backup", "--to", snapshot)
	if err != nil {
		t.Fatalf("db backup: %v\n%s", err, out)
	}
	return snapshot
}

func TestDBCommandsStopOnAConfigTheyCannotRead(t *testing.T) {
	isolateHome(t)
	snapshot := snapshotOfAnIndex(t)
	for name, config := range unreadableConfigs(t) {
		for _, command := range [][]string{{"backup"}, {"check"}, {"schema"}, {"restore", snapshot}} {
			t.Run(name+" "+command[0], func(t *testing.T) {
				home := isolateHome(t)
				index := filepath.Join(home, ".squirrel", "index.db")
				if out, err := runFor(time.Minute, "", "--db", index, "volumes"); err != nil {
					t.Fatalf("seed the default index: %v\n%s", err, out)
				}
				before := folderContent(t, filepath.Dir(index))

				out, err := runFor(time.Minute, "", append([]string{"--config", config.path, "db"}, command...)...)

				if err == nil {
					t.Fatalf("succeeded:\n%s", out)
				}
				wantContains(t, err.Error(), config.want, config.path)
				if command[0] == "restore" {
					wantContains(t, err.Error(), "--db")
				}
				if !maps.Equal(before, folderContent(t, filepath.Dir(index))) {
					t.Errorf("the default index folder changed:\n%s", out)
				}
			})
		}
	}
}

func TestDBRestoreWithDBGoesOnWithoutTheConfig(t *testing.T) {
	isolateHome(t)
	snapshot := snapshotOfAnIndex(t)
	for name, config := range unreadableConfigs(t) {
		t.Run(name, func(t *testing.T) {
			home := isolateHome(t)
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			index := filepath.Join(dir, "index.db")
			var stdout, stderr bytes.Buffer
			root := newRootCmd()
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			root.SetArgs([]string{"--config", config.path, "--db", index, "db", "restore", snapshot})

			if err := root.Execute(); err != nil {
				t.Fatalf("db restore: %v\n%s%s", err, &stdout, &stderr)
			}

			wantContains(t, stdout.String(), "restored "+index, restoredProofNotice)
			wantContains(t, stderr.String(), "warning: the config was not read", config.want, config.path)
			if strings.Count(stderr.String(), "warning:") != 1 {
				t.Errorf("want one warning:\n%s", &stderr)
			}
			wantNoDefaultIndex(t, home)
		})
	}
}
