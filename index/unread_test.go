package index

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"
)

func TestAVanishedPathIsAnErrorButNotUnread(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "listed"), "on a share")
	idx := &indexer{ctx: context.Background(), absRoot: root, results: make(chan resultItem, 4)}
	idx.results <- resultItem{path: "gone-folder/gone", err: fmt.Errorf("hash: %w", fs.ErrNotExist)}
	idx.results <- resultItem{path: "listed", err: fmt.Errorf("hash: %w", fs.ErrNotExist)}
	idx.results <- resultItem{path: "gone", err: fmt.Errorf("hash: %w", fs.ErrNotExist)}
	idx.results <- resultItem{path: "closed", err: fmt.Errorf("hash: %w", fs.ErrPermission)}
	close(idx.results)

	rep, err := idx.collect()
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if rep.Errors != 4 || !slices.Equal(rep.Unread, []string{"listed", "closed"}) {
		t.Fatalf("errors = %d, unread = %q; want 4 errors, and \"listed\" and \"closed\" unread", rep.Errors, rep.Unread)
	}
}
