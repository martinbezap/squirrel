package main

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// twoRoots is a machine whose folder docs pushes to the destination backup and
// photos to the destination other, lost and recovered from backup, with a photo
// then added to docs, pushed and freed.
func twoRoots(t *testing.T) lostMachine {
	t.Helper()
	m := newMachine(t, "layout = \"packed\"\n", "docs", "photos")
	body, err := os.ReadFile(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	docs, photos, ok := strings.Cut(string(body), "\n[volumes.photos]")
	if !ok {
		t.Fatalf("config has no photos volume:\n%s", body)
	}
	photos = strings.ReplaceAll(photos, `["backup"]`, `["other"]`)
	other := filepath.Join(m.root, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, m.cfgPath, docs+"\n[volumes.photos]"+photos+
		"\n[destinations.other]\n"+localVault(nil, other)+"layout = \"packed\"\n")
	m.indexAndSync(t, "--init")
	m.lose(t)

	runCLI(t, m.recoverArgs()...)
	writeTestFile(t, filepath.Join(m.path("docs"), "new.jpg"), "a new photo")
	runCLI(t, m.args("index", "docs")...)
	runCLI(t, m.args("sync", "--to", "backup", "--init")...)
	runCLI(t, m.args("offload", "docs", "new.jpg")...)
	if _, err := os.Stat(filepath.Join(m.path("docs"), "new.jpg")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("new.jpg was not offloaded (err=%v)", err)
	}
	return m
}

func (m lostMachine) recoverFromOther(flags ...string) []string {
	return m.args(append([]string{"recover", "--from", "other", "--execute"}, flags...)...)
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

// TestRecoverKeepsTheOnlyRecordOfAFreedFile: the older index on the other
// destination doesn't know the freed photo, so it isn't installed. The commands
// named bring the photo back, after which it is.
func TestRecoverKeepsTheOnlyRecordOfAFreedFile(t *testing.T) {
	m := twoRoots(t)
	live, err := os.ReadFile(m.newDB)
	if err != nil {
		t.Fatal(err)
	}

	_, err = runCLIExpectErr(t, m.recoverFromOther("--yes")...)

	wantContains(t, err.Error(), "1 file(s)", "volume docs", "new.jpg", "--force")
	if now, readErr := os.ReadFile(m.newDB); readErr != nil || !bytes.Equal(now, live) {
		t.Errorf("the refused recovery changed the live index (%v)", readErr)
	}
	for _, command := range printedCommands(t, err.Error()) {
		runCLI(t, m.args(command...)...)
	}
	runCLI(t, m.recoverFromOther("--yes")...)

	runCLI(t, m.args("index", "docs")...)
	photo := filepath.Join(m.path("docs"), "new.jpg")
	if got, err := os.ReadFile(photo); err != nil || string(got) != "a new photo" {
		t.Errorf("new.jpg = %q, %v", got, err)
	}
	wantContains(t, runCLI(t, m.args("query", photo)...), "new.jpg")
}

// TestForcedRecoverAsksBeforeForgettingFreedFiles: --force lists them and asks
// once more.
func TestForcedRecoverAsksBeforeForgettingFreedFiles(t *testing.T) {
	m := twoRoots(t)
	live, err := os.ReadFile(m.newDB)
	if err != nil {
		t.Fatal(err)
	}
	run := func(answers ...string) string {
		var out bytes.Buffer
		root := newRootCmd()
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetIn(&answerReader{answers: answers})
		root.SetArgs(m.recoverFromOther("--force"))
		if err := root.Execute(); err != nil {
			t.Fatalf("recover --force: %v\n%s", err, out.String())
		}
		return out.String()
	}

	declined := run("y\n", "n\n")

	wantContains(t, declined, "new.jpg", "kept beside the new one", "stopped")
	if now, readErr := os.ReadFile(m.newDB); readErr != nil || !bytes.Equal(now, live) {
		t.Errorf("the declined recovery changed the live index (%v)", readErr)
	}

	run("y\n", "y\n", "y\n")

	if kept, _ := filepath.Glob(m.newDB + ".pre-restore-*[0-9]"); len(kept) != 1 {
		t.Errorf("replaced indexes kept = %v, want one", kept)
	}
}

// TestRecoverOfAnotherSchemaNamesTheSchema: an index copy this binary can't
// install is refused for its schema version, before any freed file is compared.
func TestRecoverOfAnotherSchemaNamesTheSchema(t *testing.T) {
	m := twoRoots(t)
	copies, err := filepath.Glob(filepath.Join(m.root, "other", "photos", ".squirrel-index", "index-*.db"))
	if err != nil || len(copies) == 0 {
		t.Fatalf("index copies on other = %v, %v", copies, err)
	}
	for _, path := range copies {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO schema_version (version) VALUES (?)`, store.SchemaVersion+1); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}

	for _, flags := range [][]string{{"--yes"}, {"--yes", "--force"}} {
		out, err := runCLIExpectErr(t, m.recoverFromOther(flags...)...)

		wantContains(t, err.Error(), "snapshot is at schema v")
		if strings.Contains(out+err.Error(), "offloaded") {
			t.Errorf("%v: error = %v; output:\n%s", flags, err, out)
		}
	}
}

// TestForcedRecoverReplacesABrokenIndex: without --force it stays, and with it
// recover says the freed files weren't checked.
func TestForcedRecoverReplacesABrokenIndex(t *testing.T) {
	m := loseMachine(t, "docs")
	if err := os.MkdirAll(filepath.Dir(m.newDB), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, m.newDB, "not a database")

	_, err := runCLIExpectErr(t, m.recoverArgs()...)
	wantContains(t, err.Error(), "--force")
	if got, err := os.ReadFile(m.newDB); err != nil || string(got) != "not a database" {
		t.Errorf("the broken index changed: %q, %v", got, err)
	}
	out := runCLI(t, m.args("recover", "--from", "backup", "--execute", "--yes", "--force")...)

	wantContains(t, out, "could not be checked", "recovery complete")
}

// TestRecoverAgainAfterOffload: a second recover from the same destination goes
// through with files offloaded before the loss, and with one offloaded since
// whose push uploaded a newer index copy.
func TestRecoverAgainAfterOffload(t *testing.T) {
	for _, layout := range []string{"mirror", "packed"} {
		t.Run(layout, func(t *testing.T) {
			m := loseMachineAfter(t, "layout = \""+layout+"\"\n", func(m lostMachine) {
				runCLI(t, "--config", m.cfgPath, "offload", "docs", "a.txt")
				runCLI(t, "--config", m.cfgPath, "sync")
			}, "docs")
			runCLI(t, m.recoverArgs()...)
			runCLI(t, m.recoverArgs()...)

			writeTestFile(t, filepath.Join(m.path("docs"), "since.txt"), "added after the recovery")
			runCLI(t, m.args("index", "docs")...)
			if _, err := runAnyway(m.args("sync")); err != nil {
				runCLI(t, m.args("sync")...)
			}
			runCLI(t, m.args("offload", "docs", "since.txt")...)
			if _, err := os.Stat(filepath.Join(m.path("docs"), "since.txt")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("since.txt was not offloaded (err=%v)", err)
			}
			runCLI(t, m.recoverArgs()...)

			m.checkRestored(t, "docs")
			if got, err := os.ReadFile(filepath.Join(m.path("docs"), "since.txt")); err != nil || string(got) != "added after the recovery" {
				t.Errorf("since.txt = %q, %v", got, err)
			}
		})
	}
}

// TestRecoverNeedsTheFreedFileOnTheDestinationItRestoresFrom: the index copy on
// backup lists the freed file as present, uploaded by another volume's push, and
// the file itself only ever went to other.
func TestRecoverNeedsTheFreedFileOnTheDestinationItRestoresFrom(t *testing.T) {
	m := newMachine(t, "layout = \"packed\"\n", "docs", "photos")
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
	writeTestFile(t, m.cfgPath, docsToBoth+"\n[destinations.other]\n"+localVault(nil, other)+"layout = \"packed\"\n")
	m.indexAndSync(t, "--init")
	here := func(args ...string) []string { return append([]string{"--config", m.cfgPath}, args...) }
	late := filepath.Join(m.path("docs"), "late.jpg")
	writeTestFile(t, late, "only on other")
	runCLI(t, here("index", "docs")...)
	runCLI(t, here("sync", "photos", "--to", "backup")...)
	runCLI(t, here("sync", "docs", "--to", "other")...)
	runCLI(t, here("offload", "docs", "late.jpg")...)
	recoverHere := here("recover", "--from", "backup", "--execute", "--yes")

	_, err = runCLIExpectErr(t, recoverHere...)

	wantContains(t, err.Error(), "late.jpg", "squirrel restore docs --from other --in-place")
	for _, command := range printedCommands(t, err.Error()) {
		runCLI(t, here(command...)...)
	}
	runCLI(t, recoverHere...)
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
	var files []store.FreedFile
	for i := range offloadedPathsShown + 2 {
		files = append(files, store.FreedFile{Volume: "docs", Path: fmt.Sprintf("d%d", i)})
	}
	files = append(files, store.FreedFile{Volume: "photos", Path: "p0"})

	list, commands := describeForgotten(cfg, "near", files)

	wantContains(t, list, "forget 8 file(s)", "volume docs: 7 file(s)", "    d4\n    … and 2 more", "volume photos: 1 file(s)\n    p0")
	wantContains(t, commands, "squirrel restore docs --from far --in-place", "volume photos syncs to nothing")
}
