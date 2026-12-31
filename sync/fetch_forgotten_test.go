package sync

import (
	"testing"

	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/store"
)

// killsAnOffload leaves the machine as an offload does which is killed before it
// frees a file. The next sync then forgets what was agreed.
func (m *machine) killsAnOffload(t *testing.T) {
	t.Helper()
	ctx, vol := t.Context(), m.volumeID(t)
	run, _, err := m.store.BeginOffloadRunIfClear(ctx, vol)
	if err != nil {
		t.Fatal(err)
	}
	if err := deletions.MarkOffload(ctx, m.store, m.vol.Path, vol, run); err != nil {
		t.Fatal(err)
	}
	if err := m.store.FinishRun(ctx, run, store.RunStatusAborted, "killed", 0); err != nil {
		t.Fatal(err)
	}
}

// TestAnArchiveBringsAMissingFileBackAfterTheIndexForgot what was agreed about it.
// One deleted with `squirrel delete` and one with a mutable name stay away.
func TestAnArchiveBringsAMissingFileBackAfterTheIndexForgot(t *testing.T) {
	for name, forgets := range map[string]func(t *testing.T, laptop *machine){
		"a killed offload": func(t *testing.T, laptop *machine) { laptop.killsAnOffload(t) },
		"a restore into an empty folder": func(t *testing.T, laptop *machine) {
			laptop.replaceDisk(t)
			if _, err := laptop.restores(t, RestoreOptions{}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, laptop, _ := archivePair(t)
			f.hub.vol.Mode.MutableNames = []string{"*.xmp"}
			for _, rel := range []string{"cat.jpg", "cat.xmp", "dog.jpg"} {
				laptop.write(t, rel, rel)
			}
			laptop.syncs(t)
			laptop.asksToDelete(t, false, "dog.jpg")
			laptop.syncs(t)
			laptop.remove(t, "cat.jpg")
			laptop.remove(t, "cat.xmp")
			laptop.index(t)

			forgets(t, laptop)
			for range 2 {
				laptop.syncs(t)
			}

			laptop.requireFiles(t, map[string]string{"plan.txt": "plan", "cat.jpg": "cat.jpg"})
			requireEverywhere(t, map[string]string{"plan.txt": "plan", "cat.jpg": "cat.jpg", "cat.xmp": "cat.xmp"}, f.hub)
		})
	}
}

// TestAHubGetsALostFileBackAfterItsIndexForgot, from the hub to which it syncs on.
func TestAHubGetsALostFileBackAfterItsIndexForgot(t *testing.T) {
	f, further, laptop, onward := chained(t, mutable, mutable)
	laptop.adds(t, "cat.jpg", "a cat")
	laptop.syncs(t)
	onward.syncs(t)
	f.hub.remove(t, "cat.jpg")
	f.hub.index(t)
	f.hub.killsAnOffload(t)

	onward.syncs(t)

	requireEverywhere(t, map[string]string{"plan.txt": "plan", "cat.jpg": "a cat"}, f.hub, further.hub, laptop)
}
