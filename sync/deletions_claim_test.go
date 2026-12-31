package sync

import (
	"errors"
	"os"
	"reflect"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

var filmAndSong = map[string]string{"plan.txt": "plan", copiedFilm: "a film", copiedSong: "a song"}
var withHere = map[string]string{"plan.txt": "plan", copiedFilm: "a film", copiedSong: "a song", "here.txt": "still here"}

// loadsAnOlderIndex frees the film and puts back a copy of the index from before,
// which then records the film as missing.
func (m *machine) loadsAnOlderIndex(t *testing.T) {
	t.Helper()
	_, copiesBack := m.copiesIndex(t)
	m.frees(t, copiedFilm)
	copiesBack()
	m.index(t)
}

// TestARestoreIntoAnEmptyFolderSendsNoDeletion: the restore writes a new marker,
// which names no offload, over an index that records a freed film as missing.
func TestARestoreIntoAnEmptyFolderSendsNoDeletion(t *testing.T) {
	f, laptop, desktop := withFilmAndSong(t)
	laptop.loadsAnOlderIndex(t)
	laptop.replaceDisk(t)

	if _, err := laptop.restores(t, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		laptop.syncs(t)
		desktop.syncs(t)
	}

	requireEverywhere(t, filmAndSong, f.hub, desktop)
	laptop.requireNothing(t, copiedFilm)
}

// TestAnIndexRunWithANewMarkerSendsNoDeletion: every file was freed, and an older
// index lists each as present or missing. The folder moves to a new disk without its
// marker, which named the offload.
func TestAnIndexRunWithANewMarkerSendsNoDeletion(t *testing.T) {
	for name, moves := range map[string]func(t *testing.T, laptop *machine, copiesBack func()){
		"indexed, then an empty disk": func(t *testing.T, laptop *machine, copiesBack func()) {
			laptop.frees(t, "here.txt")
			copiesBack()
			laptop.index(t)
			laptop.replaceDisk(t)
		},
		"copied without the marker": func(t *testing.T, laptop *machine, copiesBack func()) {
			copiesBack()
			laptop.losesMarker(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := withFilmAndSong(t)
			laptop.adds(t, "here.txt", "still here")
			laptop.syncs(t)
			_, copiesBack := laptop.copiesIndex(t)
			for rel := range filmAndSong {
				laptop.frees(t, rel)
			}
			moves(t, laptop, copiesBack)

			for range 2 {
				laptop.syncs(t)
				desktop.syncs(t)
			}

			requireEverywhere(t, withHere, f.hub, desktop)
		})
	}
}

// TestAHubOnANewDiskStillPassesADeletionOn to a machine that was away meanwhile,
// although its folder came there without the marker.
func TestAHubOnANewDiskStillPassesADeletionOn(t *testing.T) {
	f, laptop, desktop := withFilmAndSong(t)
	laptop.remove(t, copiedFilm)
	laptop.syncs(t)
	f.hub.losesMarker(t)
	f.hub.index(t)

	desktop.syncs(t)
	laptop.syncs(t)

	requireEverywhere(t, map[string]string{"plan.txt": "plan", copiedSong: "a song"}, laptop, f.hub, desktop)
}

func (m *machine) losesMarker(t *testing.T) {
	t.Helper()
	if err := os.Remove(m.path(volmark.MarkerName)); err != nil {
		t.Fatal(err)
	}
}

// TestASyncLeavesTheMarkerToWhoeverHoldsTheFolder, as a restore does which is
// about to note that the folder waits for it.
func TestASyncLeavesTheMarkerToWhoeverHoldsTheFolder(t *testing.T) {
	f, laptop, desktop := withFilmAndSong(t)
	laptop.loadsAnOlderIndex(t)
	lock, err := laptop.store.LockOffload(laptop.volumeID(t))
	if err != nil {
		t.Fatal(err)
	}
	marker := func() volmark.Marker {
		m, err := volmark.Read(laptop.vol.Path)
		if err != nil {
			t.Fatal(err)
		}
		return *m
	}
	before := marker()

	if rep := laptop.sync(t, Options{}); len(rep.Deletions.Sent) > 0 {
		t.Errorf("sent the deletions %v", rep.Deletions.Sent)
	}

	if after := marker(); !reflect.DeepEqual(before, after) {
		t.Errorf("marker = %+v, want it as it was: %+v", after, before)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	laptop.syncs(t)
	if after := marker(); reflect.DeepEqual(before, after) {
		t.Errorf("marker = %+v, want the sync that forgot named in it", after)
	}
	desktop.syncs(t)
	requireEverywhere(t, filmAndSong, f.hub, desktop)
}

func TestClaimingFoldersLeavesAHeldFolderAlone(t *testing.T) {
	_, laptop, _ := withFilmAndSong(t)
	lock, err := laptop.store.LockOffload(laptop.volumeID(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()

	err = ClaimRestoreFolders(t.Context(), laptop.store, []*config.Volume{laptop.vol}, "hub")

	if !errors.Is(err, store.ErrOffloadRunning) {
		t.Errorf("claim = %v, want %v", err, store.ErrOffloadRunning)
	}
	if from, err := volmark.UnfinishedRestore(laptop.vol.Path); err != nil || from != "" {
		t.Errorf("the folder waits for %q (%v)", from, err)
	}
}
