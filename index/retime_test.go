package index

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestAFileWrittenAfterTheWalkIsReadAgain: a write between the walk and the end
// of the hash leaves a recorded time that the disk no longer has, so a shallow
// index reads the file again.
func TestAFileWrittenAfterTheWalkIsReadAgain(t *testing.T) {
	ctx := context.Background()
	s := setupStore(t)
	root := t.TempDir()
	path := filepath.Join(root, "a.txt")
	if err := os.WriteFile(path, []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	setTime := func(after time.Duration) {
		at := time.Now().Add(after)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	walk := func() workItem {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return workItem{relPath: "a.txt", absPath: path, sizeBytes: info.Size(), mtimeNs: info.ModTime().UnixNano()}
	}
	writtenDuringTheHash := func(want changeKind) {
		t.Helper()
		in, err := newIndexer(ctx, s, root, Options{Name: "pics"})
		if err != nil {
			t.Fatal(err)
		}
		defer in.unlock()
		walked := walk()
		setTime(2 * time.Hour)
		got := in.process(walked, make([]byte, 16))
		if got.kind != want || got.row.MtimeNs != walked.mtimeNs {
			t.Errorf("kind %d at %d, want kind %d at the walk's time %d", got.kind, got.row.MtimeNs, want, walked.mtimeNs)
		}
		if metadataMatches(got.row, walk()) {
			t.Error("the recorded time matches the disk, so a shallow index trusts it")
		}
	}

	writtenDuringTheHash(kindAdded)
	if _, err := Index(ctx, s, root, Options{Name: "pics"}); err != nil {
		t.Fatal(err)
	}
	setTime(time.Hour)
	writtenDuringTheHash(kindRetimed)
}
