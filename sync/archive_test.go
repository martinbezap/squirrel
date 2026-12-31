package sync

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/sqlitefiles/sqlitefilestest"
	"github.com/mbertschler/squirrel/store"
)

// archivePair is pair with a hub whose folder is an archive.
func archivePair(t *testing.T) (*fleet, *machine, *machine) {
	t.Helper()
	f, laptop, desktop := pair(t)
	f.hub.vol.Mode = archive
	return f, laptop, desktop
}

func TestAnArchiveBringsAVanishedFileBack(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	want := map[string]string{"plan.txt": "plan"}
	for i := range 30 {
		rel := fmt.Sprintf("trip/%02d.jpg", i)
		laptop.write(t, rel, rel)
		want[rel] = rel
	}
	laptop.syncs(t)
	desktop.syncs(t)
	for rel := range want {
		laptop.remove(t, rel)
	}

	rep := laptop.syncs(t)

	if len(rep.Fetch.Taken) != len(want) || len(rep.Deletions.Sent)+len(rep.Deletions.Waiting) != 0 {
		t.Errorf("took %d files, sent %q and %q waiting; want %d taken", len(rep.Fetch.Taken), rep.Deletions.Sent, rep.Deletions.Waiting, len(want))
	}
	laptop.requireFiles(t, want)
	f.settled(t, want, laptop, desktop)
}

func TestARenameInAnArchiveLosesTheOldNameEverywhere(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	laptop.write(t, "cat.jpg", "a cat")
	laptop.syncs(t)
	desktop.syncs(t)
	if err := os.Rename(laptop.path("cat.jpg"), laptop.path("kitten.jpg")); err != nil {
		t.Fatal(err)
	}

	if rep := laptop.syncs(t); !slices.Equal(rep.Deletions.Sent, []string{"cat.jpg"}) || len(rep.Fetch.Taken) != 0 {
		t.Errorf("sent %q and took %q, want cat.jpg sent", rep.Deletions.Sent, rep.Fetch.Taken)
	}
	desktop.syncs(t)

	requireEverywhere(t, map[string]string{"kitten.jpg": "a cat", "plan.txt": "plan"}, f.hub, laptop, desktop)
}

// TestAMutableNameInAnArchiveIsDeletedEverywhere, beside a file which comes back.
func TestAMutableNameInAnArchiveIsDeletedEverywhere(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	f.hub.vol.Mode.MutableNames = []string{"*.xmp"}
	laptop.write(t, "cat.xmp", "rating 3")
	laptop.syncs(t)
	desktop.syncs(t)
	laptop.remove(t, "cat.xmp")
	laptop.remove(t, "plan.txt")

	laptop.syncs(t)
	desktop.syncs(t)

	requireEverywhere(t, map[string]string{"plan.txt": "plan"}, f.hub, laptop, desktop)
}

// TestAMutableFolderInAnArchiveIsEditedAndDeletedEverywhere, beside a file of the
// same name outside it which stays.
func TestAMutableFolderInAnArchiveIsEditedAndDeletedEverywhere(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	f.hub.vol.Mode.MutableNames = []string{"previews/", "*.lrdata/"}
	for _, rel := range []string{"trip/Previews/cat.jpg", "catalog.lrdata/a/b.bin", "trip/cat.jpg"} {
		laptop.write(t, rel, "first")
	}
	laptop.syncs(t)
	desktop.syncs(t)
	laptop.write(t, "trip/Previews/cat.jpg", "edited")
	laptop.remove(t, "catalog.lrdata/a/b.bin")
	laptop.remove(t, "trip/cat.jpg")

	laptop.syncs(t)
	desktop.syncs(t)

	f.settled(t, map[string]string{"plan.txt": "plan", "trip/Previews/cat.jpg": "edited", "trip/cat.jpg": "first"}, laptop, desktop)
}

