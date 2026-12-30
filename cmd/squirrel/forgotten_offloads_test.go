package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

func (m lostMachine) restoreFromOther(flags ...string) []string {
	return m.args(append([]string{"restore", "--whole-computer", "--from", "other", "--execute"}, flags...)...)
}

// printedCommands are the indented squirrel commands of a message, as arguments
// of the command line.
func printedCommands(t *testing.T, message string) [][]string {
	t.Helper()
	var commands [][]string
	for line := range strings.SplitSeq(message, "\n") {
		if command, ok := strings.CutPrefix(line, "  squirrel "); ok {
			commands = append(commands, strings.Fields(command))
		}
	}
	if len(commands) == 0 {
		t.Fatalf("no commands named:\n%s", message)
	}
	return commands
}

// TestWholeRestoreKeepsTheOnlyRecordOfAFreedFile: the older index on the other
// destination doesn't know the freed photo, so it isn't installed. The commands
// named bring the photo back, after which it is.
func TestWholeRestoreKeepsTheOnlyRecordOfAFreedFile(t *testing.T) {
	m := freedBeforeTheLoss(t, "encrypted", `["backup"]`, "")
	m.freeNewPhoto(t)
	live, err := os.ReadFile(m.newDB)
	if err != nil {
		t.Fatal(err)
	}

	_, err = runCLIExpectErr(t, m.restoreFromOther("--yes")...)

	wantContains(t, err.Error(), "1 file(s)", "volume docs", "new.jpg", "--force")
	if strings.Contains(err.Error(), "mount its disk") {
		t.Errorf("the folder is in place:\n%v", err)
	}
	if strings.Contains(err.Error(), "squirrel index") {
		t.Errorf("an index before the restore would record a file as missing:\n%v", err)
	}
	if now, readErr := os.ReadFile(m.newDB); readErr != nil || !bytes.Equal(now, live) {
		t.Errorf("the refused restore changed the live index (%v)", readErr)
	}
	for _, command := range printedCommands(t, err.Error()) {
		runCLI(t, m.args(command...)...)
	}
	runCLI(t, m.restoreFromOther("--yes")...)

	runCLI(t, m.args("index", "docs")...)
	photo := filepath.Join(m.path("docs"), "new.jpg")
	if got, err := os.ReadFile(photo); err != nil || string(got) != "a new photo" {
		t.Errorf("new.jpg = %q, %v", got, err)
	}
	wantContains(t, runCLI(t, m.args("query", photo)...), "new.jpg")
}

