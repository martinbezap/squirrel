package index

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

func TestAVanishedPathIsAnErrorButNotUnread(t *testing.T) {
	idx := &indexer{ctx: context.Background(), results: make(chan resultItem, 2)}
	idx.results <- resultItem{path: "gone", err: fmt.Errorf("hash: %w", fs.ErrNotExist)}
	idx.results <- resultItem{path: "closed", err: fmt.Errorf("hash: %w", fs.ErrPermission)}
	close(idx.results)

	rep, err := idx.collect()
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if rep.Errors != 2 || !slices.Equal(rep.Unread, []string{"closed"}) {
		t.Fatalf("errors = %d, unread = %q; want 2 errors and only \"closed\" unread", rep.Errors, rep.Unread)
	}
}

func TestPartialRunNamesWhatItCouldNotRead(t *testing.T) {
	skipIfRoot(t)
	ctx := context.Background()
	s := setupStore(t)
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "photos", "old.jpg"), "old")
	writeFile(t, filepath.Join(root, "secret.jpg"), "only copy")
	for _, name := range []string{"photos", "secret.jpg"} {
		path := filepath.Join(root, name)
		if err := os.Chmod(path, 0); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
	}

	rep, err := Index(ctx, s, root, Options{})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	run, err := s.GetRun(ctx, rep.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	want := `couldn't read 2 paths: "photos", "secret.jpg"`
	if run.Status != store.RunStatusPartial || run.Error.String != want {
		t.Fatalf("run = %s %q, want partial %q", run.Status, run.Error.String, want)
	}
}
