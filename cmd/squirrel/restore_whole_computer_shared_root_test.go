package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/sync"
)

// newSharedRoot is two machines, "a" with the folder docs and "b" with photos,
// that push to one destination root and are then lost, b having pushed last.
// What it returns restores both folders on a new machine.
func newSharedRoot(t *testing.T, layout string) lostMachine {
	t.Helper()
	m := newMachine(t, "format = \""+layout+"\"\n", "docs", "photos")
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

var suggestedRestore = regexp.MustCompile(`squirrel (restore --whole-computer --from \S+ --snapshot \S+ --execute)`)

// suggestion is the restore command the error offers.
func suggestion(t *testing.T, err error) []string {
	t.Helper()
	match := suggestedRestore.FindStringSubmatch(err.Error())
	if match == nil {
		t.Fatalf("no index copy offered:\n%v", err)
	}
	return append(strings.Fields(match[1]), "--yes")
}

// TestWholeRestoreNamesAFolderTheIndexDoesNotKnow: the newest index copy on a root
// two machines share is the other machine's. The folder it doesn't know is
// named with its own index copy, and restoring with that one brings it back.
func TestWholeRestoreNamesAFolderTheIndexDoesNotKnow(t *testing.T) {
	m := newSharedRoot(t, "encrypted")

	out, err := runCLIExpectErr(t, m.wholeRestoreArgs()...)

	m.checkRestored(t, "photos")
	wantContains(t, err.Error(), "restore docs", "doesn't know its files")
	if strings.Contains(out, "restore complete") || strings.Contains(err.Error(), "restore photos") {
		t.Errorf("error = %v; output:\n%s", err, out)
	}

	_, err = runCLIExpectErr(t, m.args(suggestion(t, err)...)...)

	m.checkRestored(t, "docs")
	m.checkRestored(t, "photos")
	wantContains(t, err.Error(), "restore photos", "If an earlier `restore --whole-computer` already restored photos, its files are still on disk, and `squirrel index photos` records them")
	if strings.Contains(err.Error(), "restore docs") {
		t.Errorf("the second restore names the folder it restored:\n%v", err)
	}
}

// TestWholeRestoreOfASharedMirrorRootRestoresEveryFolder: a mirror restores a folder
// the installed index doesn't know from its receipts.
func TestWholeRestoreOfASharedMirrorRootRestoresEveryFolder(t *testing.T) {
	m := newSharedRoot(t, "mirror")

	out := runCLI(t, m.wholeRestoreArgs()...)

	m.checkRestored(t, "docs")
	m.checkRestored(t, "photos")
	wantContains(t, out, "restore complete")
}

// TestWholeRestoreAcceptsAFolderSyncedWhileEmpty: nothing comes back to it, and the
// index records its sync.
func TestWholeRestoreAcceptsAFolderSyncedWhileEmpty(t *testing.T) {
	for _, layout := range []string{"mirror", "encrypted"} {
		t.Run(layout, func(t *testing.T) {
			m := newMachine(t, "format = \""+layout+"\"\n", "docs", "bare")
			for _, name := range []string{"a.txt", "sub"} {
				if err := os.RemoveAll(filepath.Join(m.path("bare"), name)); err != nil {
					t.Fatal(err)
				}
			}
			m.indexAndSync(t, "--init")
			m.lose(t)

			out := runCLI(t, m.wholeRestoreArgs()...)

			wantContains(t, out, "restore complete")
		})
	}
}

// TestWholeRestoreOfAFolderNeverSyncedFails: no index copy of it exists to offer.
func TestWholeRestoreOfAFolderNeverSyncedFails(t *testing.T) {
	m := loseMachineAfter(t, "format = \"encrypted\"\n", nil, "docs")
	body, err := os.ReadFile(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, m.cfgPath, string(body)+"\n[volumes.art]\npath = \""+m.path("art")+"\"\nsync_to = [\"backup\"]\n")

	out, err := runCLIExpectErr(t, m.wholeRestoreArgs()...)

	m.checkRestored(t, "docs")
	wantContains(t, err.Error(), "restore art", "holds no other index copy of art")
	if strings.Contains(out, "restore complete") || strings.Contains(err.Error(), "--snapshot") {
		t.Errorf("error = %v; output:\n%s", err, out)
	}
}

// TestWholeRestoreOffersTheFoldersNewestOtherCopy: neither the installed copy nor
// another folder's is offered.
func TestWholeRestoreOffersTheFoldersNewestOtherCopy(t *testing.T) {
	plan := wholeComputerPlan{dest: &config.Destination{Name: "backup"}, chosen: sync.IndexSnapshot{Volume: "docs", Name: "installed"}}
	plan.snapshots = []sync.IndexSnapshot{
		plan.chosen,
		{Volume: "photos", Name: "of-photos"},
		{Volume: "docs", Name: "newer"},
		{Volume: "docs", Name: "older"},
	}

	got := whatToTry("docs", plan, "other", plan.snapshots)

	wantContains(t, got, "--snapshot newer --execute")
	if strings.Count(got, "--snapshot") != 1 {
		t.Errorf("offered more than one copy:\n%s", got)
	}
}

// TestWholeRestoreNamesAFolderRecordedAsDeleted: the files were deleted, then two
// rounds of index and sync left index copies that record every file as missing.
// Restoring with one brings nothing back and says so, and the copies offered
// lead back to one that restores the files.
func TestWholeRestoreNamesAFolderRecordedAsDeleted(t *testing.T) {
	m := loseMachineAfter(t, "format = \"encrypted\"\n", func(m lostMachine) {
		for _, name := range []string{"a.txt", filepath.Join("sub", "b.txt")} {
			if err := os.Remove(filepath.Join(m.path("docs"), name)); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			m.indexAndSync(t)
		}
	}, "docs")

	out, err := runCLIExpectErr(t, m.wholeRestoreArgs()...)

	wantContains(t, err.Error(), "restore docs", "records its 2 file(s) as deleted", "If you deleted them yourself, nothing is missing")
	if strings.Contains(out, "restore complete") {
		t.Errorf("restore complete with no file back:\n%s", out)
	}
	_, err = runCLIExpectErr(t, m.args(suggestion(t, err)...)...)
	runCLI(t, m.args(suggestion(t, err)...)...)
	m.checkRestored(t, "docs")
}

// TestWholeRestoreBringsBackWhatAFailedRestoreCouldNotRead: a restore that
// couldn't read the packs, then two rounds of index and sync, leave the files to
// restore. None of them counts as deleted.
func TestWholeRestoreBringsBackWhatAFailedRestoreCouldNotRead(t *testing.T) {
	m := loseMachineAfter(t, "format = \"encrypted\"\n", nil, "docs")
	putBack := holdBack(t, m.dest, "packs")
	_, err := runCLIExpectErr(t, m.wholeRestoreArgs()...)
	wantContains(t, err.Error(), "restore did not complete cleanly")
	putBack()
	for range 2 {
		runCLI(t, m.args("index", "docs")...)
		if _, err := runAnyway(m.args("sync")); err != nil {
			runCLI(t, m.args("sync")...)
		}
	}

	runCLI(t, m.wholeRestoreArgs()...)

	m.checkRestored(t, "docs")
}

// holdBack moves the paths under root out of reach, until the returned
// function puts them back.
func holdBack(t *testing.T, root string, paths ...string) (putBack func()) {
	t.Helper()
	held := t.TempDir()
	move := func(from, to string) {
		for i, p := range paths {
			name := strconv.Itoa(i)
			src, dst := filepath.Join(from, name), filepath.Join(to, filepath.FromSlash(p))
			if from == root {
				src, dst = filepath.Join(from, filepath.FromSlash(p)), filepath.Join(to, name)
			}
			if err := os.Rename(src, dst); err != nil {
				t.Fatal(err)
			}
		}
	}
	move(root, held)
	return func() { move(held, root) }
}
