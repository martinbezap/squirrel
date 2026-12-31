package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/volmark"
)

// newSplitMachine indexes and syncs a machine whose photos go to "backup" and
// whose docs go only to "other", a destination of the given layout, with a
// volume that syncs nowhere.
// The docs are pushed, then the photos, then the docs again with a new file and
// an edited one, so the index on "backup" knows an older state of the docs than
// "other" holds.
func newSplitMachine(t *testing.T, layout string) lostMachine {
	t.Helper()
	m := newMachine(t, "format = \"encrypted\"\n", "docs", "photos")
	body, err := os.ReadFile(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	config := strings.Replace(string(body), "sync_to = [\"backup\"]\noffload_requires = [\"backup\"]", "sync_to = [\"other\"]", 1)
	config += "\n[destinations.other]\ntype = \"local\"\nroot = \"" + m.otherDest() + "\"\nformat = \"" + layout + "\"\n" +
		"\n[volumes.scratch]\npath = \"" + m.path("scratch") + "\"\n"
	writeTestFile(t, m.cfgPath, config)
	if err := os.MkdirAll(m.otherDest(), 0o755); err != nil {
		t.Fatal(err)
	}
	push := func(v string, flags ...string) {
		runCLI(t, "--config", m.cfgPath, "index", v)
		runCLI(t, append([]string{"--config", m.cfgPath, "sync", v}, flags...)...)
	}
	push("docs", "--init")
	push("photos", "--init")
	writeTestFile(t, filepath.Join(m.path("docs"), "a.txt"), "docs alpha, edited")
	writeTestFile(t, filepath.Join(m.path("docs"), "c.txt"), "docs gamma")
	push("docs")
	return m
}

// checkNewestDocs asserts that the split machine's docs are as it last pushed
// them.
func (m lostMachine) checkNewestDocs(t *testing.T) {
	t.Helper()
	got := readTree(t, m.path("docs"))
	delete(got, volmark.MarkerName)
	want := map[string]string{"a.txt": "docs alpha, edited", "sub/b.txt": "docs beta", "c.txt": "docs gamma"}
	maps.DeleteFunc(got, func(rel, _ string) bool {
		return strings.HasSuffix(rel, "/") || strings.HasPrefix(rel, ".squirrel-restore-history/")
	})
	if !maps.Equal(got, want) {
		t.Errorf("docs hold %q, want %q", got, want)
	}
}

func (m lostMachine) otherDest() string { return filepath.Join(m.root, "other-dest") }

// emptyDocs removes the docs folder and, unless missing is wanted, creates it
// again without anything in it.
func (m lostMachine) emptyDocs(t *testing.T, missing bool) {
	t.Helper()
	if err := os.RemoveAll(m.path("docs")); err != nil {
		t.Fatal(err)
	}
	if missing {
		return
	}
	if err := os.MkdirAll(m.path("docs"), 0o755); err != nil {
		t.Fatal(err)
	}
}

var folderStates = map[string]bool{"missing folder": true, "empty folder": false}

// TestWholeRestoreNamesTheVolumesItLeavesOut: the plan and the end of a whole-computer restore
// name each volume that does not sync to the destination, say to run its
// command first, and the command they give brings the newest files back.
func TestWholeRestoreNamesTheVolumesItLeavesOut(t *testing.T) {
	for _, layout := range []string{"encrypted", "mirror"} {
		for state, missing := range folderStates {
			t.Run(layout+" with "+state, func(t *testing.T) {
				m := newSplitMachine(t, layout)
				m.lose(t)
				if !missing {
					m.emptyDocs(t, false)
				}

				plan := runCLI(t, m.args("restore", "--whole-computer", "--from", "backup")...)
				out := runCLI(t, m.wholeRestoreArgs()...)
				checkLeftOut(t, plan, out,
					"Run these right after this restore, before you index, sync or offload anything. Each `restore --whole-computer` replaces the index:",
					"docs: run `squirrel restore --whole-computer --from other --execute`",
					"scratch: it syncs nowhere")

				then := runCLI(t, m.args("restore", "--whole-computer", "--from", "other", "--execute", "--yes")...)

				m.checkNewestDocs(t)
				m.checkRestored(t, "photos")
				if strings.Contains(then, "photos: ") {
					t.Errorf("the command for docs sends the user back to photos:\n%s", then)
				}
			})
		}
	}
}

func checkLeftOut(t *testing.T, plan, out string, lines ...string) {
	t.Helper()
	_, ending, _ := strings.Cut(out, "restore complete")
	for _, want := range lines {
		if !strings.Contains(plan, want) || !strings.Contains(ending, want) {
			t.Errorf("want %q in the plan and after the end:\n%s\n%s", want, plan, out)
		}
	}
	if strings.Contains(plan, "photos: ") {
		t.Errorf("plan lists the restored volume as left out:\n%s", plan)
	}
}

// TestRestoreBringsBackALostFolder: a folder that is missing or empty is
// restored as it is, and indexing it first records nothing as missing.
func TestRestoreBringsBackALostFolder(t *testing.T) {
	for name, missing := range folderStates {
		t.Run(name, func(t *testing.T) {
			m := newSplitMachine(t, "encrypted")
			m.emptyDocs(t, missing)

			out, err := runCLIExpectErr(t, "--config", m.cfgPath, "index", "docs")
			if !missing && !strings.Contains(err.Error(), "`squirrel restore docs`") {
				t.Errorf("index = %v; want it to point at restore\n%s", err, out)
			}
			runCLI(t, "--config", m.cfgPath, "restore", "docs")

			m.checkNewestDocs(t)
			if marker, err := volmark.Read(m.path("docs")); err != nil || marker.Volume != "docs" {
				t.Errorf("marker = %+v, %v; want volume docs", marker, err)
			}
			if out := runCLI(t, "--config", m.cfgPath, "index", "docs"); !strings.Contains(out, "unchanged=3 missing=0") {
				t.Errorf("index after the restore:\n%s", out)
			}
		})
	}
}

// TestFolderHoldingOtherFilesIsLeftAlone: a folder without a marker that
// holds none of the volume's files is neither indexed nor restored into, and
// neither refusal leads to the other.
func TestFolderHoldingOtherFilesIsLeftAlone(t *testing.T) {
	m := newSplitMachine(t, "encrypted")
	m.emptyDocs(t, false)
	writeTestFile(t, filepath.Join(m.path("docs"), "a.txt.new"), "saved after the loss")

	if _, err := runCLIExpectErr(t, "--config", m.cfgPath, "index", "docs"); !strings.Contains(err.Error(), "move anything the folder holds elsewhere") {
		t.Errorf("index = %v", err)
	}
	out, _ := runCLIExpectErr(t, "--config", m.cfgPath, "restore", "docs", "--in-place")
	if !strings.Contains(out, "move the files elsewhere first") || strings.Contains(out, "squirrel index") {
		t.Errorf("restore refusal:\n%s", out)
	}
	if _, err := os.Lstat(filepath.Join(m.path("docs"), "a.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused restore wrote a.txt (err=%v)", err)
	}
}

// TestARestoreThatPlacesNothingKeepsTheFolderWaiting: index records none of its
// files as missing, index and status name the unfinished restore, and the same
// restore works once its cause is gone.
func TestARestoreThatPlacesNothingKeepsTheFolderWaiting(t *testing.T) {
	m := newSplitMachine(t, "encrypted")
	m.emptyDocs(t, true)
	away := m.otherDest() + ".away"
	if err := os.Rename(m.otherDest(), away); err != nil {
		t.Fatal(err)
	}
	restore := []string{"--config", m.cfgPath, "restore", "docs"}
	const unfinished = "restore of docs is unfinished"

	_, _ = runCLIExpectErr(t, restore...)
	indexed := runCLI(t, "--config", m.cfgPath, "index", "docs")
	status, _ := runAnyway([]string{"--config", m.cfgPath, "status", "docs"})

	wantContains(t, indexed, "missing=0", unfinished)
	wantContains(t, status, unfinished)
	if err := os.Rename(away, m.otherDest()); err != nil {
		t.Fatal(err)
	}
	runCLI(t, restore...)
	m.checkNewestDocs(t)
	requireUnfinishedFrom(t, m.path("docs"), "")
}

// TestIndexRefusalSaysBothWaysOut: the refusal of an emptied folder names the
// disk to mount, and how to keep a deletion made on purpose.
func TestIndexRefusalSaysBothWaysOut(t *testing.T) {
	m := newSplitMachine(t, "encrypted")
	m.emptyDocs(t, false)

	_, err := runCLIExpectErr(t, "--config", m.cfgPath, "index", "docs")

	for _, want := range []string{"mount that disk first", "restore, then delete the files again and keep .squirrel-volume"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("index = %v; want %q", err, want)
		}
	}
	runCLI(t, "--config", m.cfgPath, "restore", "docs")
	for _, rel := range []string{"a.txt", "c.txt", "sub"} {
		if err := os.RemoveAll(filepath.Join(m.path("docs"), rel)); err != nil {
			t.Fatal(err)
		}
	}
	if out := runCLI(t, "--config", m.cfgPath, "index", "docs"); !strings.Contains(out, "missing=3") {
		t.Errorf("a deletion made on purpose is not recorded:\n%s", out)
	}
}

