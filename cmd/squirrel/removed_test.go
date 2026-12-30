package main

import (
	"strings"
	"testing"
	"time"
)

func TestRemovedCommandsSayWhatReplacesThem(t *testing.T) {
	for path, instead := range removedCommands {
		for _, rest := range [][]string{{"docs", "--limit", "5"}, {"--help"}} {
			args := append(strings.Fields(path), rest...)
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				home := isolateHome(t)

				out, err := runFor(time.Minute, "", args...)

				if err == nil || err.Error() != instead {
					t.Fatalf("squirrel %v = %v, want %q\n%s", args, err, instead, out)
				}
				wantNoDefaultIndex(t, home)
			})
		}
	}
}
