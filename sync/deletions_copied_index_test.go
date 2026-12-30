package sync

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

const copiedFilm, copiedSong = "films/film.mov", "songs/song.mp3"

// withFilmAndSong is a laptop and a desktop that both have a film and a song, which
// the hub has too.
func withFilmAndSong(t *testing.T) (f *fleet, laptop, desktop *machine) {
	t.Helper()
	f, laptop, desktop = pair(t)
	laptop.write(t, copiedFilm, "a film")
	laptop.write(t, copiedSong, "a song")
	laptop.syncs(t)
	desktop.syncs(t)
	return f, laptop, desktop
}

// TestAnIndexCopiedBackByHandDeletesNoOffloadedFile: the copy was made after the last
// sync and before the offload, so that no run number tells of it. Another offload can
// come before the next sync.
func TestAnIndexCopiedBackByHandDeletesNoOffloadedFile(t *testing.T) {
	for name, then := range map[string]func(t *testing.T, laptop *machine){
		"scan, then sync": func(t *testing.T, laptop *machine) { laptop.index(t) },
		"sync at once":    func(*testing.T, *machine) {},
		"scan, another offload, then sync": func(t *testing.T, laptop *machine) {
			laptop.index(t)
			laptop.frees(t, copiedSong)
		},
		"another offload, then sync": func(t *testing.T, laptop *machine) { laptop.frees(t, copiedSong) },
	} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := withFilmAndSong(t)
			_, copiesBack := laptop.copiesIndex(t)
			laptop.frees(t, copiedFilm)
			copiesBack()
			then(t, laptop)

			for range 3 {
				_, _ = SyncNode(t.Context(), laptop.store, laptop.vol, f.node, Options{})
				laptop.index(t)
			}
			desktop.syncs(t)

			want := map[string]string{"plan.txt": "plan", copiedFilm: "a film", copiedSong: "a song"}
			requireEverywhere(t, want, f.hub, desktop)
			laptop.requireNothing(t, copiedFilm)
		})
	}
}

// TestAnIndexCopiedBackTwiceDeletesNoOffloadedFile: a sync with the first copy forgets.
// Then a second copy of the same time takes its place, for example as that sync failed.
func TestAnIndexCopiedBackTwiceDeletesNoOffloadedFile(t *testing.T) {
	f, laptop, desktop := withFilmAndSong(t)
	_, copiesBack := laptop.copiesIndex(t)
	_, copiesBackAgain := laptop.copiesIndex(t)
	laptop.frees(t, copiedFilm)

	copiesBack()
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		http.Error(w, "connection lost", http.StatusBadGateway)
		return true
	}
	_, _ = SyncNode(t.Context(), laptop.store, laptop.vol, f.node, Options{})
	f.intercept = nil
	copiesBackAgain()
	laptop.index(t)
	laptop.syncs(t)
	desktop.syncs(t)

	want := map[string]string{"plan.txt": "plan", copiedFilm: "a film", copiedSong: "a song"}
	requireEverywhere(t, want, f.hub, desktop)
}

// TestTwoInstallationsOfOneFolder: one offloads the film, which the other one lists.
// Neither deletes it elsewhere, and deletions work again after one sync of each.
func TestTwoInstallationsOfOneFolder(t *testing.T) {
	f, laptop, desktop := withFilmAndSong(t)
	second := &machine{fleet: f, vol: laptop.vol, store: openStoreWithName(t, filepath.Join(t.TempDir(), "second.db"), "second")}
	second.index(t)
	second.syncs(t)
	laptop.frees(t, copiedFilm)

	second.syncs(t)
	laptop.syncs(t)

	requireEverywhere(t, map[string]string{"plan.txt": "plan", copiedFilm: "a film", copiedSong: "a song"}, f.hub)
	laptop.requireNothing(t, copiedFilm)
	if err := os.Remove(laptop.path("plan.txt")); err != nil {
		t.Fatal(err)
	}
	second.syncs(t)
	laptop.syncs(t)
	desktop.syncs(t)
	want := map[string]string{copiedFilm: "a film", copiedSong: "a song"}
	requireEverywhere(t, want, f.hub, desktop)
}

// TestADryRunLeavesTheMarker of an offload that the index doesn't know.
func TestADryRunLeavesTheMarker(t *testing.T) {
	f, laptop, _ := withFilmAndSong(t)
	_, copiesBack := laptop.copiesIndex(t)
	laptop.frees(t, copiedFilm)
	copiesBack()
	laptop.index(t)

	for range 2 {
		rep := laptop.sync(t, Options{DryRun: true})
		if len(rep.Deletions.Sent) != 0 || len(rep.Warnings) == 0 {
			t.Errorf("deletions = %+v, warnings = %q, want none and a warning", rep.Deletions, rep.Warnings)
		}
	}
	requireEverywhere(t, map[string]string{"plan.txt": "plan", copiedFilm: "a film", copiedSong: "a song"}, f.hub)
	if row, err := laptop.store.GetByPath(t.Context(), laptop.volumeID(t), copiedFilm); err != nil || row.Status != store.StatusMissing {
		t.Errorf("the film's row = %+v, %v, want it missing", row, err)
	}
}
