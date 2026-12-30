package sync

import (
	"context"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// asksToDelete picks the named files on the machine and has the hub of its fleet
// delete them.
func (m *machine) asksToDelete(t *testing.T, dryRun bool, paths ...string) (Selected, syncproto.DeleteResponse) {
	t.Helper()
	named, err := SelectToDelete(context.Background(), m.store, m.vol, paths)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	self, err := m.store.GetSelfNode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := AskDelete(context.Background(), m.fleet.node, syncproto.DeleteRequest{
		Volume: "pics", Node: self.Name, Files: named.Files, DryRun: dryRun,
	}, named.Bytes)
	if err != nil {
		t.Fatalf("ask to delete: %v", err)
	}
	return named, resp
}

func requireAnswer(t *testing.T, resp syncproto.DeleteResponse, deleted []string, left map[string]string) {
	t.Helper()
	got := map[string]string{}
	for _, file := range resp.Left {
		got[file.Path] = file.Why
	}
	if !slices.Equal(resp.Deleted, deleted) || !maps.Equal(got, left) {
		t.Errorf("deleted %q and left %q, want %q and %q", resp.Deleted, got, deleted, left)
	}
}

func TestALaptopDeletesAFileAndAFolderThroughTheHub(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	for _, rel := range []string{"cat.jpg", "trip/a.jpg", "trip/b.jpg"} {
		laptop.write(t, rel, rel)
	}
	laptop.syncs(t)
	desktop.syncs(t)
	f.hub.write(t, "trip/hub.jpg", "only the hub has it")
	f.hub.index(t)

	_, resp := laptop.asksToDelete(t, false, "cat.jpg", "trip")
	rep := laptop.syncs(t)
	desktop.syncs(t)

	deleted := []string{"cat.jpg", "trip/a.jpg", "trip/b.jpg"}
	requireAnswer(t, resp, deleted, map[string]string{})
	if !slices.Equal(rep.Fetch.Removed, deleted) {
		t.Errorf("the sync removed %q, want %q", rep.Fetch.Removed, deleted)
	}
	want := map[string]string{"plan.txt": "plan", "trip/hub.jpg": "only the hub has it"}
	requireEverywhere(t, want, f.hub, laptop, desktop)
	f.hub.requireInHistory(t, "trip/a.jpg", "trip/a.jpg")
	f.settled(t, want, laptop, desktop)
}

func TestTheHubLeavesWhatItDoesNotHaveInThisVersion(t *testing.T) {
	f, laptop, _ := archivePair(t)
	laptop.write(t, "cat.jpg", "a cat")
	laptop.syncs(t)
	laptop.write(t, "plan.txt", "another plan")
	laptop.write(t, "new.jpg", "new")
	laptop.index(t)
	laptop.write(t, "cat.jpg", "a dog, not indexed yet")
	before := laptop.files(t)

	named, resp := laptop.asksToDelete(t, false, "cat.jpg", "plan.txt", "new.jpg", "nothing")

	requireAnswer(t, resp, nil, map[string]string{"plan.txt": "it is another version", "new.jpg": notThere})
	if len(named.Left) != 1 || named.Left[0].Path != "cat.jpg" || !slices.Equal(named.Missed, []string{"nothing"}) {
		t.Errorf("left on the laptop %v and missed %q, want cat.jpg left and nothing missed", named.Left, named.Missed)
	}
	laptop.requireFiles(t, before)
	want := map[string]string{"cat.jpg": "a cat", "plan.txt": "plan"}
	if got := f.hub.visible(t); !maps.Equal(got, want) {
		t.Errorf("the hub has %q, want %q", got, want)
	}
}

const notThere = "it has no file with this content at this name: if yours is still there, run `squirrel sync pics`, which sends it, then delete it again"

// TestANewFileAtADeletedNameIsNotDeletedBeforeTheHubHasIt: the hub deleted
// another content there, which counts as done for that content alone.
func TestANewFileAtADeletedNameIsNotDeletedBeforeTheHubHasIt(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	laptop.asksToDelete(t, false, "plan.txt")
	_, again := laptop.asksToDelete(t, false, "plan.txt")
	requireAnswer(t, again, []string{"plan.txt"}, map[string]string{})
	laptop.syncs(t)
	laptop.adds(t, "plan.txt", "a new plan")

	_, resp := laptop.asksToDelete(t, false, "plan.txt")

	requireAnswer(t, resp, nil, map[string]string{"plan.txt": notThere})
	laptop.syncs(t)
	_, resp = laptop.asksToDelete(t, false, "plan.txt")
	requireAnswer(t, resp, []string{"plan.txt"}, map[string]string{})
	laptop.syncs(t)
	f.settled(t, map[string]string{}, laptop, desktop)
}

// TestAFileTheHubCannotMoveCostsThatFileAlone: the hub names it and deletes the
// rest.
func TestAFileTheHubCannotMoveCostsThatFileAlone(t *testing.T) {
	f, laptop, _ := archivePair(t)
	laptop.write(t, "locked/a.jpg", "a")
	laptop.write(t, "z.jpg", "z")
	laptop.syncs(t)
	if err := os.Chmod(f.hub.path("locked"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.hub.path("locked"), 0o755) })

	_, resp := laptop.asksToDelete(t, false, "locked/a.jpg", "z.jpg")

	requireAnswer(t, resp, []string{"z.jpg"}, map[string]string{
		"locked/a.jpg": "it can't be read or moved, or isn't the listed file any more; run `squirrel index` and try again",
	})
	f.hub.requireInHistory(t, "z.jpg", "z")
	if got, want := f.hub.visible(t), map[string]string{"plan.txt": "plan", "locked/a.jpg": "a"}; !maps.Equal(got, want) {
		t.Errorf("the hub has %q, want %q", got, want)
	}
}

