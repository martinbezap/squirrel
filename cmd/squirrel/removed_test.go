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
