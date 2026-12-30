package index

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
)

// TestIgnoredNamesLeaveTheIndex: entries from before go without counting as
// missing, what was agreed about them is forgotten, an offloaded one and what
// Squirrel's history lists stay, and a name taken off the list is new again.
func TestIgnoredNamesLeaveTheIndex(t *testing.T) {
	ctx := context.Background()
	s, root := setupStore(t), t.TempDir()
	const gone, freed, kept = "a/.DS_Store", "b/.DS_Store", ".squirrel-history/run-1/a/.DS_Store"
	for _, rel := range []string{gone, freed, kept, "a/.DS_Store.txt", "c/.DS_Store/photo"} {
		writeFile(t, filepath.Join(root, rel), rel)
	}
	scan := func(ignored ...string) Report {
		t.Helper()
		rep, err := Index(ctx, s, root, Options{Name: "pics", Ignored: pathselect.Names(ignored)})
		if err != nil || rep.Errors != 0 {
			t.Fatalf("index: %v, %v", err, rep.ErrorList)
		}
		return rep
	}
	first := scan()
	vol, err := s.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatal(err)
	}
	row, err := s.GetByPath(ctx, vol.ID, freed)
	if err != nil {
		t.Fatal(err)
	}
	offloading, _, err := s.BeginOffloadRunIfClear(ctx, vol.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkOffloaded(ctx, vol.ID, freed, row.ContentID, offloading); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, offloading, store.RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, freed)); err != nil {
		t.Fatal(err)
	}
	node, err := s.CreateNode(ctx, "hub", "peer://hub")
	if err != nil {
		t.Fatal(err)
	}
	peer := store.Peer{NodeID: node.ID, VolumeID: vol.ID}
	agreed := []store.AgreedFile{{Path: gone, Blake3: row.Blake3}, {Path: "a/.DS_Store.txt", Blake3: row.Blake3}}
	if err := s.Agree(ctx, peer, agreed); err != nil {
		t.Fatal(err)
	}

	if rep := scan(".DS_Store"); first.Added != 5 || rep.Missing != 0 || rep.Added != 0 || rep.Unchanged != 3 {
		t.Errorf("first = %+v, then %+v", first, rep)
	}
	status := func(rel string) string {
		row, err := s.GetByPath(ctx, vol.ID, rel)
		if store.IsNotFound(err) {
			return "none"
		}
		if err != nil {
			t.Fatal(err)
		}
		return row.Status
	}
	want := map[string]string{gone: "none", freed: store.StatusOffloaded, kept: store.StatusPresent,
		"a/.DS_Store.txt": store.StatusPresent, "c/.DS_Store/photo": store.StatusPresent}
	for rel, is := range want {
		if got := status(rel); got != is {
			t.Errorf("%s = %s, want %s", rel, got, is)
		}
	}
	if history, err := s.ListHistoryByPath(ctx, vol.ID, gone); err != nil || len(history) != 1 {
		t.Errorf("history of %s = %+v, %v, want its content still recorded", gone, history, err)
	}
	for path, has := range map[string]bool{gone: false, "a/.DS_Store.txt": true} {
		if a, err := s.GetAgreed(ctx, peer, path); err != nil || (a.Blake3 != nil) != has {
			t.Errorf("agreement about %s = %+v, %v, want one: %v", path, a, err, has)
		}
	}

	if rep := scan(); rep.Added != 1 || status(gone) != store.StatusPresent {
		t.Errorf("with the name off the list = %+v, %s is %s", rep, gone, status(gone))
	}
}

// TestAnIgnoredNameWhichVanishesFromAHubIsNoLoss: it was listed before the name
// was ignored, and the alarm names the other file alone.
func TestAnIgnoredNameWhichVanishesFromAHubIsNoLoss(t *testing.T) {
	ctx := context.Background()
	s, root := setupStore(t), t.TempDir()
	for _, rel := range []string{"a/.DS_Store", "a/photo"} {
		writeFile(t, filepath.Join(root, rel), rel)
	}
	if _, err := Index(ctx, s, root, Options{Name: "pics"}); err != nil {
		t.Fatal(err)
	}
	vol, err := s.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := s.GetOrCreatePeerNode(ctx, "laptop", "peer://laptop", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginPeerSyncRun(ctx, vol.ID, peer.ID, 1, "laptop"); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"a/.DS_Store", "a/photo"} {
		if err := os.Remove(filepath.Join(root, rel)); err != nil {
			t.Fatal(err)
		}
	}

	rep, err := Index(ctx, s, root, Options{Name: "pics", Ignored: pathselect.Names{".DS_Store"}})

	if err != nil || rep.Missing != 1 || len(rep.Lost) != 1 || rep.Lost[0] != "a/photo" {
		t.Fatalf("index = %+v, %v, want a/photo alone lost", rep, err)
	}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	alarm, err := s.GetDestinationAlarm(ctx, self.Name)
	if want := "gone from this disk without `squirrel delete`: \"pics/a/photo\""; err != nil || alarm.Detail != want {
		t.Errorf("alarm = %q, %v, want %q", alarm.Detail, err, want)
	}
}
