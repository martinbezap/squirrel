package sync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// after syncs the machine when d more time has passed.
func (m *machine) after(t *testing.T, d time.Duration) Report {
	t.Helper()
	settleNow = func() time.Time { return time.Now().Add(d) }
	defer func() { settleNow = time.Now }()
	return m.sync(t, Options{})
}

// requireGoneAfterItsTime syncs once the files of the history are due, and
// requires that the folder then holds want and no old version.
func (m *machine) requireGoneAfterItsTime(t *testing.T, want map[string]string) {
	t.Helper()
	m.after(t, 2*m.vol.KeepReplacedFor)
	m.requireFiles(t, want)
}

// historyPath is where the run of rep set rel aside.
func historyPath(rep Report, rel string) string {
	return fmt.Sprintf("%s/run-%d/%s", HistoryDirName, rep.RunID, rel)
}

// countingQuestions counts the files the hub is asked about, and requires that it
// reads each of them.
func (f *fleet) countingQuestions(t *testing.T) *int {
	t.Helper()
	asked := 0
	f.intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/sync/held" {
			return false
		}
		body, err := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte(volmark.ProbePrefix)) {
			return false
		}
		var req syncproto.HeldRequest
		if err == nil {
			err = json.Unmarshal(body, &req)
		}
		if err != nil || !req.Read {
			t.Errorf("the hub is asked %q, %v; want it to read", body, err)
		}
		asked += len(req.Files)
		return false
	}
	return &asked
}

// waitingPair is a pair whose laptop keeps old files for keep, after an edit and a
// deletion of the desktop reached it.
func waitingPair(t *testing.T, keep time.Duration) (f *fleet, laptop, desktop *machine, rep Report) {
	t.Helper()
	f, laptop, desktop = pair(t)
	laptop.vol.KeepReplacedFor = keep
	laptop.adds(t, "trips/list.txt", "a list")
	laptop.syncs(t)
	desktop.syncs(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.remove(t, "trips/list.txt")
	desktop.syncs(t)
	return f, laptop, desktop, laptop.syncs(t)
}

func TestAnOldFileWaitsItsTime(t *testing.T) {
	for _, keep := range []time.Duration{24 * time.Hour, 2 * time.Hour} {
		t.Run(keep.String(), func(t *testing.T) {
			f, laptop, _, rep := waitingPair(t, keep)
			waiting := map[string]string{"plan.txt": "an edit",
				historyPath(rep, "plan.txt"): "plan", historyPath(rep, "trips/list.txt"): "a list"}
			laptop.requireFiles(t, waiting)
			if want := "kept in .squirrel-history for at least " + laptop.vol.KeepReplacedText(); rep.Fetch.KeptNote != want || rep.Fetch.KeptBytes != 10 {
				t.Errorf("note = %q, %d bytes; want %q, 10", rep.Fetch.KeptNote, rep.Fetch.KeptBytes, want)
			}
			asked := f.countingQuestions(t)

			laptop.after(t, keep-time.Minute)
			laptop.requireFiles(t, waiting)
			if *asked != 0 {
				t.Errorf("asked about %d files before their time", *asked)
			}

			laptop.after(t, keep)
			laptop.requireFiles(t, map[string]string{"plan.txt": "an edit"})
			laptop.requireNothing(t, HistoryDirName)
			if *asked != 2 {
				t.Errorf("asked about %d files, want 2", *asked)
			}
			laptop.index(t)
			missing, err := laptop.store.CountMissingFilesInVolume(t.Context(), laptop.volumeID(t))
			if err != nil || missing != 0 {
				t.Errorf("%d files count as missing, %v; want none", missing, err)
			}
		})
	}
}

// TestZeroRemovesTheOldFileInTheSameSync, once the hub has read its copy.
func TestZeroRemovesTheOldFileInTheSameSync(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)
	asked := f.countingQuestions(t)

	rep := laptop.syncs(t)

	laptop.requireFiles(t, map[string]string{"plan.txt": "an edit"})
	if *asked != 1 || rep.Fetch.KeptNote != "" {
		t.Errorf("asked about %d files, note %q; want one and no note", *asked, rep.Fetch.KeptNote)
	}
}