// TestUnfinishedRestoreWarns: a restore into the volume's folder that fails or
// is interrupted says to run it again before indexing; a refused one and one
// into another folder say nothing of the kind.
func TestUnfinishedRestoreWarns(t *testing.T) {
	m := newMachine(t, "format = \"mirror\"\n", "docs")
	m.indexAndSync(t, "--init")
	copyOnDest := filepath.Join(m.dest, "docs", "sub", "b.txt")
	writeTestFile(t, copyOnDest, "damaged")
	if err := os.Remove(filepath.Join(m.path("docs"), "sub", "b.txt")); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(m.path("docs"), "a.txt")
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	restore := []string{"--config", m.cfgPath, "restore", "docs"}

	_, failed := runCLIExpectErr(t, append(restore, "--in-place")...)
	_, refused := runCLIExpectErr(t, restore...)
	_, elsewhere := runCLIExpectErr(t, append(restore, "--to", t.TempDir())...)

	if !strings.Contains(failed.Error(), "run it again with --in-place. "+unfinishedRestoreWarning) {
		t.Errorf("a failed restore = %v", failed)
	}
	for name, err := range map[string]error{"refused": refused, "into another folder": elsewhere} {
		if strings.Contains(err.Error(), unfinishedRestoreWarning) {
			t.Errorf("a restore %s warns: %v", name, err)
		}
	}
}

