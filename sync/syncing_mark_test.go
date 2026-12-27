package sync

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// TestRunPairMarksThatASyncWorks: the mark is held once the push has its run,
// and let go of when RunPair returns.
func TestRunPairMarksThatASyncWorks(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)

	idleDuringThePush := true
	rep, err := RunPair(context.Background(), f.store, nil, f.pair, Options{OnRunID: func(int64) {
		idleDuringThePush = f.store.NoSyncWorks()
	}})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("push = %q, %v", rep.Status, err)
	}
	if idleDuringThePush || !f.store.NoSyncWorks() {
		t.Errorf("no sync works: during the push %v, after it %v; want false and true", idleDuringThePush, f.store.NoSyncWorks())
	}
}

func TestRunPairSyncsWhereTheMarkCantBeTaken(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	database, err := filepath.EvalSymlinks(f.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(database+".syncing.lock", 0o755); err != nil {
		t.Fatal(err)
	}
	if rep := f.mustPush(t); rep.Status != store.RunStatusSuccess {
		t.Errorf("push = %q, want success", rep.Status)
	}
}
