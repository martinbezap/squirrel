package sync

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/pathselect"
)

// editedBeside is a file labelled as the laptop's edit of plan.txt, which the
// hub has as well.
func (m *machine) editedBeside(t *testing.T) string {
	t.Helper()
	edited := ownName("plan", "laptop")
	m.write(t, edited, "another plan")
	m.syncs(t)
	return edited
}

// replaces puts the edited version at plan.txt, for the hubs of these fleets.
func (m *machine) replaces(t *testing.T, edited string, fleets ...*fleet) (done []Replacement, left int) {
	t.Helper()
	hubs := make([]*config.Node, len(fleets))
	for i, f := range fleets {
		hubs[i] = f.node
	}
	m.index(t)
	done, stayed, err := Replace(context.Background(), m.store, m.vol, hubs, []Replacement{{Original: "plan.txt", Edited: edited}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return done, len(stayed)
}

// chained is a laptop which syncs to a hub that syncs on to a further one, and
// that hub as the sender of its own syncs.
func chained(t *testing.T, middle, end pathselect.Mode) (f, further *fleet, laptop, onward *machine) {
	t.Helper()
	f, laptop, _ = pair(t)
	f.hub.vol.Mode = middle
	further = newFleetOf(t, "further")
	further.hub.vol.Mode = end
	onward = &machine{fleet: further, store: f.hub.store, vol: f.hub.vol}
	return f, further, laptop, onward
}

func TestAReplacementPassesThroughAHub(t *testing.T) {
	modes := map[string]struct{ middle, end pathselect.Mode }{
		"two archives":             {archive, archive},
		"mutable, then an archive": {mutable, archive},
		"an archive, then mutable": {archive, mutable},
	}
	for name, c := range modes {
		t.Run(name, func(t *testing.T) {
			f, further, laptop, onward := chained(t, c.middle, c.end)
			edited := laptop.editedBeside(t)
			onward.syncs(t)

			laptop.replaces(t, edited, f)
			laptop.syncs(t)
			onward.syncs(t)

			want := map[string]string{"plan.txt": "another plan"}
			requireEverywhere(t, want, f.hub, further.hub, laptop)
			further.hub.requireInHistory(t, "plan.txt", "plan")
			onward.syncs(t)
			laptop.syncs(t)
			requireEverywhere(t, want, f.hub, further.hub, laptop)
		})
	}
}

// TestAReplacementWhoseUploadFailsPassesThroughAHub: the hub has moved the
// original away by then, and the file arrives with the next sync.
func TestAReplacementWhoseUploadFailsPassesThroughAHub(t *testing.T) {
	f, further, laptop, onward := chained(t, archive, archive)
	edited := laptop.editedBeside(t)
	onward.syncs(t)
	laptop.replaces(t, edited, f)
	laptop.index(t)
	f.refusing("/v1/sync/content/", http.StatusConflict, false)
	laptop.sync(t, Options{})
	f.intercept = nil

	laptop.syncs(t)
	onward.syncs(t)

	requireEverywhere(t, map[string]string{"plan.txt": "another plan"}, f.hub, further.hub, laptop)
	further.hub.requireInHistory(t, "plan.txt", "plan")
}

// TestAReplacementPassesThroughAHubWithoutTheOriginal, as after a sync which was
// cut once the hub had moved it away.
func TestAReplacementPassesThroughAHubWithoutTheOriginal(t *testing.T) {
	f, further, laptop, onward := chained(t, archive, archive)
	edited := laptop.editedBeside(t)
	onward.syncs(t)
	laptop.replaces(t, edited, f)
	f.hub.remove(t, "plan.txt")
	f.hub.index(t)

	laptop.syncs(t)
	onward.syncs(t)

	requireEverywhere(t, map[string]string{"plan.txt": "another plan"}, f.hub, further.hub, laptop)
}

// TestAReplacementReachesAHubWhichWasAway through the other laptop, which got it
// from the hub that was there.
func TestAReplacementReachesAHubWhichWasAway(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	away := newFleetOf(t, "away")
	away.hub.vol.Mode = archive
	laptopAway, desktopAway := &machine{fleet: away, store: laptop.store, vol: laptop.vol}, &machine{fleet: away, store: desktop.store, vol: desktop.vol}
	edited := laptop.editedBeside(t)
	laptopAway.syncs(t)
	desktop.syncs(t)
	desktopAway.syncs(t)

	laptop.replaces(t, edited, f, away)
	laptop.syncs(t)
	desktop.syncs(t)
	desktopAway.syncs(t)

	want := map[string]string{"plan.txt": "another plan"}
	requireEverywhere(t, want, f.hub, away.hub, laptop, desktop)
	away.hub.requireInHistory(t, "plan.txt", "plan")
	laptopAway.syncs(t)
	requireEverywhere(t, want, f.hub, away.hub, laptop, desktop)
}

// TestAReplacementWhoseMoveFailsLeavesNoRecord: the next edit of the original is
// an edit as any other.
func TestAReplacementWhoseMoveFailsLeavesNoRecord(t *testing.T) {
	f, laptop, _ := archivePair(t)
	edited := laptop.editedBeside(t)
	moves := 0
	beforeRename = func() {
		if moves++; moves == 2 {
			if err := os.Remove(laptop.path(edited)); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { beforeRename = func() {} })

	done, left := laptop.replaces(t, edited, f)

	if len(done) != 0 || left != 1 {
		t.Fatalf("replaced %d and left %d, want the pair left", len(done), left)
	}
	laptop.write(t, "plan.txt", "an ordinary edit")
	laptop.meets(t)
	requireEverywhere(t, map[string]string{"plan.txt": "plan", edited: "another plan", strings.TrimSuffix(edited, ").txt") + ", 2).txt": "an ordinary edit"}, f.hub)
}