// TestRestoreOfADamagedOnlyCopyEndsTheWaiting: nothing can bring the file back,
// so the folder stops waiting. A later restore still reports it.
func TestRestoreOfADamagedOnlyCopyEndsTheWaiting(t *testing.T) {
	m := newMachine(t, "format = \"mirror\"\n", "docs")
	m.indexAndSync(t, "--init")
	writeTestFile(t, filepath.Join(m.dest, "docs", "sub", "b.txt"), "damaged")
	m.emptyDocs(t, true)
	restore := []string{"--config", m.cfgPath, "restore", "docs", "--in-place"}

	out, failed := runCLIExpectErr(t, restore...)
	indexed := runCLI(t, "--config", m.cfgPath, "index", "docs")
	_, again := runCLIExpectErr(t, restore...)

	wantContains(t, out, "the restore no longer waits for them")
	wantContains(t, indexed, "unchanged=1 missing=0")
	if strings.Contains(failed.Error(), unfinishedRestoreWarning) {
		t.Errorf("after a restore with a damaged file = %v; the folder no longer waits", failed)
	}
	if again == nil {
		t.Error("a later restore leaves the damaged file out without a word")
	}
}

// TestInterruptedRestoreWarns: an interrupt part way says the same.
func TestInterruptedRestoreWarns(t *testing.T) {
	m := newMachine(t, "format = \"mirror\"\n", "docs")
	m.indexAndSync(t, "--init")
	m.emptyDocs(t, true)
	isolateConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := newRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"--config", m.cfgPath, "restore", "docs"})

	err := root.ExecuteContext(cancelOnRestored{ctx, cancel, filepath.Join(m.path("docs"), "a.txt")})

	if err == nil || !strings.Contains(err.Error(), unfinishedRestoreWarning) {
		t.Errorf("an interrupted restore = %v", err)
	}
}