func TestTheCopyOfAConflictWaitsItsTime(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.vol.KeepReplacedFor = time.Hour
	desktop.write(t, "plan.txt", "from the desktop")
	desktop.syncs(t)
	laptop.adds(t, "plan.txt", "from the laptop")
	f.refusing("/v1/sync/close", http.StatusBadGateway, false)
	if _, err := SyncNode(t.Context(), laptop.store, laptop.vol, f.node, Options{}); err == nil {
		t.Fatal("the sync went through")
	}
	f.intercept = nil

	rep := laptop.sync(t, Options{})

	own := ownName("plan", "laptop")
	laptop.requireContent(t, historyPath(rep, "plan.txt"), "from the laptop")
	laptop.syncs(t)
	laptop.requireGoneAfterItsTime(t, map[string]string{own: "from the laptop", "plan.txt": "from the desktop"})
}

// TestAProgramWritesIntoAReplacedFile which it keeps open for appending: the line is
// on the hub two syncs later.
func TestAProgramWritesIntoAReplacedFile(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.vol.KeepReplacedFor = 24 * time.Hour
	open := laptop.opens(t, "plan.txt")
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)
	rep := laptop.syncs(t)
	open.appends(t, ", and a late line")

	laptop.after(t, 25*time.Hour)
	laptop.requireContent(t, historyPath(rep, "plan.txt"), "plan, and a late line")
	laptop.index(t)
	laptop.after(t, 0)
	laptop.requireContent(t, historyPath(rep, "plan.txt"), "plan, and a late line")

	back := laptop.after(t, 25*time.Hour)
	own := ownName("plan", "laptop")
	if !slices.Equal(back.Fetch.Returned, []string{own}) {
		t.Fatalf("returned = %q, warnings = %q; want %s", back.Fetch.Returned, back.Warnings, own)
	}
	laptop.syncs(t)
	want := map[string]string{"plan.txt": "an edit", own: "plan, and a late line"}
	f.hub.requireContent(t, own, want[own])
	desktop.syncs(t)
	requireEverywhere(t, want, f.hub, laptop, desktop)
}

// TestALateVersionAfterTheNameTookTheOldContentAgain: nothing says any more what
// the first sync set aside, and the history's own listing does.
func TestALateVersionAfterTheNameTookTheOldContentAgain(t *testing.T) {
	_, laptop, desktop := pair(t)
	laptop.vol.KeepReplacedFor = time.Hour
	open := laptop.opens(t, "plan.txt")
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)
	first := laptop.syncs(t)
	desktop.write(t, "plan.txt", "plan")
	desktop.syncs(t)
	laptop.syncs(t)
	open.appends(t, ", late")
	laptop.index(t)

	back := laptop.after(t, 2*time.Hour)

	if !slices.Equal(back.Fetch.Returned, []string{ownName("plan", "laptop")}) {
		t.Fatalf("returned = %q, warnings = %q", back.Fetch.Returned, back.Warnings)
	}
	laptop.requireContent(t, ownName("plan", "laptop"), "plan, late")
	if _, err := os.Lstat(laptop.path(historyPath(first, "plan.txt"))); err == nil {
		t.Error("the late version is in the history still")
	}
}

// TestAProgramWritesIntoADeletedFile: the file is back at its name, in the folders
// which had gone with it, and every machine gets it again.
func TestAProgramWritesIntoADeletedFile(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.vol.KeepReplacedFor = time.Hour
	laptop.adds(t, "trips/2026/log.txt", "line 1")
	laptop.syncs(t)
	desktop.syncs(t)
	open := laptop.opens(t, "trips/2026/log.txt")
	desktop.remove(t, "trips/2026/log.txt")
	desktop.syncs(t)
	laptop.syncs(t)
	laptop.requireNothing(t, "trips")
	open.appends(t, ", line 2")
	laptop.index(t)

	back := laptop.after(t, 2*time.Hour)

	if !slices.Equal(back.Fetch.Returned, []string{"trips/2026/log.txt"}) {
		t.Fatalf("returned = %q, warnings = %q", back.Fetch.Returned, back.Warnings)
	}
	laptop.syncs(t)
	desktop.syncs(t)
	requireEverywhere(t, map[string]string{"plan.txt": "plan", "trips/2026/log.txt": "line 1, line 2"}, f.hub, laptop, desktop)
}

