package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// unreadable returns flags which name a config that can't be parsed and an
// index that doesn't exist, so that a command which reads or opens either one
// shows it.
func unreadable(t *testing.T) (flags []string, db string) {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.toml")
	writeTestFile(t, cfg, "not a config [")
	db = filepath.Join(dir, "index.db")
	return []string{"--config", cfg, "--db", db}, db
}

func wantNoIndex(t *testing.T, db string) {
	t.Helper()
	if _, err := os.Lstat(db); !os.IsNotExist(err) {
		t.Errorf("an index was created at %s (%v)", db, err)
	}
}

func TestRestoreRefusesFlagsThatDoNotFitTogether(t *testing.T) {
	whole := []string{"restore", "--whole-computer", "--from", "disk"}
	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"a folder", append(whole, "photos"), []string{"takes no folder or file", "`squirrel restore <folder> [path...]`"}},
		{"a file", append(whole, "photos", "2024/cat.jpg"), []string{"takes no folder or file", "`squirrel restore --whole-computer --from <destination>`"}},
		{"--to", append(whole, "--to", "elsewhere"), []string{"takes no --to", "`squirrel restore <folder> --to <directory>`"}},
		{"--in-place", append(whole, "--in-place"), []string{"takes no --in-place", "type `squirrel restore --whole-computer --from <destination>`"}},
		{"--dry-run", append(whole, "--dry-run"), []string{"takes no --dry-run", "type `squirrel restore --whole-computer --from <destination>`"}},
		{"--dry-run and --execute", append(whole, "--execute", "--dry-run"), []string{"takes no --dry-run"}},
		{"--snapshot", []string{"restore", "photos", "--snapshot", "index.db"}, []string{"leave --snapshot out", "--whole-computer --from <destination> --snapshot <name>`"}},
		{"--execute", []string{"restore", "photos", "--execute"}, []string{"leave --execute out", "--whole-computer --from <destination> --execute`"}},
		{"--yes", []string{"restore", "photos", "--yes"}, []string{"leave --yes out", "--whole-computer --from <destination> --execute --yes`"}},
		{"--force", []string{"restore", "photos", "--force"}, []string{"leave --force out", "--in-place", "--whole-computer --from <destination> --execute --force`"}},
		{"--execute with no folder", []string{"restore", "--from", "disk", "--execute"}, []string{"--whole-computer --from <destination> --execute`"}},
		{"nothing named", []string{"restore"}, []string{"`squirrel restore photos`", "`squirrel restore --whole-computer --from <destination>`"}},
		{"only --from", []string{"restore", "--from", "disk"}, []string{"`squirrel restore photos`", "`squirrel restore --whole-computer --from <destination>`"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flags, db := unreadable(t)

			out, err := runCLIExpectErr(t, append(flags, tc.args...)...)

			wantContains(t, err.Error(), tc.want...)
			if strings.Count(out, "\n") > 1 {
				t.Errorf("more than the refusal was printed:\n%s", out)
			}
			wantNoIndex(t, db)
		})
	}
}

// TestRestoreHelpStartsWithTheThreeWays: the examples come before anything else
// the help prints.
func TestRestoreHelpStartsWithTheThreeWays(t *testing.T) {
	const examples = "  squirrel restore photos 2024/cat.jpg                    one file from the folder `photos`\n" +
		"  squirrel restore photos                                 a folder\n" +
		"  squirrel restore --whole-computer --from storagebox     a new computer: first the index, then every folder, then the connection to the other machines\n\n"
	for _, args := range [][]string{{"restore", "--help"}, {"restore", "-h"}, {"help", "restore"}} {
		if out := runCLI(t, args...); !strings.HasPrefix(out, examples) {
			t.Errorf("%v doesn't start with the examples:\n%s", args, out)
		}
	}
}
