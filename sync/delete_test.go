package sync

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// delete runs Delete on the machine against the hub of its fleet.
func (m *machine) delete(t *testing.T, opts Options, paths ...string) (DeleteResult, error) {
	t.Helper()
	pair := Pair{Volume: m.vol, Node: m.fleet.node}
	return Delete(context.Background(), m.store, []Pair{pair}, paths, opts)
}

func (m *machine) deletes(t *testing.T, paths ...string) DeleteResult {
	t.Helper()
	res, err := m.delete(t, Options{}, paths...)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	return res
}

func requireDeleted(t *testing.T, res DeleteResult, want ...string) {
	t.Helper()
	if !slices.Equal(res.Deleted, want) || len(res.Left) != 0 {
		t.Errorf("deleted %q and left %v, want %q deleted", res.Deleted, res.Left, want)
	}
}

func requireLeft(t *testing.T, res DeleteResult, rel, why string) {
	t.Helper()
	for _, left := range res.Left {
		if left.Object == rel && strings.Contains(left.Message, why) {
			return
		}
	}
	t.Errorf("left %v, want %s because %q", res.Left, rel, why)
}

func TestDeleteOnALaptopDeletesAFileAndAFolderEverywhere(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	for _, rel := range []string{"cat.jpg", "trip/a.jpg", "trip/b.jpg"} {
		laptop.write(t, rel, rel)
	}
	laptop.syncs(t)
	desktop.syncs(t)
	f.hub.write(t, "trip/hub.jpg", "only the hub has it")
	f.hub.index(t)

	res := laptop.deletes(t, "cat.jpg", "trip")
	desktop.syncs(t)

	requireDeleted(t, res, "cat.jpg", "trip/a.jpg", "trip/b.jpg")
	want := map[string]string{"plan.txt": "plan", "trip/hub.jpg": "only the hub has it"}
	requireEverywhere(t, want, f.hub, laptop, desktop)
	f.hub.requireInHistory(t, "trip/a.jpg", "trip/a.jpg")
	f.settled(t, want, laptop, desktop)
}

func TestDeleteOnALaptopLeavesWhatTheHubDoesNotHaveInThisVersion(t *testing.T) {
	f, laptop, _ := archivePair(t)
	laptop.write(t, "cat.jpg", "a cat")
	laptop.syncs(t)
	laptop.write(t, "plan.txt", "another plan")
	laptop.write(t, "new.jpg", "new")
	laptop.index(t)
	laptop.write(t, "cat.jpg", "a dog, not indexed yet")
	before := laptop.files(t)

	res := laptop.deletes(t, "cat.jpg", "plan.txt", "new.jpg", "nothing")

	if len(res.Deleted) != 0 || !slices.Equal(res.Missed, []string{"nothing"}) {
		t.Errorf("deleted %q and missed %q, want nothing deleted", res.Deleted, res.Missed)
	}
	requireLeft(t, res, "cat.jpg", "not the listed one")
	requireLeft(t, res, "plan.txt", "had changed since")
	requireLeft(t, res, "new.jpg", "never been synced")
	laptop.requireFiles(t, before)
	if got := f.hub.files(t)["cat.jpg"]; got != "a cat" {
		t.Errorf("the hub has %q at cat.jpg, want it unchanged", got)
	}
}

// TestDeleteOnALaptopDeletesAVanishedFile, which an archive would bring back.
func TestDeleteOnALaptopDeletesAVanishedFile(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	laptop.remove(t, "plan.txt")
	laptop.index(t)

	res := laptop.deletes(t, "plan.txt")
	desktop.syncs(t)

	requireDeleted(t, res, "plan.txt")
	requireEverywhere(t, map[string]string{}, f.hub, laptop, desktop)
	f.hub.requireInHistory(t, "plan.txt", "plan")
	f.settled(t, map[string]string{}, laptop, desktop)
}

func TestDeleteOnALaptopNeedsNoConfirmationForManyFiles(t *testing.T) {
	f, laptop, desktop := pair(t)
	for i := range 30 {
		rel := fmt.Sprintf("trip/%02d.jpg", i)
		laptop.write(t, rel, rel)
	}
	laptop.syncs(t)
	for i := range 30 {
		laptop.remove(t, fmt.Sprintf("trip/%02d.jpg", i))
	}
	laptop.index(t)

	res := laptop.deletes(t, "trip")
	desktop.syncs(t)

	if len(res.Deleted) != 30 || len(res.Left) != 0 {
		t.Errorf("deleted %d and left %v, want 30 deleted", len(res.Deleted), res.Left)
	}
	requireEverywhere(t, map[string]string{"plan.txt": "plan"}, f.hub, laptop, desktop)
}

func TestDeleteOnALaptopChangesNothingWithoutTheHub(t *testing.T) {
	f, laptop, _ := archivePair(t)
	f.refusing("/v1/", http.StatusServiceUnavailable, false)

	res, err := laptop.delete(t, Options{}, "plan.txt")

	if err == nil || len(res.Deleted)+len(res.Left) != 0 {
		t.Errorf("deleted %q and left %v with error %v, want an error alone", res.Deleted, res.Left, err)
	}
	f.intercept = nil
	laptop.syncs(t)
	requireEverywhere(t, map[string]string{"plan.txt": "plan"}, f.hub, laptop)
}

// TestADeleteCutBetweenItsSyncsEndsWithTheNextSync.
func TestADeleteCutBetweenItsSyncsEndsWithTheNextSync(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	closed := false
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if closed {
			http.Error(w, "cut", http.StatusServiceUnavailable)
			return true
		}
		closed = r.URL.Path == "/v1/sync/close"
		return false
	}

	res, err := laptop.delete(t, Options{}, "plan.txt")

	if err == nil {
		t.Error("the second sync was cut and there is no error")
	}
	requireLeft(t, res, "plan.txt", "the next sync removes it")
	laptop.requireFiles(t, map[string]string{"plan.txt": "plan"})
	if got := res.Syncs[0].Status; got != "partial" {
		t.Errorf("the sync which left the hub without the file ended %q, want partial", got)
	}
	f.intercept = nil
	laptop.syncs(t)
	desktop.syncs(t)
	requireEverywhere(t, map[string]string{}, f.hub, laptop, desktop)
}

func TestADryRunOfDeleteOnALaptopChangesNothing(t *testing.T) {
	f, laptop, desktop := archivePair(t)

	res, err := laptop.delete(t, Options{DryRun: true}, ".")

	if err != nil {
		t.Fatal(err)
	}
	requireDeleted(t, res, "plan.txt")
	f.settled(t, map[string]string{"plan.txt": "plan"}, laptop, desktop)
}
