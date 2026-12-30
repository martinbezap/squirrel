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
		"copied back by hand, from after the last sync":        {byHand: true},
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
