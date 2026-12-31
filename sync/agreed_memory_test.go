package sync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/store"
)

// losesAnswer makes the hub hear the machine's first call below path, and drops
// its answer.
func (f *fleet) losesAnswer(path string) {
	lost := false
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if lost || !strings.HasPrefix(r.URL.Path+"/", path) {
			return false
		}
		lost = true
		f.server.ServeHTTP(httptest.NewRecorder(), r)
		http.Error(w, "connection lost", http.StatusBadGateway)
		return true
	}
}

// TestAnEditTurnedBackAfterALostAnswerStays: the hub stored the edit, and its
// answer got lost. The last check of the sync finds it there.
func TestAnEditTurnedBackAfterALostAnswerStays(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.adds(t, "plan.txt", "plan, wrong edit")
	f.losesAnswer("/v1/sync/content/")
	laptop.sync(t, Options{})
	f.intercept = nil

	laptop.write(t, "plan.txt", "plan")
	laptop.syncs(t)
	desktop.syncs(t)

	requireEverywhere(t, map[string]string{"plan.txt": "plan"}, laptop, f.hub, desktop)
}

// TestAnIndexCopiedDuringAnOffloadDeletesNoFreedFile: the copy was made after the
// first file was freed and before the second. Put back, it lists the second one,
// and shows the offload as running, or as ended by a later command.
func TestAnIndexCopiedDuringAnOffloadDeletesNoFreedFile(t *testing.T) {
	for name, reap := range map[string]bool{"running": false, "aborted": true} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := withFilmAndSong(t)
			vol, s := laptop.volumeID(t), laptop.store
			run, _, err := s.BeginOffloadRunIfClear(t.Context(), vol)
			if err != nil {
				t.Fatal(err)
			}
			if err := deletions.MarkOffload(t.Context(), s, laptop.vol.Path, vol, run); err != nil {
				t.Fatal(err)
			}
			laptop.unlinksAsOffload(t, run, copiedFilm)
			_, copiesBack := laptop.copiesIndex(t)
			laptop.unlinksAsOffload(t, run, copiedSong)
			if err := s.FinishRun(t.Context(), run, store.RunStatusSuccess, "", 2); err != nil {
				t.Fatal(err)
			}
			copiesBack()
			if reap {
				if _, err := laptop.store.AbortDeadRuns(t.Context(), "agent start"); err != nil {
					t.Fatal(err)
				}
			}

			laptop.index(t)
			for range 2 {
				_, _ = SyncNode(context.Background(), laptop.store, laptop.vol, f.node, Options{})
				laptop.index(t)
			}
			desktop.syncs(t)

			want := map[string]string{"plan.txt": "plan", copiedFilm: "a film", copiedSong: "a song"}
			requireEverywhere(t, want, f.hub, desktop)
		})
	}
}

// unlinksAsOffload does what offload run does to one file once it has judged it.
func (m *machine) unlinksAsOffload(t *testing.T, run int64, rel string) {
	t.Helper()
	row, err := m.store.GetByPath(t.Context(), m.volumeID(t), rel)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.store.MarkOffloaded(t.Context(), m.volumeID(t), rel, row.ContentID, run); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(m.path(rel)); err != nil {
		t.Fatal(err)
	}
}