func TestAFileWhichMovesIntoOrOutOfAMutableFolderLosesItsOldNameEverywhere(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	f.hub.vol.Mode.MutableNames = []string{"previews/"}
	laptop.write(t, "previews/dog.jpg", "a dog")
	laptop.write(t, "cat.jpg", "a cat")
	laptop.syncs(t)
	desktop.syncs(t)
	for from, to := range map[string]string{"cat.jpg": "previews/cat.jpg", "previews/dog.jpg": "dog.jpg"} {
		if err := os.Rename(laptop.path(from), laptop.path(to)); err != nil {
			t.Fatal(err)
		}
	}

	laptop.syncs(t)
	desktop.syncs(t)

	requireEverywhere(t, map[string]string{"plan.txt": "plan", "previews/cat.jpg": "a cat", "dog.jpg": "a dog"}, f.hub, laptop, desktop)
}

func TestAConflictCopyInAMutableFolderIsDeletedEverywhere(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	f.hub.vol.Mode.MutableNames = []string{"previews/"}
	laptop.write(t, "previews/plan.txt", "first")
	laptop.syncs(t)
	desktop.syncs(t)
	laptop.write(t, "previews/plan.txt", "from the laptop")
	desktop.write(t, "previews/plan.txt", "from the desktop")
	laptop.syncs(t)
	desktop.meets(t)
	laptop.syncs(t)
	copied := "previews/" + ownName("plan", "desktop")
	laptop.requireFiles(t, map[string]string{"plan.txt": "plan", "previews/plan.txt": "from the laptop", copied: "from the desktop"})

	laptop.remove(t, copied)
	laptop.syncs(t)
	desktop.syncs(t)

	f.settled(t, map[string]string{"plan.txt": "plan", "previews/plan.txt": "from the laptop"}, laptop, desktop)
}

// TestADeletionOnTheHubPassesThroughALaptopToASecondArchive.
func TestADeletionOnTheHubPassesThroughALaptopToASecondArchive(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	further := newFleetOf(t, "further")
	further.hub.vol.Mode = archive
	onFurther := *laptop
	onFurther.fleet = further
	onFurther.syncs(t)
	if _, err := agent.Delete(context.Background(), f.hub.store, f.hub.vol, agent.DeleteOptions{Paths: []string{"plan.txt"}, Operator: "test"}); err != nil {
		t.Fatal(err)
	}

	laptop.syncs(t)
	onFurther.syncs(t)

	requireEverywhere(t, map[string]string{}, f.hub, further.hub, laptop)
	further.hub.requireInHistory(t, "plan.txt", "plan")
	f.settled(t, map[string]string{}, laptop, desktop)
}

// TestAnIndexRunInAnArchiveMovesNoFile, on a laptop or on the hub.
func TestAnIndexRunInAnArchiveMovesNoFile(t *testing.T) {
	f, laptop, _ := archivePair(t)
	laptop.write(t, "cat.jpg", "a cat")
	laptop.syncs(t)
	for name, m := range map[string]*machine{"laptop": laptop, "hub": f.hub} {
		m.index(t)
		m.write(t, "plan.txt", "another plan")
		m.remove(t, "cat.jpg")
		before := m.files(t)

		m.index(t)

		if got := m.files(t); !maps.Equal(got, before) {
			t.Errorf("%s: the index run left %q, want %q", name, got, before)
		}
		for rel, status := range map[string]string{"cat.jpg": "missing", "plan.txt": "present"} {
			row, err := m.store.GetByPath(context.Background(), m.volumeID(t), rel)
			if err != nil || row.Status != status {
				t.Errorf("%s: %s is %q (%v), want %q", name, rel, row.Status, err, status)
			}
		}
	}
}