// TestStatusFlagsAForeignMarker: a folder carrying another volume's marker
// reads amber and says whose.
func TestStatusFlagsAForeignMarker(t *testing.T) {
	m := newMachine(t, "format = \"mirror\"\n", "docs", "photos")
	m.indexAndSync(t, "--init")
	marker, err := os.ReadFile(volmark.Path(m.path("photos")))
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, volmark.Path(m.path("docs")), string(marker))

	out, _ := runCLIExpectErr(t, "--config", m.cfgPath, "status", "docs")

	if !strings.Contains(out, "[amber]") || !strings.Contains(out, "index: folder is marked as volume \"photos\"") {
		t.Errorf("status of a foreign folder:\n%s", out)
	}
}

// TestStatusFlagsALostFolder: an indexed volume whose folder is gone, or is
// there without its marker, reads amber.
func TestStatusFlagsALostFolder(t *testing.T) {
	for state, missing := range folderStates {
		t.Run(state, func(t *testing.T) {
			m := newSplitMachine(t, "encrypted")
			healthy := runCLI(t, "--config", m.cfgPath, "status", "docs")
			m.emptyDocs(t, missing)

			out, _ := runCLIExpectErr(t, "--config", m.cfgPath, "status", "docs")

			want := "index: folder has no marker"
			if missing {
				want = "index: folder missing"
			}
			if !strings.Contains(healthy, "[green]") {
				t.Errorf("status before the loss:\n%s", healthy)
			}
			if !strings.Contains(out, "[amber]") || !strings.Contains(out, want) {
				t.Errorf("want amber and %q:\n%s", want, out)
			}
		})
	}
}

// TestRestoreSaysWhyItBroughtNothingBack: a restore of a volume whose every
// file the index records as deleted says so and how to get them back, and one
// that brings files back stays quiet about deletions.
func TestRestoreSaysWhyItBroughtNothingBack(t *testing.T) {
	m := newMachine(t, "format = \"encrypted\"\n", "docs")
	m.indexAndSync(t, "--init")
	restore := []string{"--config", m.cfgPath, "restore", "docs", "--in-place"}
	remove := func(rel string) {
		if err := os.Remove(filepath.Join(m.path("docs"), filepath.FromSlash(rel))); err != nil {
			t.Fatal(err)
		}
	}
	const warning = "nothing to restore: the index records 2 file(s) of volume \"docs\" as deleted"

	remove("a.txt")
	runCLI(t, "--config", m.cfgPath, "index", "docs")
	remove("sub/b.txt")
	if out := runCLI(t, restore...); strings.Contains(out, "deleted") {
		t.Errorf("a restore that brought a file back warns of deletions:\n%s", out)
	}
	remove("sub/b.txt")
	m.indexAndSync(t)
	out := runCLI(t, restore...)
	if !strings.Contains(out, warning) || !strings.Contains(out, "`squirrel restore --whole-computer --from backup`") {
		t.Errorf("restore does not say why it brought nothing back:\n%s", out)
	}

	runCLI(t, "--config", m.cfgPath, "restore", "--whole-computer", "--from", "backup", "--snapshot", oldestSnapshot(t, m, "docs"), "--execute", "--yes")
	m.checkRestored(t, "docs")
}

// oldestSnapshot is the last index snapshot of the volume that `restore --whole-computer` lists.
func oldestSnapshot(t *testing.T, m lostMachine, volume string) string {
	t.Helper()
	plan := runCLI(t, "--config", m.cfgPath, "restore", "--whole-computer", "--from", "backup")
	listed := regexp.MustCompile(`(?m)^[> ] `+volume+`  (index-\S+\.db)`).FindAllStringSubmatch(plan, -1)
	if len(listed) < 2 {
		t.Fatalf("want an older and a newer snapshot:\n%s", plan)
	}
	return listed[len(listed)-1][1]
}
