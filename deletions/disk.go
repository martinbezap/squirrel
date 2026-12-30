// Package deletions tells a file that was deleted on purpose from one that is gone
// for another reason, and says which deletions wait until a person confirms them.
package deletions

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Disk looks at the folder of a volume by exact names: a disk that ignores case
// finds a file under another spelling as well. It reads each folder once.
type Disk struct {
	root    string
	folders map[string]map[string]fs.FileMode
}

// NewDisk is a Disk for the volume whose folder is root.
func NewDisk(root string) *Disk {
	return &Disk{root: root, folders: map[string]map[string]fs.FileMode{}}
}

// Place is what stands at a path of the volume.
type Place struct {
	// Exists is set where an entry with exactly this name is there, below real
	// folders with exactly the names above it, and Type is its type.
	Exists bool
	Type   fs.FileMode
	// Above is the nearest folder above the path that exists, and Empty is set
	// where that has no entry at all.
	Above string
	Empty bool
	// Blocked is set where the way down ends at something that is no folder, such
	// as a link.
	Blocked bool
}

// IsFile reports whether a regular file is at the path.
func (p Place) IsFile() bool { return p.Exists && p.Type.IsRegular() }

// At looks at rel.
func (d *Disk) At(rel string) (Place, error) {
	above := ""
	for {
		entries, err := d.in(above)
		if err != nil {
			return Place{}, err
		}
		name, below, deeper := strings.Cut(strings.TrimPrefix(rel[len(above):], "/"), "/")
		kind, exists := entries[name]
		at := Place{Exists: exists && !deeper, Type: kind, Above: above, Empty: len(entries) == 0}
		if !exists || !deeper {
			return at, nil
		}
		if at.Blocked = !kind.IsDir(); at.Blocked {
			return at, nil
		}
		above = strings.TrimSuffix(rel, "/"+below)
	}
}

// StillFile reports whether a regular file is at rel, below what are real folders
// right now.
func (d *Disk) StillFile(rel string) (bool, error) {
	at, err := d.At(rel)
	if err != nil || !at.IsFile() {
		return false, err
	}
	for folder := path.Dir(rel); folder != "."; folder = path.Dir(folder) {
		info, err := os.Lstat(filepath.Join(d.root, filepath.FromSlash(folder)))
		if err != nil || !info.IsDir() {
			return false, err
		}
	}
	return true, nil
}

func (d *Disk) in(folder string) (map[string]fs.FileMode, error) {
	if known, ok := d.folders[folder]; ok {
		return known, nil
	}
	entries, err := os.ReadDir(filepath.Join(d.root, filepath.FromSlash(folder)))
	if err != nil {
		return nil, err
	}
	names := make(map[string]fs.FileMode, len(entries))
	for _, e := range entries {
		names[e.Name()] = e.Type()
	}
	d.folders[folder] = names
	return names, nil
}

// Removed takes the file at rel, which its caller moved away, out of what is known,
// and removes the folders above it that this left empty, but never the volume's own.
func (d *Disk) Removed(rel string) {
	for at := rel; ; {
		folder := path.Dir(at)
		if folder == "." {
			delete(d.folders[""], at)
			return
		}
		delete(d.folders[folder], path.Base(at))
		if len(d.folders[folder]) > 0 {
			return
		}
		delete(d.folders, folder)
		if os.Remove(filepath.Join(d.root, filepath.FromSlash(folder))) != nil {
			return
		}
		at = folder
	}
}