// TestALateVersionLeavesAnOffloadedPathAlone.
func TestALateVersionLeavesAnOffloadedPathAlone(t *testing.T) {
	_, laptop, desktop := pair(t)
	laptop.vol.KeepReplacedFor = time.Hour
	open := laptop.opens(t, "plan.txt")
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)
	laptop.syncs(t)
	laptop.syncs(t)
	if got := laptop.offloads(t, false, "plan.txt")["plan.txt"]; got != "offloaded" {
		t.Fatalf("offload = %q", got)
	}
	open.appends(t, ", late")
	laptop.index(t)

	back := laptop.after(t, 2*time.Hour)

	if !slices.Equal(back.Fetch.Returned, []string{ownName("plan", "laptop")}) {
		t.Fatalf("returned = %q, warnings = %q", back.Fetch.Returned, back.Warnings)
	}
	row, err := laptop.store.GetByPath(t.Context(), laptop.volumeID(t), "plan.txt")
	if err != nil || row.Status != store.StatusOffloaded {
		t.Errorf("plan.txt = %q, %v; want it offloaded still", row.Status, err)
	}
}

// TestALateVersionWithoutAPlaceStays where a file stands in place of its folder.
func TestALateVersionWithoutAPlaceStays(t *testing.T) {
	_, laptop, _, rep := waitingPair(t, time.Hour)
	late := historyPath(rep, "trips/list.txt")
	laptop.write(t, late, "a list, saved late")
	laptop.adds(t, "trips", "no folder")

	laptop.after(t, 2*time.Hour)
	back := laptop.after(t, 2*time.Hour)

	if len(back.Fetch.Returned) != 0 || !strings.Contains(stays(back), "trips is no folder here") {
		t.Errorf("returned = %q, warnings = %q", back.Fetch.Returned, back.Warnings)
	}
	laptop.requireContent(t, late, "a list, saved late")
}

func TestAMachineThatReceivesSettlesNothing(t *testing.T) {
	f, laptop, _, rep := waitingPair(t, time.Hour)
	laptop.receives(t)
	asked := f.countingQuestions(t)

	laptop.after(t, 100*time.Hour)

	laptop.requireContent(t, historyPath(rep, "plan.txt"), "plan")
	if *asked != 0 {
		t.Errorf("asked about %d files", *asked)
	}
}

// TestWithAnIndexMadeAnew a file that the hub has still goes, and none comes back.
func TestWithAnIndexMadeAnew(t *testing.T) {
	f, laptop, _, rep := waitingPair(t, time.Hour)
	late := historyPath(rep, "trips/list.txt")
	laptop.write(t, late, "a list, saved late")
	anew := &machine{fleet: f, store: openStoreWithName(t, filepath.Join(t.TempDir(), "anew.db"), "anew"), vol: laptop.vol}
	anew.index(t)

	anew.after(t, 0)
	anew.requireContent(t, historyPath(rep, "plan.txt"), "plan")
	back := anew.after(t, 2*time.Hour)

	anew.requireFiles(t, map[string]string{"plan.txt": "an edit", late: "a list, saved late"})
	if len(back.Fetch.Returned) != 0 {
		t.Errorf("returned = %q", back.Fetch.Returned)
	}
}

func TestAnEmptiedHistory(t *testing.T) {
	_, laptop, desktop, _ := waitingPair(t, time.Hour)
	if err := os.RemoveAll(laptop.path(HistoryDirName)); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		rep := laptop.after(t, 2*time.Hour)
		if rep.Status != store.RunStatusSuccess || len(rep.Warnings) != 0 || len(rep.Deletions.Sent) != 0 {
			t.Errorf("sync = %s, warnings %q, deleted %q", rep.Status, rep.Warnings, rep.Deletions.Sent)
		}
		laptop.index(t)
	}
	desktop.syncs(t)
	requireEverywhere(t, map[string]string{"plan.txt": "an edit"}, laptop, desktop)
}

