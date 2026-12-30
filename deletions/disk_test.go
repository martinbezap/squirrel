package deletions

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/pathselect"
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
		disk.Removed(rel, nil)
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

// TestAFolderWithAnythingInItStays: a hidden file, an empty folder, one that a scan
// skips, or a link.
func TestAFolderWithAnythingInItStays(t *testing.T) {
	for name, leaves := range map[string]func(folder string) error{
		"a hidden file":          func(folder string) error { return os.WriteFile(filepath.Join(folder, ".hidden"), nil, 0o600) },
		"how a Mac shows it":     func(folder string) error { return os.WriteFile(filepath.Join(folder, ".DS_Store"), nil, 0o600) },
		"an empty folder":        func(folder string) error { return os.Mkdir(filepath.Join(folder, "empty"), 0o700) },
		"a folder a scan skips":  func(folder string) error { return os.Mkdir(filepath.Join(folder, ".squirrel-staging"), 0o700) },
		"a link that leads away": func(folder string) error { return os.Symlink("nowhere", filepath.Join(folder, "link")) },
	} {
		for when, before := range map[string]bool{"there before": true, "made meanwhile": false} {
			t.Run(name+", "+when, func(t *testing.T) {
				root := t.TempDir()
				writeFiles(t, root, "a/b/one")
				folder := filepath.Join(root, "a", "b")
				if before {
					if err := leaves(folder); err != nil {
						t.Fatal(err)
					}
				}
				disk := NewDisk(root)
				if there, err := disk.StillFile("a/b/one"); err != nil || !there {
					t.Fatal(there, err)
				}
				if !before {
					if err := leaves(folder); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Remove(filepath.Join(folder, "one")); err != nil {
					t.Fatal(err)
				}

				disk.Removed("a/b/one", nil)

				if left, err := os.ReadDir(folder); err != nil || len(left) != 1 {
					t.Errorf("the folder holds %v, %v, want what was left in it", left, err)
				}
			})
		}
	}
}

// TestAnIgnoredDSStoreGoesWithItsFolder: nothing but a .DS_Store that the machine
// ignores, a regular file, lets an emptied folder go.
func TestAnIgnoredDSStoreGoesWithItsFolder(t *testing.T) {
	mac := pathselect.Names{".DS_Store", "Thumbs.db"}
	link := "a/b/.DS_Store -> elsewhere"
	for _, c := range []struct {
		name    string
		ignored pathselect.Names
		leaves  []string
		goes    bool
	}{
		{"one in each folder", mac, []string{"a/b/.DS_Store", "a/.DS_Store"}, true},
		{"a second file", mac, []string{"a/b/.DS_Store", "a/b/notes"}, false},
		{"another ignored name", mac, []string{"a/b/Thumbs.db"}, false},
		{"both ignored names", mac, []string{"a/b/.DS_Store", "a/b/Thumbs.db"}, false},
		{"the name is not ignored", pathselect.Names{"Thumbs.db"}, []string{"a/b/.DS_Store"}, false},
		{"a folder of that name", mac, []string{"a/b/.DS_Store/inside"}, false},
		{"a link of that name", mac, []string{link}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			writeFiles(t, root, "a/b/one", ".DS_Store")
			for i, rel := range c.leaves {
				if rel != link {
					writeFiles(t, root, rel)
					continue
				}
				c.leaves[i] = "a/b/.DS_Store"
				if err := os.Symlink("elsewhere", filepath.Join(root, c.leaves[i])); err != nil {
					t.Fatal(err)
				}
			}
			disk := NewDisk(root)
			if there, err := disk.StillFile("a/b/one"); err != nil || !there {
				t.Fatal(there, err)
			}
			if err := os.Remove(filepath.Join(root, "a", "b", "one")); err != nil {
				t.Fatal(err)
			}

			disk.Removed("a/b/one", c.ignored)

			if _, err := os.Lstat(filepath.Join(root, "a")); (err != nil) != c.goes {
				t.Errorf("the folders went = %v, want %v", err != nil, c.goes)
			}
			if _, err := os.Lstat(filepath.Join(root, ".DS_Store")); err != nil {
				t.Errorf("the .DS_Store of the volume's own folder: %v", err)
			}
			for _, rel := range c.leaves {
				if _, err := os.Lstat(filepath.Join(root, rel)); !c.goes && err != nil {
					t.Errorf("%s: %v", rel, err)
				}
			}
		})
	}
}
