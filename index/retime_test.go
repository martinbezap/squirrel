package index

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestANewTimeIsTakenOnlyWhereTheFileHeldStill: the time read after hashing is
// recorded only when the walk saw the same size and time, so that it never
// describes bytes other than the hashed ones.
func TestANewTimeIsTakenOnlyWhereTheFileHeldStill(t *testing.T) {
	ctx := context.Background()
	s := setupStore(t)
	root := t.TempDir()
	path := filepath.Join(root, "a.txt")
	if err := os.WriteFile(path, []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Index(ctx, s, root, Options{Name: "pics"}); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	in, err := newIndexer(ctx, s, root, Options{Name: "pics"})
	if err != nil {
		t.Fatal(err)
	}
	indexed := in.preloaded["a.txt"].MtimeNs

	moved := workItem{relPath: "a.txt", absPath: path, sizeBytes: 5, mtimeNs: indexed}
	if got := in.process(moved, make([]byte, 16)); got.row.MtimeNs != indexed {
		t.Errorf("a file that changed since the walk got the time %d, want the indexed %d", got.row.MtimeNs, indexed)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	still := workItem{relPath: "a.txt", absPath: path, sizeBytes: 5, mtimeNs: info.ModTime().UnixNano()}
	if got := in.process(still, make([]byte, 16)); got.row.MtimeNs != still.mtimeNs {
		t.Errorf("a file that held still got the time %d, want %d", got.row.MtimeNs, still.mtimeNs)
	}
}
