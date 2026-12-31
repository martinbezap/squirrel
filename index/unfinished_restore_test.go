package index

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/volmark"
)

// TestARestoreThatEndsDuringTheWalkCountsNothingAsMissing: it may have brought a
// file after the walk had passed its folder.
func TestARestoreThatEndsDuringTheWalkCountsNothingAsMissing(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	writeFile(t, filepath.Join(root, "b.txt"), "beta")
	opts := Options{Name: "pics"}
	if _, err := Index(ctx, s, root, opts); err != nil {
		t.Fatalf("Index: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := volmark.SetUnfinishedRestore(root, "nas"); err != nil {
		t.Fatal(err)
	}
	opts.OnRunID = func(int64) {
		if err := volmark.SetUnfinishedRestore(root, ""); err != nil {
			t.Error(err)
		}
	}

	rep, err := Index(ctx, s, root, opts)

	if err != nil || rep.Missing != 0 || rep.UnfinishedRestore != "nas" {
		t.Fatalf("Index = missing %d, unfinished from %q, %v; want nothing missing", rep.Missing, rep.UnfinishedRestore, err)
	}
	opts.OnRunID = nil
	if rep, err := Index(ctx, s, root, opts); err != nil || rep.Missing != 1 {
		t.Fatalf("the next Index = %+v, %v; want one missing", rep, err)
	}
}