func TestADryRunSettlesNothing(t *testing.T) {
	_, laptop, _, _ := waitingPair(t, time.Hour)
	before := laptop.rows(t)
	settleNow = func() time.Time { return time.Now().Add(2 * time.Hour) }
	defer func() { settleNow = time.Now }()

	laptop.sync(t, Options{DryRun: true})

	if got := laptop.files(t); len(got) != 3 {
		t.Errorf("files = %q, want both old files left", got)
	}
	if after := laptop.rows(t); !slices.Equal(after["files"], before["files"]) {
		t.Errorf("the dry run changed the index")
	}
}

// TestAHubThatStopsAnsweringIsAskedThreeTimes.
func TestAHubThatStopsAnsweringIsAskedThreeTimes(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.vol.KeepReplacedFor = time.Hour
	names := []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt"}
	for _, name := range names {
		laptop.adds(t, name, "first "+name)
	}
	laptop.syncs(t)
	desktop.syncs(t)
	for _, name := range names {
		desktop.write(t, name, "later "+name)
	}
	desktop.syncs(t)
	laptop.syncs(t)
	asked := 0
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/sync/held" {
			return false
		}
		asked++
		http.Error(w, "gone", http.StatusBadGateway)
		return true
	}

	rep := laptop.after(t, 2*time.Hour)

	if asked != maxConsecutiveUploadFailures || !strings.Contains(stays(rep), "3 old file(s)") {
		t.Errorf("asked %d times, warnings %q", asked, rep.Warnings)
	}
}

// TestAWaitingDatabaseInUseStays: a program has opened it where it lies.
func TestAWaitingDatabaseInUseStays(t *testing.T) {
	_, laptop, _, rep := waitingPair(t, time.Hour)
	old := historyPath(rep, "plan.txt")
	laptop.write(t, old+"-wal", "writes the database may lack")

	back := laptop.after(t, 2*time.Hour)

	laptop.requireContent(t, old, "plan")
	if !strings.Contains(stays(back), old+": ") {
		t.Errorf("warnings = %q, want %s", back.Warnings, old)
	}
}

// opened is a file that a program keeps open for appending.
type opened struct{ file *os.File }

func (m *machine) opens(t *testing.T, rel string) opened {
	t.Helper()
	file, err := os.OpenFile(m.path(rel), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return opened{file}
}

// appends writes line and closes the file without an error, as far as the program
// can tell.
func (o opened) appends(t *testing.T, line string) {
	t.Helper()
	if _, err := o.file.WriteString(line); err != nil {
		t.Fatal(err)
	}
	if err := o.file.Close(); err != nil {
		t.Fatal(err)
	}
}

// requireNoProbe requires that no folder made to ask about is left in the machine's.
func (m *machine) requireNoProbe(t *testing.T) {
	t.Helper()
	if left, err := filepath.Glob(m.path(volmark.ProbePrefix + "*")); err != nil || len(left) != 0 {
		t.Errorf("probes left: %q, %v", left, err)
	}
}

// TestALaptopInTheHubsOwnFolderKeepsItsOldFiles: the hub reads the very file
// which the laptop would remove, by the same path or through a link above it.
func TestALaptopInTheHubsOwnFolderKeepsItsOldFiles(t *testing.T) {
	for name, secondPath := range map[string]func(t *testing.T, folder string) string{
		"the path itself": func(_ *testing.T, folder string) string { return folder },
		"through a link above it": func(t *testing.T, folder string) string {
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(filepath.Dir(folder), link); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(link, filepath.Base(folder))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, laptop, _ := pair(t)
			laptop.write(t, "gone.txt", "soon gone")
			laptop.syncs(t)
			f.hub.index(t)
			shared := &machine{fleet: f, store: openStoreWithName(t, filepath.Join(t.TempDir(), "shared.db"), "shared"),
				vol: &config.Volume{Name: "pics", Path: secondPath(t, f.hub.vol.Path), Ignored: f.hub.vol.Ignored}}
			shared.index(t)
			shared.syncs(t)
			laptop.write(t, "plan.txt", "an edit")
			laptop.remove(t, "gone.txt")
			laptop.syncs(t)

			var rep Report
			for range 3 {
				shared.index(t)
				rep = shared.after(t, time.Hour)
			}

			f.hub.requireInHistory(t, "plan.txt", "plan")
			f.hub.requireInHistory(t, "gone.txt", "soon gone")
			if got := stays(rep); !strings.Contains(got, "sees this very folder") {
				t.Errorf("warnings = %q, want why the old files stay", rep.Warnings)
			}
			f.hub.requireNoProbe(t)
		})
	}
}

