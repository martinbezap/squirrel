package main

import (
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/sync"
)

func TestTheSyncReportSaysWhereTheOldFilesAre(t *testing.T) {
	rep := sync.Report{Volume: "docs", Destination: "hub", Fetch: sync.FetchResult{
		Replaced: []string{"plan.txt"}, Removed: []string{"old.txt"}, Returned: []string{"log (edited on a, 1 June).txt"},
		KeptBytes: 2048, KeptNote: "kept in .squirrel-history for at least 2h", Waiting: 3,
	}}
	var out strings.Builder

	printSyncReport(&out, rep, nil, false)

	for _, want := range []string{
		"replaced plan.txt, the old version is kept in .squirrel-history for at least 2h\n",
		"old.txt, kept in .squirrel-history for at least 2h\n",
		"back in the folder as log (edited on a, 1 June).txt\n",
		"2.0 KiB of old versions kept in .squirrel-history for at least 2h\n",
		"3 old file(s) wait in .squirrel-history\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report lacks %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	rep.Fetch = sync.FetchResult{Replaced: []string{"plan.txt"}, Removed: []string{"old.txt"}, KeptBytes: 2048}
	printSyncReport(&out, rep, nil, false)
	if got := out.String(); strings.Contains(got, ".squirrel-history") || !strings.Contains(got, "    old.txt\n") {
		t.Errorf("with keep_replaced_for at zero the report says:\n%s", got)
	}
}