// TestAnEditInAnArchiveIsKeptBesideTheOriginal, which has its name again when the
// sync ends.
func TestAnEditInAnArchiveIsKeptBesideTheOriginal(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	laptop.write(t, "plan.txt", "from the laptop")
	desktop.write(t, "plan.txt", "from the desktop")

	rep := laptop.meets(t)

	if want := (NodeConflict{Path: "plan.txt", KeptAs: ownName("plan", "laptop"), Renamed: true, Archived: true}); rep.NodeConflicts[0] != want {
		t.Errorf("conflict = %+v, want %+v", rep.NodeConflicts[0], want)
	}
	laptop.requireFiles(t, map[string]string{"plan.txt": "plan", ownName("plan", "laptop"): "from the laptop"})
	desktop.meets(t)
	want := map[string]string{"plan.txt": "plan", ownName("plan", "laptop"): "from the laptop", ownName("plan", "desktop"): "from the desktop"}
	f.settled(t, want, laptop, desktop)
}

func TestAMutableNameInAnArchiveIsEditedEverywhere(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	f.hub.vol.Mode.MutableNames = []string{"*.txt"}
	laptop.write(t, "plan.txt", "another plan")

	laptop.syncs(t)

	f.settled(t, map[string]string{"plan.txt": "another plan"}, laptop, desktop)
}

func TestACutAfterTheRenameBringsTheOriginalWithTheNextSync(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	laptop.write(t, "plan.txt", "another plan")
	f.during("/v1/sync/close", func() { f.refusing("/v1/sync/files", http.StatusInternalServerError, false) })

	rep := laptop.meets(t)

	if len(rep.Fetch.Failed) != 1 {
		t.Errorf("failed = %v, want the fetch", rep.Fetch.Failed)
	}
	laptop.requireFiles(t, map[string]string{ownName("plan", "laptop"): "another plan"})
	f.intercept = nil
	f.settled(t, map[string]string{"plan.txt": "plan", ownName("plan", "laptop"): "another plan"}, laptop, desktop)
}

// replaceOnTheHub deletes plan.txt on purpose and puts a new version at its name.
func (f *fleet) replaceOnTheHub(t *testing.T, body string) {
	t.Helper()
	if _, err := agent.Delete(context.Background(), f.hub.store, f.hub.vol, agent.DeleteOptions{Paths: []string{"plan.txt"}, Operator: "test"}); err != nil {
		t.Fatal(err)
	}
	f.hub.adds(t, "plan.txt", body)
}

func TestAnArchivedFileIsReplacedOnceTheHubHasItInItsHistory(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	f.replaceOnTheHub(t, "a new plan")

	if rep := desktop.syncs(t); !slices.Equal(rep.Fetch.Replaced, []string{"plan.txt"}) {
		t.Errorf("replaced %q, want plan.txt", rep.Fetch.Replaced)
	}

	f.settled(t, map[string]string{"plan.txt": "a new plan"}, laptop, desktop)
}

// TestAnArchivedFileStaysWhereTheHubDoesNotAnswerThatItHasIt: it can't be asked,
// or its copy is gone from its disk. A machine which receives syncs asks too.
// Once the hub has indexed that, the file is kept beside the later version.
func TestAnArchivedFileStaysWhereTheHubDoesNotAnswerThatItHasIt(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	f.replaceOnTheHub(t, "a new plan")
	f.refusing("/v1/sync/held", http.StatusInternalServerError, false)
	desktop.index(t)

	if rep := desktop.sync(t, Options{}); len(rep.Fetch.Failed) != 1 || len(rep.Fetch.Replaced) != 0 {
		t.Errorf("failed %v and replaced %q, want the question to fail", rep.Fetch.Failed, rep.Fetch.Replaced)
	}
	desktop.requireFiles(t, map[string]string{"plan.txt": "plan"})

	f.intercept = nil
	if err := os.Remove(f.hub.path(f.replacedOnHub(t))); err != nil {
		t.Fatal(err)
	}
	rep := desktop.sync(t, Options{})

	const advice = ". Run `squirrel index pics` on hub, so that it sees what its disk has"
	if len(rep.Fetch.Left) != 1 || !strings.HasPrefix(rep.Fetch.Left[0].Message, "the file here stays: hub doesn't have this version: ") ||
		!strings.HasSuffix(rep.Fetch.Left[0].Message, advice) {
		t.Errorf("left %v, want the file here to stay", rep.Fetch.Left)
	}
	desktop.requireFiles(t, map[string]string{"plan.txt": "plan"})
	f.hub.index(t)
	desktop.meets(t)
	f.settled(t, map[string]string{"plan.txt": "a new plan", ownName("plan", "desktop"): "plan"}, laptop, desktop)
}