// insideTheHubs is a machine whose folder lies inside the hub's folder, synced
// once. It keeps old files for a day.
func (f *fleet) insideTheHubs(t *testing.T) *machine {
	t.Helper()
	path := f.hub.path("sub")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	m := &machine{fleet: f, store: openStoreWithName(t, filepath.Join(t.TempDir(), "inside.db"), "inside"),
		vol: &config.Volume{Name: "pics", Path: path, Ignored: f.hub.vol.Ignored, KeepReplacedFor: 24 * time.Hour}}
	m.index(t)
	m.syncs(t)
	return m
}

// loseHistory removes the hub's own history from its disk and indexes the hub.
func (f *fleet) loseHistory(t *testing.T) {
	t.Helper()
	if err := os.RemoveAll(f.hub.path(HistoryDirName)); err != nil {
		t.Fatal(err)
	}
	f.hub.index(t)
}

// TestAnOldFileInsideTheHubsFolderStays when the hub has lost its own copy. The
// hub then lists the machine's history, the very file to remove.
func TestAnOldFileInsideTheHubsFolderStays(t *testing.T) {
	f, laptop, _ := pair(t)
	inside := f.insideTheHubs(t)
	laptop.write(t, "plan.txt", "an edit")
	laptop.syncs(t)
	inside.syncs(t)
	f.hub.index(t)
	f.loseHistory(t)

	rep := inside.after(t, 48*time.Hour)

	inside.requireInHistory(t, "plan.txt", "plan")
	if got := stays(rep); !strings.Contains(got, "doesn't have this version") {
		t.Errorf("warnings = %q, want why the old file stays", rep.Warnings)
	}
}

// TestADeletionCountsNoCopyFromInsideTheHubsFolder, so a machine which still has
// the file keeps it and sends it back.
func TestADeletionCountsNoCopyFromInsideTheHubsFolder(t *testing.T) {
	f, laptop, desktop := pair(t)
	inside := f.insideTheHubs(t)
	laptop.remove(t, "plan.txt")
	laptop.syncs(t)
	inside.syncs(t)
	f.hub.index(t)
	f.loseHistory(t)

	desktop.index(t)
	desktop.sync(t, Options{})

	for _, m := range []*machine{desktop, f.hub} {
		if got := m.visible(t)["plan.txt"]; got != "plan" {
			t.Errorf("%s holds plan.txt = %q, want it kept", m.vol.Path, got)
		}
	}
}

// answeringAboutTheFolder has the hub answer the question about the laptop's
// folder with answer. It reads files as always.
func (f *fleet) answeringAboutTheFolder(answer http.HandlerFunc) {
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/sync/held" {
			return false
		}
		body, err := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if err != nil || !bytes.Contains(body, []byte(volmark.ProbePrefix)) {
			return false
		}
		answer(w, r)
		return true
	}
}