// TestALaptopDeletesAVanishedFile, which an archive would bring back.
func TestALaptopDeletesAVanishedFile(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	laptop.remove(t, "plan.txt")
	laptop.index(t)

	_, resp := laptop.asksToDelete(t, false, "plan.txt")
	laptop.syncs(t)
	desktop.syncs(t)

	requireAnswer(t, resp, []string{"plan.txt"}, map[string]string{})
	requireEverywhere(t, map[string]string{}, f.hub, laptop, desktop)
	f.hub.requireInHistory(t, "plan.txt", "plan")
	f.settled(t, map[string]string{}, laptop, desktop)
}

func TestADryRunOfADeletionThroughTheHubChangesNothing(t *testing.T) {
	f, laptop, desktop := archivePair(t)

	_, resp := laptop.asksToDelete(t, true, ".")

	requireAnswer(t, resp, []string{"plan.txt"}, map[string]string{})
	f.settled(t, map[string]string{"plan.txt": "plan"}, laptop, desktop)
}

// TestADeletionReachesTheSecondHubWithItsNextSync, where only the first one could
// be asked.
func TestADeletionReachesTheSecondHubWithItsNextSync(t *testing.T) {
	f, laptop, _ := archivePair(t)
	further := newFleetOf(t, "further")
	further.hub.vol.Mode = archive
	onFurther := *laptop
	onFurther.fleet = further
	onFurther.syncs(t)

	laptop.asksToDelete(t, false, "plan.txt")
	laptop.syncs(t)
	rep := onFurther.syncs(t)

	if !slices.Equal(rep.Deletions.Sent, []string{"plan.txt"}) || len(rep.Fetch.Taken) != 0 {
		t.Errorf("sent %q and took %q, want plan.txt sent", rep.Deletions.Sent, rep.Fetch.Taken)
	}
	requireEverywhere(t, map[string]string{}, f.hub, further.hub, laptop)
	further.hub.requireInHistory(t, "plan.txt", "plan")
}

// TestAHubRefusesToDeleteWithoutTheFoldersMarker, as `squirrel delete` there does.
func TestAHubRefusesToDeleteWithoutTheFoldersMarker(t *testing.T) {
	f, _, _ := archivePair(t)
	if err := os.Remove(f.hub.path(volmark.MarkerName)); err != nil {
		t.Fatal(err)
	}

	_, err := AskDelete(context.Background(), f.node, syncproto.DeleteRequest{Volume: "pics", Node: "laptop"}, 0)

	if err == nil || !strings.Contains(err.Error(), "run `squirrel index pics` on that machine") {
		t.Errorf("error = %v, want a refusal which names the index run", err)
	}
}

// TestAHubRefusesToDeleteInAFolderWithoutAMode, whose sync it would refuse too.
func TestAHubRefusesToDeleteInAFolderWithoutAMode(t *testing.T) {
	f, _, _ := archivePair(t)
	f.hub.vol.Mode.Name = ""

	_, err := AskDelete(context.Background(), f.node, syncproto.DeleteRequest{Volume: "pics", Node: "laptop"}, 0)

	if err == nil || !strings.Contains(err.Error(), "has no mode for pics") {
		t.Errorf("error = %v, want a refusal for the missing mode", err)
	}
	f.hub.requireFiles(t, map[string]string{"plan.txt": "plan"})
}

// TestASecondHubWithALaterVersionKeepsIt, and the laptop gets it back from there.
func TestASecondHubWithALaterVersionKeepsIt(t *testing.T) {
	f, laptop, _ := archivePair(t)
	further := newFleetOf(t, "further")
	further.hub.vol.Mode = archive
	onFurther := *laptop
	onFurther.fleet = further
	onFurther.syncs(t)
	further.hub.write(t, "plan.txt", "a later plan")
	further.hub.index(t)

	laptop.asksToDelete(t, false, "plan.txt")
	laptop.syncs(t)
	onFurther.syncs(t)

	requireEverywhere(t, map[string]string{"plan.txt": "a later plan"}, further.hub, laptop)
	requireEverywhere(t, map[string]string{}, f.hub)
}
