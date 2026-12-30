package sync

import (
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
)

// deletedWith is a hub that deleted plan.txt for the laptop, before the desktop heard
// of it, and at is the copy in the hub's history. Both laptops have a new file each.
func deletedWith(t *testing.T) (f *fleet, laptop, desktop *machine, at string) {
	t.Helper()
	f, laptop, desktop = pair(t)
	laptop.remove(t, "plan.txt")
	laptop.adds(t, "trips/a.txt", "from the laptop")
	laptop.syncs(t)
	desktop.adds(t, "trips/b.txt", "from the desktop")
	return f, laptop, desktop, f.replacedOnHub(t)
}

// keepsDeletedFile syncs, and requires that the machine keeps plan.txt, says why, and
// has everything else done. The sync is partial, as the hub lacks a file of the machine.
func (m *machine) keepsDeletedFile(t *testing.T, why string) {
	t.Helper()
	rep := m.sync(t, Options{})
	if rep.Status != store.RunStatusPartial || len(rep.Fetch.Removed)+len(rep.Deletions.Outdated)+len(rep.Fetch.Failed) != 0 {
		t.Errorf("the sync ended %s, fetch = %+v, deletions = %+v", rep.Status, rep.Fetch, rep.Deletions)
	}
	note, ends := rep.WhyPartial(), "Run `squirrel index pics` on hub"
	if stay := rep.Deletions.Staying; len(stay) != 1 || stay[0].Object != "plan.txt" || !strings.Contains(note, why) || !strings.Contains(note, ends) {
		t.Errorf("staying = %+v, note %q, want plan.txt: %s. %s", stay, note, why, ends)
	}
	m.requireFiles(t, map[string]string{"plan.txt": "plan", "trips/a.txt": "from the laptop", "trips/b.txt": "from the desktop"})
}

// TestADeletedFileStaysWhereTheHubsCopyIsDamaged, and comes back everywhere once a full
// scan on the hub finds the damage. Deleted once more, it goes, and the hub has it good.
func TestADeletedFileStaysWhereTheHubsCopyIsDamaged(t *testing.T) {
	f, laptop, desktop, at := deletedWith(t)
	f.hub.damage(t, at)

	for range 2 {
		desktop.keepsDeletedFile(t, "hub doesn't have this version: "+at+": the file is damaged")
	}
	laptop.syncs(t)
	laptop.requireNothing(t, "plan.txt")

	f.hub.index(t)
	desktop.syncs(t)
	laptop.syncs(t)
	for _, m := range []*machine{f.hub, laptop, desktop} {
		m.requireContent(t, "plan.txt", "plan")
	}
	f.hub.requireContent(t, at, "####")

	laptop.remove(t, "plan.txt")
	laptop.syncs(t)
	desktop.syncs(t)
	for _, m := range []*machine{f.hub, laptop, desktop} {
		m.requireNothing(t, "plan.txt")
	}
	f.hub.requireInHistory(t, "plan.txt", "plan")
}

// TestASyncProtectsNoFileWhoseCopyIsDamaged: the desktop got plan.txt and has not pushed
// it since, so no record but that of this sync could say that the hub has it.
func TestASyncProtectsNoFileWhoseCopyIsDamaged(t *testing.T) {
	f, _, desktop, at := deletedWith(t)
	f.hub.damage(t, at)
	pushed := func() int64 {
		push, err := offload.LoadLastPush(t.Context(), desktop.store, desktop.volumeID(t), "hub", store.PushKindFor(false))
		if err != nil {
			t.Fatal(err)
		}
		return push.Run
	}
	before := pushed()

	desktop.sync(t, Options{})

	if after := pushed(); after != before {
		t.Errorf("the last successful push moved from run %d to %d", before, after)
	}
	vol := *desktop.vol
	vol.SyncTo = []string{"hub"}
	rep, err := status.Build(t.Context(), desktop.store, &config.Config{
		Volumes: map[string]*config.Volume{"pics": &vol}, Nodes: map[string]*config.Node{"hub": f.node}})
	if err != nil {
		t.Fatal(err)
	}
	if got := rep.Volumes[0].Offload; got.OffloadableFiles != 0 || got.RefusedFiles["hub"] != got.PresentFiles {
		t.Errorf("status = %+v, want each file refused on hub", got)
	}
	if got := desktop.offloads(t, false, "plan.txt")["plan.txt"]; !strings.HasPrefix(got, "kept") {
		t.Errorf("offload = %q", got)
	}
	freed, err := offload.Offload(t.Context(), desktop.store, desktop.vol.Path, offload.Options{Name: "pics", Paths: []string{"plan.txt"},
		Require: []string{"hub"}, Machines: map[string]offload.AskHeld{"hub": HeldAsker(f.node)}, TrustLastSync: func([]offload.Unlooked) {}})
	if err != nil || freed.Offloaded != 0 {
		t.Errorf("offload on the word of the last sync = %+v, %v", freed, err)
	}
	desktop.requireContent(t, "plan.txt", "plan")
}