// changed is what an index run of the machine would name.
func (m *machine) changed(t *testing.T) deletions.Changes {
	t.Helper()
	changes, err := deletions.Changed(context.Background(), m.store, m.vol.Path, m.volumeID(t), m.vol.Ignored)
	if err != nil {
		t.Fatal(err)
	}
	return changes
}

func requireChanges(t *testing.T, m *machine, want deletions.Changes) {
	t.Helper()
	if got := m.changed(t); !reflect.DeepEqual(got, want) {
		t.Errorf("changed = %+v, want %+v", got, want)
	}
}

// TestAnArchiveNamesWhatTheNextSyncBringsBack: the edited, missing and renamed
// files which the hub agreed on, and after that sync none.
func TestAnArchiveNamesWhatTheNextSyncBringsBack(t *testing.T) {
	f, laptop, _ := archivePair(t)
	f.hub.vol.Mode.MutableNames = []string{"*.xmp"}
	for _, rel := range []string{"cat.jpg", "bird.jpg", "fish.jpg", "cat.xmp", "freed.jpg", "cat.db"} {
		laptop.write(t, rel, rel)
	}
	laptop.write(t, "cat.db-journal", "\x00")
	laptop.syncs(t)
	laptop.offloads(t, false, "freed.jpg")
	laptop.write(t, "cat.jpg", "another cat")
	laptop.write(t, "cat.xmp", "rating 4")
	laptop.write(t, "new.jpg", "never agreed")
	laptop.write(t, ".DS_Store", "ignored")
	laptop.remove(t, "bird.jpg")
	laptop.remove(t, "cat.db-journal")
	if err := os.Rename(laptop.path("fish.jpg"), laptop.path("shark.jpg")); err != nil {
		t.Fatal(err)
	}

	laptop.index(t)

	requireChanges(t, laptop, deletions.Changes{Edited: []string{"cat.jpg"}, Missing: []string{"bird.jpg"},
		Renamed: []deletions.Rename{{From: "fish.jpg", To: "shark.jpg"}}, Heard: true})
	requireChanges(t, f.hub, deletions.Changes{})
	row, err := laptop.store.GetByPath(context.Background(), laptop.volumeID(t), "bird.jpg")
	if err != nil || row.Status != store.StatusMissing {
		t.Errorf("bird.jpg is %q (%v), want missing", row.Status, err)
	}
	laptop.sync(t, Options{})
	laptop.index(t)
	requireChanges(t, laptop, deletions.Changes{Heard: true})
	laptop.requireNothing(t, "cat.db-journal")
}

// TestARenamedFileIsNamedWithThePathListedLast, the first by name among those. A
// file under a mutable name isn't named.
func TestARenamedFileIsNamedWithThePathListedLast(t *testing.T) {
	f, laptop, _ := archivePair(t)
	f.hub.vol.Mode.MutableNames = []string{"*.xmp"}
	for rel, body := range map[string]string{"cat.jpg": "a cat", "0.jpg": "a cat", "cat.xmp": "rating 3"} {
		laptop.write(t, rel, body)
	}
	laptop.syncs(t)
	for from, to := range map[string]string{"cat.jpg": "b.jpg", "cat.xmp": "dog.xmp"} {
		if err := os.Rename(laptop.path(from), laptop.path(to)); err != nil {
			t.Fatal(err)
		}
	}
	laptop.write(t, "a.jpg", "a cat")
	named := func(to string) {
		t.Helper()
		laptop.index(t)
		requireChanges(t, laptop, deletions.Changes{Renamed: []deletions.Rename{{From: "cat.jpg", To: to}}, Heard: true})
	}

	named("a.jpg")
	laptop.write(t, "trip/cat.jpg", "a cat")
	named("trip/cat.jpg")

	rep := laptop.syncs(t)

	if slices.Sort(rep.Deletions.Sent); !slices.Equal(rep.Deletions.Sent, []string{"cat.jpg", "cat.xmp"}) {
		t.Errorf("sent %q, want the two old names", rep.Deletions.Sent)
	}
	requireChanges(t, laptop, deletions.Changes{Heard: true})
}

