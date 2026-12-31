package sync

import (
	"errors"
	"reflect"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

var filmAndSong = map[string]string{"plan.txt": "plan", copiedFilm: "a film", copiedSong: "a song"}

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

// TestAnIndexRunOnAnEmptyFolderSendsNoDeletion: every file was freed, and the older
// index records each as missing, so the index run takes the new disk for the folder.
func TestAnIndexRunOnAnEmptyFolderSendsNoDeletion(t *testing.T) {
	f, laptop, desktop := withFilmAndSong(t)
	_, copiesBack := laptop.copiesIndex(t)
	for rel := range filmAndSong {
		laptop.frees(t, rel)
	}
	copiesBack()
	laptop.index(t)
	laptop.replaceDisk(t)

	for range 2 {
		laptop.syncs(t)
		desktop.syncs(t)
	}

	requireEverywhere(t, filmAndSong, f.hub, desktop)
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
