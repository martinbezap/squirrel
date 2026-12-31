package sync

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
