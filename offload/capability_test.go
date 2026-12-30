package offload

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// TestCheckTargetsDeclaredSkipsNilAndAbsent: a nil value in the dests map
// (a partially-constructed map) is treated like an absent key, a node that the
// per-file gate judges, never a preflight nil-dereference crash.
func TestCheckTargetsDeclaredSkipsNilAndAbsent(t *testing.T) {
	dests := map[string]*config.Destination{"backup": nil}
	if err := checkTargetsDeclared([]string{"backup", "missing"}, dests, holdsAll("backup", "missing")); err != nil {
		t.Fatalf("checkTargetsDeclared with nil/absent entries = %v, want nil (skipped)", err)
	}
}

// TestOffloadDeclaredTargetPendingStillWalks: a declared destination whose
// durability evidence is not yet recorded is walked: the offload reports each
// file OutcomeNotDurable.
func TestOffloadDeclaredTargetPendingStillWalks(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	s := setupStore(t)
	indexVolume(t, s, root)
	v := testVolume(t, s)

	dests := map[string]*config.Destination{
		"t1": {Name: "t1", Type: "sftp", Format: config.FormatEncrypted},
	}
	rep, err := Offload(context.Background(), s, root, Options{
		Name: volName, Paths: []string{"."}, Require: []string{"t1"}, RequireDests: dests, Looks: asRecorded("t1"),
	})
	if err != nil {
		t.Fatalf("Offload: %v (a capable-but-pending target must walk, not fail fast)", err)
	}
	if rep.Offloaded != 0 || rep.NotDurable != 1 || rep.Errors != 0 {
		t.Fatalf("report = %+v, want one not-durable result", rep)
	}
	res := oneResult(t, rep, "a.txt", OutcomeNotDurable)
	oneFailure(t, res, "t1", FailureNotPushed)
	if rep.RunID == 0 {
		t.Fatal("RunID = 0, want a real offload run (the walk happened)")
	}
	mustExist(t, filepath.Join(root, "a.txt"))
	if row := rowAt(t, s, v.ID, "a.txt"); row.Status != store.StatusPresent {
		t.Fatalf("status = %q, want present", row.Status)
	}
}
