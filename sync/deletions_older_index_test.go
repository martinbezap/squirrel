package sync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// copiesIndex copies the machine's index as it is now. installs puts the copy in
// its place as `squirrel db restore` does, and copiesBack as a person with a file
// manager does.
func (m *machine) copiesIndex(t *testing.T) (installs, copiesBack func()) {
	t.Helper()
	at := filepath.Join(t.TempDir(), filepath.Base(m.store.Path()))
	if err := m.store.Backup(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	open := func(path string) {
		s, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		m.store = s
	}
	installs = func() {
		installed := filepath.Join(t.TempDir(), filepath.Base(at))
		if _, err := store.PrepareSnapshotInstall(t.Context(), at, installed, "test"); err != nil {
			t.Fatal(err)
		}
		open(installed)
	}
	return installs, func() { open(at) }
}

// TestAnOlderIndexDeletesNoOffloadedFile: a copy of the index says that the film is
// here and agreed on. The film is offloaded, and the copy takes the index's place.
// No machine loses the film, whichever comes first, the next scan or the next sync.
func TestAnOlderIndexDeletesNoOffloadedFile(t *testing.T) {
	const film = "films/film.mov"
	cases := map[string]struct {
		syncsAfterTheCopy, byHand bool
	}{
		"installed by db restore, copied after the last sync":  {},
		"installed by db restore, copied before the last sync": {syncsAfterTheCopy: true},
		"copied back by hand, from before the last sync":       {syncsAfterTheCopy: true, byHand: true},
	}
	for name, tc := range cases {
		for order, scansFirst := range map[string]bool{"scan first": true, "sync first": false} {
			t.Run(name+", "+order, func(t *testing.T) {
				f, laptop, desktop := pair(t)
				laptop.write(t, film, "a film")
				laptop.syncs(t)
				desktop.syncs(t)
				installs, copiesBack := laptop.copiesIndex(t)
				if tc.syncsAfterTheCopy {
					laptop.syncs(t)
				}
				if got := laptop.offloads(t, false, film)[film]; got != "offloaded" {
					t.Fatalf("offload = %q", got)
				}
				if tc.byHand {
					copiesBack()
				} else {
					installs()
				}

				if !scansFirst {
					_, _ = SyncNode(t.Context(), laptop.store, laptop.vol, f.node, Options{})
				}
				for range 3 {
					laptop.index(t)
					_, _ = SyncNode(t.Context(), laptop.store, laptop.vol, f.node, Options{})
				}
				desktop.syncs(t)

				want := map[string]string{"plan.txt": "plan", film: "a film"}
				requireEverywhere(t, want, f.hub, desktop)
				if _, err := os.Lstat(laptop.path(film)); !os.IsNotExist(err) {
					t.Errorf("the film on the laptop: %v, want it away", err)
				}
			})
		}
	}
}

func (m *machine) frees(t *testing.T, rel string) {
	t.Helper()
	if got := m.offloads(t, false, rel)[rel]; got != "offloaded" {
		t.Fatalf("offload of %s = %q", rel, got)
	}
}

// TestAnOlderIndexKnowsOnlyTheEarlierVersion: since the copy was made, the plan got a
// second version, which then left the laptop. A deletion that reached the hub stays one.
// Otherwise the hub's version is one that this index never had, and comes back.
func TestAnOlderIndexKnowsOnlyTheEarlierVersion(t *testing.T) {
	const later = "the second version"
	here := map[string]string{"plan.txt": later}
	cases := map[string]struct {
		leaves func(t *testing.T, laptop *machine)
		want   map[string]string
	}{
		"offloaded":           {func(t *testing.T, laptop *machine) { laptop.frees(t, "plan.txt") }, here},
		"deleted, not synced": {func(t *testing.T, laptop *machine) { laptop.remove(t, "plan.txt") }, here},
		"deleted and synced": {func(t *testing.T, laptop *machine) {
			laptop.remove(t, "plan.txt")
			laptop.syncs(t)
		}, map[string]string{}},
	}
	for name, c := range cases {
		for order, scansFirst := range map[string]bool{"scan first": true, "sync first": false} {
			t.Run(name+", "+order, func(t *testing.T) {
				f, laptop, desktop := pair(t)
				installs, _ := laptop.copiesIndex(t)
				laptop.write(t, "plan.txt", later)
				laptop.syncs(t)
				desktop.syncs(t)
				c.leaves(t, laptop)
				installs()

				if !scansFirst {
					_, _ = SyncNode(t.Context(), laptop.store, laptop.vol, f.node, Options{})
				}
				f.settled(t, c.want, laptop, desktop)
			})
		}
	}
}

// TestAnOlderIndexPassesOnNoOldDeletion: the copy still says that the plan is deleted
// and that the archive hasn't heard of it. The plan was put back since.
func TestAnOlderIndexPassesOnNoOldDeletion(t *testing.T) {
	f, laptop, desktop := pair(t)
	archive := newFleetOf(t, "archive")
	onArchive := func() *machine {
		m := *laptop
		m.fleet = archive
		return &m
	}
	onArchive().syncs(t)
	laptop.remove(t, "plan.txt")
	laptop.syncs(t)
	installs, _ := laptop.copiesIndex(t)
	desktop.syncs(t)
	desktop.write(t, "plan.txt", "plan")
	desktop.syncs(t)
	laptop.syncs(t)
	onArchive().syncs(t)
	installs()

	rep, err := SyncNode(t.Context(), laptop.store, laptop.vol, archive.node, Options{})

	if err != nil || len(rep.Deletions.Sent) != 0 {
		t.Errorf("deletions = %+v, %v, want none sent", rep.Deletions, err)
	}
	requireEverywhere(t, map[string]string{"plan.txt": "plan"}, archive.hub, f.hub, laptop)
	f.settled(t, map[string]string{"plan.txt": "plan"}, laptop, desktop)
}

// TestAHubWithAnOlderIndexHearsOfTheDeletionAgain, also where its files went back too.
func TestAHubWithAnOlderIndexHearsOfTheDeletionAgain(t *testing.T) {
	for name, filesToo := range map[string]bool{"the index alone": false, "the index and the files": true} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			laptop.adds(t, "list.txt", "list")
			laptop.syncs(t)
			goesBack := f.hub.backUp(t)
			laptop.remove(t, "plan.txt")
			laptop.syncs(t)
			desktop.syncs(t)
			if filesToo {
				if err := os.RemoveAll(f.hub.path(HistoryDirName)); err != nil {
					t.Fatal(err)
				}
				f.hub.write(t, "plan.txt", "plan")
			}
			goesBack()
			f.serve(t)

			f.settled(t, map[string]string{"list.txt": "list"}, laptop, desktop)

			f.hub.requireInHistory(t, "plan.txt", "plan")
		})
	}
}
