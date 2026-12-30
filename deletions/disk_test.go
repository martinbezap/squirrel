package deletions

import (
	"os"
	"path/filepath"
	"testing"
)

func writeFiles(t *testing.T, root string, files ...string) {
	t.Helper()
	for _, rel := range files {
		at := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte(rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func makeFolder(t *testing.T, at string) {
	t.Helper()
	if err := os.MkdirAll(at, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestAPlaceIsFoundByItsExactName(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, "trips/2026/a.jpg", "notes")
	makeFolder(t, filepath.Join(root, "empty"))
	if err := os.Symlink(filepath.Join(root, "trips"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	disk := NewDisk(root)
	for rel, want := range map[string]Place{
		"trips/2026/a.jpg":     {Exists: true, Above: "trips/2026"},
		"trips/2026/A.jpg":     {Above: "trips/2026"},
		"Trips/2026/a.jpg":     {},
		"trips/2025/b/c.jpg":   {Above: "trips"},
		"empty/films/a.mov":    {Above: "empty", Empty: true},
		"trips/2026":           {Exists: true, Type: os.ModeDir, Above: "trips"},
		"link":                 {Exists: true, Type: os.ModeSymlink},
		"link/2026/a.jpg":      {Type: os.ModeSymlink, Blocked: true},
		"notes/inside":         {Blocked: true},
		"trips/2026/a.jpg/one": {Above: "trips/2026", Blocked: true},
	} {
		if got, err := disk.At(rel); err != nil || got != want {
			t.Errorf("%s = %+v, %v, want %+v", rel, got, err, want)
		}
	}
	if _, err := NewDisk(filepath.Join(root, "away")).At("a"); err == nil {
		t.Error("a volume whose folder is away has places")
	}
}

func TestStillFileLooksAtTheFoldersAgain(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, "trips/a", "trips/b")
	disk := NewDisk(root)
	if there, err := disk.StillFile("trips/a"); err != nil || !there {
		t.Errorf("trips/a = %v, %v", there, err)
	}
	if err := os.Rename(filepath.Join(root, "trips"), filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("moved", filepath.Join(root, "trips")); err != nil {
		t.Fatal(err)
	}
	if there, err := disk.StillFile("trips/b"); err != nil || there {
		t.Errorf("trips/b behind a link = %v, %v", there, err)
	}
}

func TestRemovedFilesTakeTheirEmptyFoldersWithThem(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, "a/b/one", "a/b/two", "c/three", "c/late")
	disk := NewDisk(root)
	remove := func(rel string) {
		t.Helper()
		if there, err := disk.StillFile(rel); err != nil || !there {
			t.Fatalf("%s = %v, %v", rel, there, err)
		}
		if err := os.Remove(filepath.Join(root, rel)); err != nil {
			t.Fatal(err)
		}
		disk.Removed(rel)
	}
	exists := func(rel string) bool {
		_, err := os.Lstat(filepath.Join(root, rel))
		return err == nil
	}
	remove("a/b/one")
	if !exists("a/b/two") {
		t.Error("the file beside it is gone")
	}
	remove("a/b/two")
	if exists("a") || !exists("c") {
		t.Error("the empty folders stay, or the others went")
	}
	remove("c/late")
	writeFiles(t, root, "c/new")
	remove("c/three")
	if !exists("c/new") {
		t.Error("a folder with a file written meanwhile is gone")
	}
	writeFiles(t, root, "alone")
	disk = NewDisk(root)
	remove("alone")
	if !exists(".") {
		t.Error("the volume's own folder is gone")
	}
}
