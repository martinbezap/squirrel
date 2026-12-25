package main

import (
	"fmt"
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

var suggestedRecover = regexp.MustCompile("squirrel (recover --from [^ ]+ --snapshot [^ ]+ --execute)[^\n]*\\(([^,]+), ")

// suggestion is the first recover command the error offers, and the folder
// whose index copy it names.
func suggestion(t *testing.T, err error) (args []string, volume string) {
	t.Helper()
	match := suggestedRecover.FindStringSubmatch(err.Error())
	if match == nil {
		t.Fatalf("no index copy offered:\n%v", err)
	}
	return append(strings.Fields(match[1]), "--yes"), match[2]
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
	second, volume := suggestion(t, err)
	if volume != "docs" {
		t.Errorf("offered first a copy of %s, want one of docs:\n%v", volume, err)
	}

	_, err = runCLIExpectErr(t, m.args(second...)...)

	m.checkRestored(t, "docs")
	m.checkRestored(t, "photos")
	wantContains(t, err.Error(), "restore photos", "already holds files, which stay")
	if strings.Contains(err.Error(), "--snapshot") || strings.Contains(err.Error(), "restore docs") {
		t.Errorf("the second recovery sends back to where the first one was:\n%v", err)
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
	wantContains(t, err.Error(), "restore art", "holds no index copy of it")
	if strings.Contains(out, "recovery complete") || strings.Contains(err.Error(), "--snapshot") {
		t.Errorf("error = %v; output:\n%s", err, out)
	}
}

// TestRecoverOffersFewCopiesTheFoldersOwnFirst: the copy just installed is left
// out, the folder's own come first and the rest is counted.
func TestRecoverOffersFewCopiesTheFoldersOwnFirst(t *testing.T) {
	plan := recoverPlan{dest: &config.Destination{Name: "backup"}, chosen: sync.IndexSnapshot{Volume: "photos", Name: "installed"}}
	plan.snapshots = []sync.IndexSnapshot{plan.chosen}
	for i := range 3 {
		plan.snapshots = append(plan.snapshots, sync.IndexSnapshot{Volume: "photos", Name: fmt.Sprintf("other-%d", i)})
	}
	plan.snapshots = append(plan.snapshots, sync.IndexSnapshot{Volume: "docs", Name: "own"})

	got := whatToTry(&config.Volume{Name: "docs", Path: filepath.Join(t.TempDir(), "docs")}, plan)

	var offered []string
	for _, match := range regexp.MustCompile(`--snapshot (\S+)`).FindAllStringSubmatch(got, -1) {
		offered = append(offered, match[1])
	}
	if strings.Join(offered, " ") != "own other-0 other-1" {
		t.Errorf("offered %v:\n%s", offered, got)
	}
	wantContains(t, got, "and 1 more")
}
