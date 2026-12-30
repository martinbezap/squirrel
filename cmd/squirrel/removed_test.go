package main

import (
	"strings"
	"testing"
	"time"
)

func TestRemovedCommandsSayWhatReplacesThem(t *testing.T) {
	for path, instead := range removedCommands {
		t.Run(path, func(t *testing.T) {
			home := isolateHome(t)
			args := append(strings.Fields(path), "docs", "--limit", "5")

			out, err := runFor(time.Minute, "", args...)

			if err == nil || err.Error() != instead {
				t.Fatalf("squirrel %s = %v, want %q\n%s", path, err, instead, out)
			}
			wantNoDefaultIndex(t, home)
		})
	}
}

func TestRecoverNamesTheCommandToTypeInsteadAndDoesNothing(t *testing.T) {
	cases := map[string]func(flags []string) []string{
		"alone": func(flags []string) []string { return append(flags, "recover") },
		"with its old flags": func(flags []string) []string {
			return append(flags, "recover", "--from", "disk", "--snapshot", "index.db", "--execute", "--yes", "--force")
		},
		"with --help": func(flags []string) []string { return append(flags, "recover", "--help") },
		"with -h":     func(flags []string) []string { return append(flags, "recover", "-h") },
		"with flags after it": func(flags []string) []string {
			return append([]string{"recover", "--from", "disk", "--execute"}, flags...)
		},
		"after joined global flags": func(flags []string) []string {
			return []string{flags[0] + "=" + flags[1], flags[2] + "=" + flags[3], "recover", "--from=disk"}
		},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			flags, db := unreadable(t)

			_, err := runCLIExpectErr(t, args(flags)...)

			wantContains(t, err.Error(), "`squirrel restore --whole-computer --from <destination>`", "Nothing has been read or changed")
			wantNoIndex(t, db)
		})
	}
}

func TestRecoverIsNoListedCommand(t *testing.T) {
	if out := runCLI(t, "--help"); strings.Contains(out, "\n  recover") {
		t.Errorf("the help lists recover:\n%s", out)
	}
}