// TestADeletedFileStaysWhileTheHubCantReadItsCopy, also after a scan there, and goes
// once the hub can.
func TestADeletedFileStaysWhileTheHubCantReadItsCopy(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	f, _, desktop, at := deletedWith(t)
	if err := os.Chmod(f.hub.path(at), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.hub.path(at), 0o644) })

	why := "hub doesn't have this version: " + at + ": it can't read the file"
	desktop.keepsDeletedFile(t, why)
	_, _ = index.Index(t.Context(), f.hub.store, f.hub.vol.Path, index.Options{Name: "pics"})
	desktop.keepsDeletedFile(t, why)

	if err := os.Chmod(f.hub.path(at), 0o644); err != nil {
		t.Fatal(err)
	}
	desktop.syncs(t)
	desktop.requireNothing(t, "plan.txt")
	f.hub.requireContent(t, at, "plan")
}

// TestOneDamagedCopyHoldsNoOtherDeletionUp: the other files go in the same sync.
func TestOneDamagedCopyHoldsNoOtherDeletionUp(t *testing.T) {
	f, laptop, desktop := pair(t)
	for i := range 3 {
		laptop.write(t, fmt.Sprintf("trips/%d.txt", i), fmt.Sprint("trip ", i))
	}
	laptop.syncs(t)
	desktop.syncs(t)
	for i := range 3 {
		laptop.remove(t, fmt.Sprintf("trips/%d.txt", i))
	}
	rep := laptop.syncs(t)
	f.hub.damage(t, fmt.Sprintf("%s/run-%d/trips/1.txt", HistoryDirName, f.hub.latestRun(t)))
	if len(rep.Deletions.Sent) != 3 {
		t.Fatalf("deletions = %+v", rep.Deletions)
	}

	got := desktop.sync(t, Options{})

	if want := []string{"trips/0.txt", "trips/2.txt"}; !slices.Equal(got.Fetch.Removed, want) || len(got.Deletions.Staying) != 1 {
		t.Errorf("removed = %q, staying = %+v, want %q and the other one", got.Fetch.Removed, got.Deletions.Staying, want)
	}
	desktop.requireFiles(t, map[string]string{"plan.txt": "plan", "trips/1.txt": "trip 1"})
}

// TestASilentHubIsNotAskedForEachDeletedFile: each question can take ten minutes.
func TestASilentHubIsNotAskedForEachDeletedFile(t *testing.T) {
	f, laptop, desktop := pair(t)
	files := map[string]string{"plan.txt": "plan"}
	for i := range maxConsecutiveUploadFailures + 2 {
		files[fmt.Sprintf("trips/%d.txt", i)] = fmt.Sprint("trip ", i)
		laptop.write(t, fmt.Sprintf("trips/%d.txt", i), fmt.Sprint("trip ", i))
	}
	laptop.syncs(t)
	desktop.syncs(t)
	for rel := range files {
		if rel != "plan.txt" {
			laptop.remove(t, rel)
		}
	}
	laptop.syncs(t)
	asked := 0
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/sync/held" {
			return false
		}
		asked++
		http.Error(w, "no answer", http.StatusBadGateway)
		return true
	}

	rep := desktop.sync(t, Options{})

	if asked != maxConsecutiveUploadFailures || len(rep.Deletions.Staying) != asked || rep.Status != store.RunStatusPartial {
		t.Errorf("asked %d times, staying = %+v, the sync ended %s", asked, rep.Deletions.Staying, rep.Status)
	}
	desktop.requireFiles(t, files)
	f.intercept = nil
	desktop.syncs(t)
	desktop.requireFiles(t, map[string]string{"plan.txt": "plan"})
}