// TestForcedWholeRestoreAsksBeforeForgettingFreedFiles: --force lists the files that
// would be lost and those that would be replaced, and asks once about both.
func TestForcedWholeRestoreAsksBeforeForgettingFreedFiles(t *testing.T) {
	m := freedBeforeTheLoss(t, "encrypted", `["backup", "other"]`, "docs alpha, edited")
	freed, aside := filepath.Join(m.path("docs"), "a.txt"), filepath.Join(m.root, "aside")
	move := func(from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	move(freed, aside)
	m.freeNewPhoto(t)
	move(aside, freed)
	live, err := os.ReadFile(m.newDB)
	if err != nil {
		t.Fatal(err)
	}

	declined := m.answering(t, []string{"--force"}, "y\n", "n\n")

	wantContains(t, declined, "forget 2 file(s)", "a.txt", "new.jpg", "puts that version in place",
		"kept beside the new one", "stopped")
	if asked := strings.Count(declined, "[y/N]"); asked != 2 {
		t.Errorf("questions = %d, want phase 1 and one more:\n%s", asked, declined)
	}
	if now, readErr := os.ReadFile(m.newDB); readErr != nil || !bytes.Equal(now, live) {
		t.Errorf("the declined restore changed the live index (%v)", readErr)
	}

	m.answering(t, []string{"--force"}, "y\n", "y\n", "y\n")

	if kept, _ := filepath.Glob(m.newDB + ".pre-restore-*[0-9]"); len(kept) != 1 {
		t.Errorf("replaced indexes kept = %v, want one", kept)
	}
}

// TestWholeRestoreAsksBeforeReplacingAFreedFile: a.txt was edited and freed after its
// last push to other, so restoring from other puts the older version in its
// place. A whole-computer restore asks first, also after a refusal and the restore it names.
func TestWholeRestoreAsksBeforeReplacingAFreedFile(t *testing.T) {
	for _, layout := range []string{"mirror", "encrypted"} {
		t.Run(layout, func(t *testing.T) {
			m := freedBeforeTheLoss(t, layout, `["backup", "other"]`, "docs alpha, edited")
			freed := filepath.Join(m.path("docs"), "a.txt")
			holds := func(path, want string) {
				t.Helper()
				if got, err := os.ReadFile(path); err != nil || string(got) != want {
					t.Errorf("%s = %q, %v; want %q", path, got, err, want)
				}
			}
			live, err := os.ReadFile(m.newDB)
			if err != nil {
				t.Fatal(err)
			}

			declined := m.answering(t, nil, "y\n", "n\n")

			wantContains(t, declined, "asks before it replaces one that is on disk", "a.txt", "puts that version in place",
				".squirrel-restore-history/", "stopped")
			holds(freed, "docs alpha, edited")
			holds(m.newDB, string(live))

			if err := os.Remove(freed); err != nil {
				t.Fatal(err)
			}
			_, err = runCLIExpectErr(t, m.restoreFromOther("--yes")...)
			for _, command := range printedCommands(t, err.Error()) {
				runCLI(t, m.args(command...)...)
			}
			out := runCLI(t, m.restoreFromOther("--yes")...)

			wantContains(t, out, "forgets these files? yes (--yes)", "restore complete")
			holds(freed, "docs alpha")
			kept, err := filepath.Glob(filepath.Join(m.path("docs"), ".squirrel-restore-history", "*", "a.txt"))
			if err != nil || len(kept) != 1 {
				t.Fatalf("restore history of a.txt = %v, %v", kept, err)
			}
			holds(kept[0], "docs alpha, edited")
		})
	}
}

// TestForcedWholeRestoreReplacesABrokenIndex: without --force it stays, and with it
// the whole-computer restore says the freed files weren't checked.
func TestForcedWholeRestoreReplacesABrokenIndex(t *testing.T) {
	m := loseMachine(t, "docs")
	if err := os.MkdirAll(filepath.Dir(m.newDB), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, m.newDB, "not a database")

	_, err := runCLIExpectErr(t, m.wholeRestoreArgs()...)
	wantContains(t, err.Error(), "--force")
	if got, err := os.ReadFile(m.newDB); err != nil || string(got) != "not a database" {
		t.Errorf("the broken index changed: %q, %v", got, err)
	}
	out := runCLI(t, m.args("restore", "--whole-computer", "--from", "backup", "--execute", "--yes", "--force")...)

	wantContains(t, out, "could not be checked", "restore complete")
}

// TestWholeRestoreAgainAfterOffload: a second whole-computer restore from the same destination goes
// through with files offloaded before the loss, and with one offloaded since
// whose push uploaded a newer index copy.
func TestWholeRestoreAgainAfterOffload(t *testing.T) {
	for _, layout := range []string{"mirror", "encrypted"} {
		t.Run(layout, func(t *testing.T) {
			m := loseMachineAfter(t, "format = \""+layout+"\"\n", func(m lostMachine) {
				runCLI(t, "--config", m.cfgPath, "offload", "docs", "a.txt")
				runCLI(t, "--config", m.cfgPath, "sync")
			}, "docs")
			runCLI(t, m.wholeRestoreArgs()...)
			runCLI(t, m.wholeRestoreArgs()...)

			writeTestFile(t, filepath.Join(m.path("docs"), "since.txt"), "added after the restore")
			runCLI(t, m.args("index", "docs")...)
			if _, err := runAnyway(m.args("sync")); err != nil {
				runCLI(t, m.args("sync")...)
			}
			runCLI(t, m.args("offload", "docs", "since.txt")...)
			if _, err := os.Stat(filepath.Join(m.path("docs"), "since.txt")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("since.txt was not offloaded (err=%v)", err)
			}
			runCLI(t, m.wholeRestoreArgs()...)

			m.checkRestored(t, "docs")
			if got, err := os.ReadFile(filepath.Join(m.path("docs"), "since.txt")); err != nil || string(got) != "added after the restore" {
				t.Errorf("since.txt = %q, %v", got, err)
			}
		})
	}
}

// TestWholeRestoreNeedsTheFreedFileOnTheDestinationItRestoresFrom: the index copy on
// backup lists the freed file as present, uploaded by another volume's push, and
// the file itself only ever went to other.
func TestWholeRestoreNeedsTheFreedFileOnTheDestinationItRestoresFrom(t *testing.T) {
	m := newMachine(t, "format = \"encrypted\"\n", "docs", "photos")
	body, err := os.ReadFile(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(m.root, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	const backupOnly = "sync_to = [\"backup\"]\noffload_requires = [\"backup\"]\n"
	docsToBoth := strings.Replace(string(body), backupOnly, "sync_to = [\"backup\", \"other\"]\noffload_requires = [\"other\"]\n", 1)
	writeTestFile(t, m.cfgPath, docsToBoth+"\n[destinations.other]\n"+localVault(nil, other)+"format = \"encrypted\"\n")
	m.indexAndSync(t, "--init")
	here := func(args ...string) []string { return append([]string{"--config", m.cfgPath}, args...) }
	late := filepath.Join(m.path("docs"), "late.jpg")
	writeTestFile(t, late, "only on other")
	runCLI(t, here("index", "docs")...)
	runCLI(t, here("sync", "photos", "--to", "backup")...)
	runCLI(t, here("sync", "docs", "--to", "other")...)
	runCLI(t, here("offload", "docs", "late.jpg")...)
	restoreHere := here("restore", "--whole-computer", "--from", "backup", "--execute", "--yes")

	_, err = runCLIExpectErr(t, restoreHere...)

	wantContains(t, err.Error(), "late.jpg", "squirrel restore docs --from other --in-place")
	for _, command := range printedCommands(t, err.Error()) {
		runCLI(t, here(command...)...)
	}
	runCLI(t, restoreHere...)
	if got, err := os.ReadFile(late); err != nil || string(got) != "only on other" {
		t.Errorf("late.jpg = %q, %v", got, err)
	}
}

// TestForgottenFilesAreListedByVolume: each volume has its count, its first
// paths and the commands for a destination offload required, if any can be read.
func TestForgottenFilesAreListedByVolume(t *testing.T) {
	cfg := &config.Config{
		Destinations: map[string]*config.Destination{"near": {Name: "near"}, "far": {Name: "far"}},
		Volumes: map[string]*config.Volume{
			"docs":   {Name: "docs", SyncTo: []string{"near", "far"}, OffloadRequires: []string{"far"}},
			"photos": {Name: "photos", SyncTo: []string{"hub"}, OffloadRequires: []string{"hub"}},
		},
	}
	freed := func(volume, path string) store.FileWithVolume {
		return store.FileWithVolume{Volume: store.Volume{Name: volume}, File: store.FileRow{Path: path}}
	}
	var files []store.FileWithVolume
	for i := range offloadedPathsShown + 2 {
		files = append(files, freed("docs", fmt.Sprintf("d%d", i)))
	}
	files = append(files, freed("photos", "p0"))

	list, commands := describeForgotten(cfg, "near", files)
	cfg.Nodes = map[string]*config.Node{"hub": {Name: "hub"}}
	_, fromHub := describeForgotten(cfg, "near", files)
	wantContains(t, fromHub, "  squirrel restore photos --from hub --in-place\n")

	wantContains(t, list, "forget 8 file(s)", "volume docs: 7 file(s)", "    d4\n    … and 2 more", "volume photos: 1 file(s)\n    p0")
	wantContains(t, commands, "mount its disk or put the folder back first.\n  squirrel restore docs --from far --in-place",
		"volume photos syncs to nothing")
}

// TestWholeRestoreAfterAFailedRestoreKeepsEveryFile: a freed and a never freed file
// are on backup alone, and the restore from it fails. Restoring from other is
// refused, and the one command named brings back both before it goes through.
func TestWholeRestoreAfterAFailedRestoreKeepsEveryFile(t *testing.T) {
	m := newMachineWithOther(t, "encrypted", otherDestination("format = \"encrypted\"\n"), `["backup"]`)
	m.indexAndSync(t, "--init")
	here := func(args ...string) []string { return append([]string{"--config", m.cfgPath}, args...) }
	first := storedPacks(t, m.dest)
	writeTestFile(t, filepath.Join(m.path("docs"), "freed.jpg"), "freed before the loss")
	writeTestFile(t, filepath.Join(m.path("docs"), "keep.jpg"), "never freed")
	runCLI(t, here("index", "docs")...)
	runCLI(t, here("sync", "--to", "backup")...)
	runCLI(t, here("offload", "docs", "freed.jpg")...)
	runCLI(t, here("sync", "--to", "backup")...)
	m.lose(t)
	putBack := holdBack(t, m.dest, slices.DeleteFunc(storedPacks(t, m.dest), func(p string) bool { return slices.Contains(first, p) })...)
	_, err := runCLIExpectErr(t, m.wholeRestoreArgs()...)
	wantContains(t, err.Error(), "restore did not complete cleanly")
	putBack()

	_, err = runCLIExpectErr(t, m.restoreFromOther("--yes")...)

	commands := printedCommands(t, err.Error())
	if len(commands) != 1 || commands[0][0] != "restore" {
		t.Fatalf("commands = %v, want one restore:\n%v", commands, err)
	}
	wantContains(t, err.Error(), "freed.jpg", ".squirrel-restore-history/")
	runCLI(t, m.args(commands[0]...)...)
	runCLI(t, m.restoreFromOther("--yes")...)
	for name, want := range map[string]string{"freed.jpg": "freed before the loss", "keep.jpg": "never freed"} {
		if got, err := os.ReadFile(filepath.Join(m.path("docs"), name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
}

// storedPacks are the pack files of the destination at root, as slash paths
// under it.
func storedPacks(t *testing.T, root string) []string {
	t.Helper()
	var packs []string
	err := filepath.WalkDir(filepath.Join(root, "packs"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), "map") {
			return err
		}
		rel, err := filepath.Rel(root, path)
		packs = append(packs, filepath.ToSlash(rel))
		return err
	})
	if err != nil || len(packs) == 0 {
		t.Fatalf("packs under %s: %v, %v", root, packs, err)
	}
	return packs
}

// freedBeforeTheLoss is a machine whose folder docs pushes to the destinations
// of docsSyncTo and requires backup, and whose folder photos pushes to other.
// a.txt of docs was then freed, with edit as its content if set, and pushed to
// backup. The machine was lost and restored from backup.
func freedBeforeTheLoss(t *testing.T, layout, docsSyncTo, edit string) lostMachine {
	t.Helper()
	m := newMachine(t, "format = \""+layout+"\"\n", "docs", "photos")
	body, err := os.ReadFile(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	docs, photos, ok := strings.Cut(string(body), "\n[volumes.photos]")
	if !ok {
		t.Fatalf("config has no photos volume:\n%s", body)
	}
	other := filepath.Join(m.root, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, m.cfgPath, strings.Replace(docs, `sync_to = ["backup"]`, "sync_to = "+docsSyncTo, 1)+
		"\n[volumes.photos]"+strings.ReplaceAll(photos, `["backup"]`, `["other"]`)+
		"\n[destinations.other]\n"+localVault(nil, other)+"format = \""+layout+"\"\n")
	m.indexAndSync(t, "--init")
	if edit != "" {
		writeTestFile(t, filepath.Join(m.path("docs"), "a.txt"), edit)
	}
	here := func(args ...string) []string { return append([]string{"--config", m.cfgPath}, args...) }
	runCLI(t, here("index", "docs")...)
	runCLI(t, here("sync", "docs", "--to", "backup")...)
	if out := runCLI(t, here("offload", "docs", "a.txt")...); !strings.Contains(out, "offloaded=1") {
		t.Fatalf("a.txt was not offloaded:\n%s", out)
	}
	runCLI(t, here("sync", "docs", "--to", "backup")...)
	m.lose(t)
	runCLI(t, m.wholeRestoreArgs()...)
	return m
}

// freeNewPhoto adds a photo to docs, pushes it to backup and frees it.
func (m lostMachine) freeNewPhoto(t *testing.T) {
	t.Helper()
	photo := filepath.Join(m.path("docs"), "new.jpg")
	writeTestFile(t, photo, "a new photo")
	runCLI(t, m.args("index", "docs")...)
	runCLI(t, m.args("sync", "--to", "backup", "--init")...)
	runCLI(t, m.args("offload", "docs", "new.jpg")...)
	if _, err := os.Stat(photo); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("new.jpg was not offloaded (err=%v)", err)
	}
}

// answering runs the whole-computer restore from other with one typed answer per question.
func (m lostMachine) answering(t *testing.T, flags []string, answers ...string) string {
	t.Helper()
	return m.reading(t, &answerReader{answers: answers}, m.restoreFromOther(flags...))
}

// reading runs the command line with stdin and expects it to succeed.
func (m lostMachine) reading(t *testing.T, stdin io.Reader, args []string) string {
	t.Helper()
	out, err := m.piping(stdin, args)
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return out
}

// piping runs the command line with stdin.
func (m lostMachine) piping(stdin io.Reader, args []string) (string, error) {
	var out bytes.Buffer
	root := newRootCmd()
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetIn(stdin)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

// TestWholeRestoreTakesPipedAnswersInTurn: a pipe delivers every line at once,
// and each question takes its own.
func TestWholeRestoreTakesPipedAnswersInTurn(t *testing.T) {
	m := loseMachine(t, "docs", "photos")
	restore := m.args("restore", "--whole-computer", "--from", "backup", "--execute")

	short, err := m.piping(strings.NewReader("y\n"), restore)

	if err == nil {
		t.Errorf("a run without an answer for phase 2 succeeded:\n%s", short)
	}
	wantContains(t, short, "no answer read", unfinishedRestoreWarning)
	if _, err := os.Stat(m.path("docs")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("docs was restored without a yes (err=%v)", err)
	}

	wantContains(t, m.reading(t, strings.NewReader("y\ny\n"), restore), "restore complete")

	m.checkRestored(t, "docs")
	m.checkRestored(t, "photos")
}

// TestWholeRestoreTakesThreePipedAnswersInTurn: the question about forgotten
// offloads comes between the two phases, and takes the second line.
func TestWholeRestoreTakesThreePipedAnswersInTurn(t *testing.T) {
	const edited = "docs alpha, edited"
	for name, tc := range map[string]struct {
		stdin, content string
		keepsIndex     bool
		fails          bool
		said           []string
	}{
		"every answer":       {"y\ny\ny\n", "docs alpha", false, false, []string{"forgets these files? [y/N] ", "restore complete"}},
		"none for phase 2":   {"y\ny\n", edited, false, true, []string{"no answer read", unfinishedRestoreWarning}},
		"none for forgotten": {"y\n", edited, true, true, []string{"forgets these files? [y/N] \n", "no answer read, so nothing has changed"}},
	} {
		t.Run(name, func(t *testing.T) {
			m := freedBeforeTheLoss(t, "mirror", `["backup", "other"]`, edited)
			live, err := os.ReadFile(m.newDB)
			if err != nil {
				t.Fatal(err)
			}

			out, err := m.piping(strings.NewReader(tc.stdin), m.restoreFromOther())

			if (err != nil) != tc.fails {
				t.Fatalf("error = %v, want one for a missing answer alone\n%s", err, out)
			}
			wantContains(t, out, tc.said...)
			freed := filepath.Join(m.path("docs"), "a.txt")
			if got, err := os.ReadFile(freed); err != nil || string(got) != tc.content {
				t.Errorf("%s = %q, %v; want %q", freed, got, err, tc.content)
			}
			now, err := os.ReadFile(m.newDB)
			if err != nil || bytes.Equal(now, live) != tc.keepsIndex {
				t.Errorf("index unchanged = %v, %v; want %v", bytes.Equal(now, live), err, tc.keepsIndex)
			}
		})
	}
}

// TestWholeRestoreFromTheOtherDestinationAfterARestore: the freed file is on disk
// again, so an index that lists it as present for a folder it doesn't restore
// goes in.
func TestWholeRestoreFromTheOtherDestinationAfterARestore(t *testing.T) {
	for _, layout := range []string{"mirror", "encrypted"} {
		t.Run(layout, func(t *testing.T) {
			m := freedBeforeTheLoss(t, layout, `["backup"]`, "")

			runCLI(t, m.restoreFromOther("--yes")...)

			m.checkRestored(t, "docs")
			m.checkRestored(t, "photos")
		})
	}
}

// TestWholeRestoreCountsOnlyTheFreedContentAsBack: other content at the freed file's
// path doesn't stand in for it, and its content counts under any modification
// time.
func TestWholeRestoreCountsOnlyTheFreedContentAsBack(t *testing.T) {
	m := freedBeforeTheLoss(t, "encrypted", `["backup"]`, "")
	freed := filepath.Join(m.path("docs"), "a.txt")
	for _, content := range []string{"docs omega", "something longer than the freed file"} {
		writeTestFile(t, freed, content)

		_, err := runCLIExpectErr(t, m.restoreFromOther("--yes")...)

		wantContains(t, err.Error(), "a.txt")
	}
	writeTestFile(t, freed, "docs alpha")
	longAgo := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(freed, longAgo, longAgo); err != nil {
		t.Fatal(err)
	}

	runCLI(t, m.restoreFromOther("--yes")...)
}
