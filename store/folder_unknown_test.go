package store

import (
	"context"
	"encoding/hex"
	"testing"
)

// unknownTree is a volume with files in nested and sibling folders.
type unknownTree struct {
	s          *Store
	vol, runID int64
}

var unknownTreeFiles = []string{"top.txt", "a/one.txt", "a/b/two.txt", "a/b/three.txt", "c/four.txt"}

func newUnknownTree(t *testing.T) unknownTree {
	t.Helper()
	s := openTestStore(t)
	tree := unknownTree{s: s, vol: makeVolume(t, s, "/v")}
	tree.runID = makeRun(t, s, tree.vol)
	for i, path := range unknownTreeFiles {
		tree.upsert(t, path, byte(i+1))
	}
	return tree
}

func (tree unknownTree) upsert(t *testing.T, path string, content byte) {
	t.Helper()
	err := tree.s.Upsert(context.Background(), FileRow{
		VolumeID: tree.vol, Path: path, Blake3: digest(content), SizeBytes: 1, Status: StatusPresent,
		FirstSeenRunID: tree.runID, LastSeenRunID: tree.runID, IndexedAtNs: 1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func (tree unknownTree) folder(t *testing.T, path string) Folder {
	t.Helper()
	f, err := tree.s.GetFolderByPath(context.Background(), tree.vol, path)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (tree unknownTree) requireConsistent(t *testing.T) {
	t.Helper()
	diverged, err := tree.s.CheckFolderHashes(context.Background(), tree.vol)
	if err != nil || len(diverged) != 0 {
		t.Errorf("folder check = (%+v, %v), want consistent", diverged, err)
	}
}

// TestFolderDigestsStayAsTheyAre pins the digests of a healthy tree: two
// machines compare them, whatever version each runs.
func TestFolderDigestsStayAsTheyAre(t *testing.T) {
	tree := newUnknownTree(t)
	for path, want := range map[string]string{
		"":    "5fd8f53c3efaa6d52a30c33e0b5fd78fdf4ea46c531755a990fd9562e0d49c8e",
		"a":   "5b323cad9a968f276f40a40b5dcbec330f66de28a58df3dead45e42f6cc5ce9f",
		"a/b": "fcf2940809c0a229b32811da0eb4869114d7b185174ade584eadab5166ea39f4",
		"c":   "bba1b67ffc6fcbaebf978c2f99f355a624d43c7b0d41ea4baee19f0616d65658",
	} {
		if got := hex.EncodeToString(tree.folder(t, path).DeepBlake3); got != want {
			t.Errorf("deep digest of %q = %s, want %s", path, got, want)
		}
	}
}

// unlist takes a file off the list as a receiver does right before it moves it.
func (tree unknownTree) unlist(t *testing.T, path string) {
	t.Helper()
	if err := tree.s.SupersedeLivePath(context.Background(), tree.vol, tree.runID, path); err != nil {
		t.Fatal(err)
	}
}

func (tree unknownTree) requireDigests(t *testing.T, path string, shallow, deep bool) {
	t.Helper()
	f := tree.folder(t, path)
	if (f.ShallowBlake3 != nil) != shallow || (f.DeepBlake3 != nil) != deep {
		t.Errorf("digests of %q = (shallow %x, deep %x), want known: shallow %v, deep %v",
			path, f.ShallowBlake3, f.DeepBlake3, shallow, deep)
	}
}

// TestUnlistingLeavesDigestsUnknown pins what a file taken off the list leaves:
// no digest that still counts it, and the other digests as they were.
func TestUnlistingLeavesDigestsUnknown(t *testing.T) {
	tree := newUnknownTree(t)
	tree.unlist(t, "a/b/two.txt")

	tree.requireDigests(t, "a/b", false, false)
	tree.requireDigests(t, "a", true, false)
	tree.requireDigests(t, "", true, false)
	tree.requireDigests(t, "c", true, true)
	tree.requireConsistent(t)
}

// TestUnknownDigestTravelsUp pins that no other writer folds a folder's unknown
// digest into its parents as if the folder were empty.
func TestUnknownDigestTravelsUp(t *testing.T) {
	writers := map[string]func(*testing.T, unknownTree){
		"a write beside it": func(t *testing.T, tree unknownTree) { tree.upsert(t, "a/new.txt", 0x20) },
		"a write elsewhere": func(t *testing.T, tree unknownTree) { tree.upsert(t, "c/new.txt", 0x20) },
		"an index batch": func(t *testing.T, tree unknownTree) {
			touch := IndexBatchEntry{Kind: BatchOpTouchSeen, Row: FileRow{VolumeID: tree.vol, Path: "a/one.txt", LastSeenRunID: tree.runID}}
			if err := tree.s.ApplyIndexBatch(context.Background(), tree.runID, []IndexBatchEntry{touch}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			tree := newUnknownTree(t)
			tree.unlist(t, "a/b/two.txt")
			write(t, tree)

			tree.requireDigests(t, "a/b", false, false)
			tree.requireDigests(t, "a", true, false)
			tree.requireDigests(t, "", true, false)
			tree.requireConsistent(t)
		})
	}
}

// TestFillUnknownFolderHashes pins that filling gives the digests and totals of
// the files now listed, the same as writing each of them would have.
func TestFillUnknownFolderHashes(t *testing.T) {
	tree := newUnknownTree(t)
	tree.unlist(t, "a/b/two.txt")
	tree.unlist(t, "c/four.txt")

	if err := tree.s.FillUnknownFolderHashes(context.Background(), tree.vol, tree.runID); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"", "a", "a/b", "c"} {
		tree.requireDigests(t, path, true, true)
	}
	tree.requireConsistent(t)
	if root := tree.folder(t, ""); root.FileCount != 3 || root.CumulativeSize != 3 {
		t.Errorf("root totals = (%d, %d), want the three listed files", root.FileCount, root.CumulativeSize)
	}
}

// TestFolderCheckReportsADigestOverAnUnknownChild pins that the check still
// finds a parent which claims to know what one of its folders does not.
func TestFolderCheckReportsADigestOverAnUnknownChild(t *testing.T) {
	tree := newUnknownTree(t)
	if _, err := tree.s.db.Exec(`UPDATE folders SET deep_blake3 = NULL WHERE path = 'a/b'`); err != nil {
		t.Fatal(err)
	}
	diverged, err := tree.s.CheckFolderHashes(context.Background(), tree.vol)
	if err != nil || len(diverged) != 1 || diverged[0].Path != "a" {
		t.Errorf("folder check = (%+v, %v), want the folder over a/b", diverged, err)
	}
}
