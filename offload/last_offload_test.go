package offload

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/volmark"
)

// readyToFree is an indexed folder with one file that hub is proven to have.
func readyToFree(t *testing.T) (root, file string, offloads func() (Report, error)) {
	t.Helper()
	root = t.TempDir()
	file = filepath.Join(root, "sub", "a.txt")
	writeFile(t, file, "alpha")
	s := setupStore(t)
	idx := indexVolume(t, s, root)
	seedVector(t, s, testVolume(t, s).ID, "hub", selfNode(t, s).ID, idx.RunID)
	return root, file, func() (Report, error) {
		return Offload(t.Context(), s, root, Options{
			Name: volName, Paths: []string{"."}, Require: []string{"hub"}, Machines: holdsAll("hub"),
		})
	}
}

func TestOffloadNamesItsRunInTheMarker(t *testing.T) {
	root, file, offloads := readyToFree(t)
	before, err := volmark.Read(root)
	if err != nil || before.LastOffload != nil {
		t.Fatalf("marker = %+v, %v, want one without an offload", before, err)
	}

	rep, err := offloads()

	if err != nil || rep.Offloaded != 1 {
		t.Fatalf("offload = %+v, %v", rep, err)
	}
	mustBeGone(t, file)
	after, err := volmark.Read(root)
	if err != nil || len(after.LastOffload) != 1 || after.LastOffload[0].ID != rep.RunID || after.Volume != before.Volume || after.CreatedAt != before.CreatedAt {
		t.Errorf("marker = %+v, %v, want %+v with run %d", after, err, before, rep.RunID)
	}
}

// TestAnOffloadThatFreesNothingLeavesTheMarker as it was.
func TestAnOffloadThatFreesNothingLeavesTheMarker(t *testing.T) {
	root, file, offloads := readyToFree(t)
	writeFile(t, file, "edited since")

	rep, err := offloads()

	if err != nil || rep.Offloaded != 0 {
		t.Fatalf("offload = %+v, %v", rep, err)
	}
	if after, err := volmark.Read(root); err != nil || after.LastOffload != nil {
		t.Errorf("marker = %+v, %v, want no offload in it", after, err)
	}
}

// TestOffloadRefusesWithoutItsMark, before it frees anything.
func TestOffloadRefusesWithoutItsMark(t *testing.T) {
	root, file, offloads := readyToFree(t)
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })

	rep, err := offloads()

	if err == nil || rep.Offloaded != 0 {
		t.Errorf("offload = %+v, %v, want it to refuse", rep, err)
	}
	mustExist(t, file)
}