// TestACopyInAHistoryBelowTheTopCountsForNoVanishedFile.
func TestACopyInAHistoryBelowTheTopCountsForNoVanishedFile(t *testing.T) {
	_, laptop, _ := archivePair(t)
	laptop.syncs(t)
	if err := os.MkdirAll(laptop.path("trip/.squirrel-history"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(laptop.path("plan.txt"), laptop.path("trip/.squirrel-history/plan.txt")); err != nil {
		t.Fatal(err)
	}

	laptop.index(t)

	requireChanges(t, laptop, deletions.Changes{Missing: []string{"plan.txt"}, Heard: true})
}

// TestAMachineWhichHasNotHeardTheModeNamesEveryChange, of a mutable folder too.
func TestAMachineWhichHasNotHeardTheModeNamesEveryChange(t *testing.T) {
	_, laptop, _ := pair(t)
	laptop.write(t, "plan.txt", "another plan")
	laptop.index(t)
	requireChanges(t, laptop, deletions.Changes{Heard: true})

	db, err := sql.Open("sqlite", laptop.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`DELETE FROM peer_modes`); err != nil {
		t.Fatal(err)
	}

	requireChanges(t, laptop, deletions.Changes{Edited: []string{"plan.txt"}})
}

// TestAnEditedDatabaseInAnArchiveWaitsForItsProgram and is then sent once.
func TestAnEditedDatabaseInAnArchiveWaitsForItsProgram(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	sqlitefilestest.Make(t, laptop.path("cat.db"), "wal", "first")
	laptop.syncs(t)
	desktop.syncs(t)
	program := sqlitefilestest.Open(t, laptop.path("cat.db"))
	for _, row := range []string{"second", "third"} {
		program.Run("insert into r values('"+row+"')", "pragma wal_checkpoint(truncate)")
		laptop.index(t)
		requireChanges(t, laptop, deletions.Changes{Heard: true})

		rep := laptop.sync(t, Options{})

		if rep.Status != store.RunStatusPartial || len(rep.NodeConflicts) != 0 ||
			len(rep.Transfer.FailedFiles) != 1 || !strings.Contains(rep.Transfer.FailedFiles[0].Message, "a program has it open") {
			t.Fatalf("sync = %s, conflicts %+v, failed %+v", rep.Status, rep.NodeConflicts, rep.Transfer.FailedFiles)
		}
		requireRows(t, f.hub.path("cat.db"), "first")
	}
	program.Close()

	laptop.meets(t)
	laptop.syncs(t)
	desktop.syncs(t)

	for _, m := range []*machine{f.hub, laptop, desktop} {
		requireRows(t, m.path("cat.db"), "first")
		requireRows(t, m.path(conflictCopy("laptop")), "first", "second", "third")
	}
}

func TestACopyOfACopyInAnArchiveIsNamedAfterTheOriginal(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	first := ownName("plan", "laptop")
	want := map[string]string{"plan.txt": "plan", first: "edited once"}
	laptop.write(t, "plan.txt", "edited once")
	laptop.meets(t)
	laptop.write(t, first, "edited twice")

	rep := laptop.meets(t)

	second := strings.TrimSuffix(first, ").txt") + ", 2).txt"
	if got := rep.NodeConflicts[0].KeptAs; got != second {
		t.Errorf("kept as %q, want %q", got, second)
	}
	want[second] = "edited twice"
	f.settled(t, want, laptop, desktop)
}
