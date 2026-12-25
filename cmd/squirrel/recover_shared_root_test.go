package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/sync"
)

// newSharedRoot is two machines, "a" with the folder docs and "b" with photos,
// that push to one destination root and are then lost, b having pushed last.
// What it returns recovers both folders on a new machine.
func newSharedRoot(t *testing.T, layout string) lostMachine {
	t.Helper()
	m := newMachine(t, "layout = \""+layout+"\"\n", "docs", "photos")
	both, err := os.ReadFile(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	header, volumes, ok := strings.Cut(string(both), "\n[volumes.docs]")
	if !ok {
		t.Fatalf("config has no docs volume:\n%s", both)
	}
	docs, photos, ok := strings.Cut("\n[volumes.docs]"+volumes, "\n[volumes.photos]")
	if !ok {
		t.Fatalf("config has no photos volume:\n%s", both)
	}
	for _, machine := range []struct{ node, volume, section string }{
		{"a", "docs", docs},
		{"b", "photos", "\n[volumes.photos]" + photos},
	} {
		body := strings.Replace(header, `node_name = "thisnode"`, `node_name = "`+machine.node+`"`, 1)
		body = strings.Replace(body, "index.db", machine.node+".db", 1)
		cfg := writeCheckConfig(t, body+machine.section)
		runCLI(t, "--config", cfg, "index", machine.volume)
		// A packed root counts both machines' runs from 1, so the second
		// one's first push can meet the first one's placement map.
		if _, err := runAnyway([]string{"--config", cfg, "sync", "--init"}); err != nil {
			runCLI(t, "--config", cfg, "sync")
		}
	}
	m.lose(t)
	return m
}

var suggestedRecover = regexp.MustCompile(`squirrel (recover --from \S+ --snapshot \S+ --execute)`)

// suggestion is the recover command the error offers.
func suggestion(t *testing.T, err error) []string {
	t.Helper()
	match := suggestedRecover.FindStringSubmatch(err.Error())
	if match == nil {
		t.Fatalf("no index copy offered:\n%v", err)
	}
	return append(strings.Fields(match[1]), "--yes")
}

// TestRecoverNamesAFolderTheIndexDoesNotKnow: the newest index copy on a root
// two machines share is the other machine's. The folder it doesn't know is
// named with its own index copy, and recovering with that one brings it back.
func TestRecoverNamesAFolderTheIndexDoesNotKnow(t *testing.T) {
	m := newSharedRoot(t, "packed")

	out, err := runCLIExpectErr(t, m.recoverArgs()...)

	m.checkRestored(t, "photos")
	wantContains(t, err.Error(), "restore docs", "doesn't know its files")
	if strings.Contains(out, "recovery complete") || strings.Contains(err.Error(), "restore photos") {
		t.Errorf("error = %v; output:\n%s", err, out)
	}

	_, err = runCLIExpectErr(t, m.args(suggestion(t, err)...)...)

	m.checkRestored(t, "docs")
	m.checkRestored(t, "photos")
	wantContains(t, err.Error(), "restore photos", "If an earlier recover already restored photos, its files are still there")
	if strings.Contains(err.Error(), "restore docs") {
		t.Errorf("the second recovery names the folder it restored:\n%v", err)
	}
}

// TestRecoverOfASharedMirrorRootRestoresEveryFolder: a mirror restores a folder
// the installed index doesn't know from its receipts.
func TestRecoverOfASharedMirrorRootRestoresEveryFolder(t *testing.T) {
	m := newSharedRoot(t, "mirror")

	out := runCLI(t, m.recoverArgs()...)

	m.checkRestored(t, "docs")
	m.checkRestored(t, "photos")
	wantContains(t, out, "recovery complete")
}

// TestRecoverAcceptsAFolderSyncedWhileEmpty: nothing comes back to it, and the
// index records its sync.
func TestRecoverAcceptsAFolderSyncedWhileEmpty(t *testing.T) {
	for _, layout := range []string{"mirror", "packed"} {
		t.Run(layout, func(t *testing.T) {
			m := newMachine(t, "layout = \""+layout+"\"\n", "docs", "bare")
			for _, name := range []string{"a.txt", "sub"} {
				if err := os.RemoveAll(filepath.Join(m.path("bare"), name)); err != nil {
					t.Fatal(err)
				}
			}
			m.indexAndSync(t, "--init")
			m.lose(t)

			out := runCLI(t, m.recoverArgs()...)

			wantContains(t, out, "recovery complete")
		})
	}
}

// TestRecoverOfAFolderNeverSyncedFails: no index copy of it exists to offer.
func TestRecoverOfAFolderNeverSyncedFails(t *testing.T) {
	m := loseMachineAfter(t, "layout = \"packed\"\n", nil, "docs")
	body, err := os.ReadFile(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, m.cfgPath, string(body)+"\n[volumes.art]\npath = \""+m.path("art")+"\"\nsync_to = [\"backup\"]\n")

	out, err := runCLIExpectErr(t, m.recoverArgs()...)

	m.checkRestored(t, "docs")
	wantContains(t, err.Error(), "restore art", "holds no other index copy of art")
	if strings.Contains(out, "recovery complete") || strings.Contains(err.Error(), "--snapshot") {
		t.Errorf("error = %v; output:\n%s", err, out)
	}
}

// TestRecoverOffersTheFoldersNewestOtherCopy: neither the installed copy nor
// another folder's is offered.
func TestRecoverOffersTheFoldersNewestOtherCopy(t *testing.T) {
	plan := recoverPlan{dest: &config.Destination{Name: "backup"}, chosen: sync.IndexSnapshot{Volume: "docs", Name: "installed"}}
	plan.snapshots = []sync.IndexSnapshot{
		plan.chosen,
		{Volume: "photos", Name: "of-photos"},
		{Volume: "docs", Name: "newer"},
		{Volume: "docs", Name: "older"},
	}

	got := whatToTry("docs", plan)

	wantContains(t, got, "--snapshot newer --execute")
	if strings.Count(got, "--snapshot") != 1 {
		t.Errorf("offered more than one copy:\n%s", got)
	}
}