// TestAnOldFileStaysUnlessTheHubSaysThatTheFolderIsNotItsOwn.
func TestAnOldFileStaysUnlessTheHubSaysThatTheFolderIsNotItsOwn(t *testing.T) {
	answers := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
	}
	for name, answer := range map[string]http.HandlerFunc{
		"an error":       func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusBadGateway) },
		"no answer":      answers(`{"answers":[]}`),
		"something else": answers(`{"answers":[{"why":"it is offloading"}]}`),
		"held":           answers(`{"answers":[{"held":true}]}`),
	} {
		t.Run(name, func(t *testing.T) {
			f, laptop, _, rep := waitingPair(t, time.Hour)
			f.answeringAboutTheFolder(answer)

			after := laptop.after(t, 2*time.Hour)

			laptop.requireInHistory(t, "plan.txt", "plan")
			if got := stays(after); !strings.Contains(got, "2 old file(s)") || !strings.Contains(got, "folder") {
				t.Errorf("warnings = %q after %d, want both old files and why they stay", after.Warnings, rep.RunID)
			}
			laptop.requireNoProbe(t)
		})
	}
}

// TestAnOldFileStaysWhereNoProbeCanBeMade, and where the hub answers too late.
func TestAnOldFileStaysWhereNoProbeCanBeMade(t *testing.T) {
	for name, c := range map[string]struct {
		hinder func(t *testing.T, f *fleet, laptop *machine)
		why    string
	}{
		"the folder takes no new one": {func(t *testing.T, _ *fleet, laptop *machine) {
			if err := os.Chmod(laptop.vol.Path, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(laptop.vol.Path, 0o755) })
		}, "permission denied"},
		"the hub is too late": {func(_ *testing.T, f *fleet, _ *machine) {
			f.answeringAboutTheFolder(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		}, "deadline"},
	} {
		t.Run(name, func(t *testing.T) {
			f, laptop, _, rep := waitingPair(t, time.Hour)
			c.hinder(t, f, laptop)
			settleNow = func() time.Time { return time.Now().Add(2 * time.Hour) }
			defer func() { settleNow = time.Now }()
			late := slowReader(t, laptop)

			late.settleWaiting(0)

			laptop.requireInHistory(t, "plan.txt", "plan")
			if got := stays(*late.report); !strings.Contains(got, c.why) {
				t.Errorf("warnings = %q after %d, want %q", late.report.Warnings, rep.RunID, c.why)
			}
		})
	}
}

// TestAnOldFileWhichTheHubLacksIsNamedWithTheWayBack: the command, as a shell
// reads it, puts the version back into the folder, and the next sync sends it.
func TestAnOldFileWhichTheHubLacksIsNamedWithTheWayBack(t *testing.T) {
	const name = "the cat's $HOME photo.jpg"
	for leaves, deleted := range map[string]bool{"a replaced file": false, "a deleted one": true} {
		t.Run(leaves, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			laptop.vol.KeepReplacedFor = time.Hour
			laptop.adds(t, "my album/"+name, "the first one")
			laptop.syncs(t)
			desktop.syncs(t)
			if deleted {
				desktop.remove(t, "my album/"+name)
			} else {
				desktop.write(t, "my album/"+name, "a later one")
			}
			desktop.syncs(t)
			laptop.syncs(t)
			if err := os.RemoveAll(f.hub.path(HistoryDirName)); err != nil {
				t.Fatal(err)
			}
			f.hub.index(t)

			warned := stays(laptop.after(t, 2*time.Hour))

			_, command, found := strings.Cut(warned, "to keep it, run: ")
			command, indexes := strings.CutSuffix(command, " && squirrel index pics")
			if !found || !indexes {
				t.Fatalf("warning = %q, want the command", warned)
			}
			if out, err := exec.Command("sh", "-c", command).CombinedOutput(); err != nil {
				t.Fatalf("%s: %v: %s", command, err, out)
			}
			back := "my album/" + name
			if !deleted {
				back = "my album/" + syncproto.ConflictName(name, "laptop", time.Now(), 1)
			}
			if got := laptop.visible(t)[back]; got != "the first one" {
				t.Errorf("%s holds %q after %s", back, got, command)
			}
			laptop.index(t)
			laptop.syncs(t)
			if got := f.hub.visible(t)[back]; got != "the first one" {
				t.Errorf("the hub's %s holds %q", back, got)
			}
		})
	}
}
