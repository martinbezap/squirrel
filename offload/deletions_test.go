package offload

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// TestWhatPeersAgreedOnProvesNothing: the gate answers the same with and without
// agreements and deletions in the index.
func TestWhatPeersAgreedOnProvesNothing(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "covered.txt"), "covered")
	s := setupStore(t)
	idx := indexVolume(t, s, root)
	v := testVolume(t, s)
	seedVector(t, s, v.ID, "hub", selfNode(t, s).ID, idx.RunID)
	writeFile(t, filepath.Join(root, "later.txt"), "later")
	indexVolume(t, s, root)
	requireGate := func() {
		t.Helper()
		rep, err := Offload(t.Context(), s, root, Options{
			Name: volName, Paths: []string{"."}, Require: []string{"hub"}, Machines: holdsAll("hub"), DryRun: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		oneResult(t, rep, "covered.txt", OutcomeOffloaded)
		oneResult(t, rep, "later.txt", OutcomeNotDurable)
	}
	requireGate()

	hub, err := s.GetOrCreateOriginNode(t.Context(), "hub")
	if err != nil {
		t.Fatal(err)
	}
	peer := store.Peer{NodeID: hub.ID, VolumeID: v.ID}
	covered := store.AgreedFile{Path: "covered.txt", Blake3: rowAt(t, s, v.ID, "covered.txt").Blake3}
	later := store.AgreedFile{Path: "later.txt", Blake3: rowAt(t, s, v.ID, "later.txt").Blake3}
	if err := s.Agree(t.Context(), peer, []store.AgreedFile{later}); err != nil {
		t.Fatal(err)
	}
	if err := s.AgreeDeleted(t.Context(), peer, []store.AgreedFile{covered}); err != nil {
		t.Fatal(err)
	}
	requireGate()
}

// TestOffloadStopsWithoutItsMark: a copy of the index from before the run couldn't be
// told from the index.
func TestOffloadStopsWithoutItsMark(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "sub", "a.txt")
	writeFile(t, file, "alpha")
	s := setupStore(t)
	idx := indexVolume(t, s, root)
	v := testVolume(t, s)
	seedVector(t, s, v.ID, "hub", selfNode(t, s).ID, idx.RunID)
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })

	rep, err := Offload(t.Context(), s, root, Options{
		Name: volName, Paths: []string{"."}, Require: []string{"hub"}, Machines: holdsAll("hub"),
	})

	if err == nil || rep.Offloaded != 0 {
		t.Errorf("offload = %+v, %v, want it to stop", rep, err)
	}
	mustExist(t, file)
}
