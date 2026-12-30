package sync

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

var errNotListedYet = errors.New("something is already here, and no index run has listed it yet")

// folderNames answers whether a new file has a place below root. It reads each
// folder once, and add keeps it right for what its caller places.
type folderNames struct {
	root string
	read map[string]folderListing
}

// folderListing is the names in one folder. isFolder has each as it is spelled,
// and spelled maps its folded name to that.
type folderListing struct {
	isFolder map[string]bool
	spelled  map[string]string
}

func newFolderNames(root string) folderNames {
	return folderNames{root: root, read: map[string]folderListing{}}
}

func (n folderNames) in(dir string) (folderListing, error) {
	if known, ok := n.read[dir]; ok {
		return known, nil
	}
	listing := folderListing{isFolder: map[string]bool{}, spelled: map[string]string{}}
	entries, err := os.ReadDir(filepath.Join(n.root, filepath.FromSlash(dir)))
	if err := ignoreMissing(err); err != nil {
		return listing, err
	}
	for _, e := range entries {
		listing.add(e.Name(), e.IsDir())
	}
	n.read[dir] = listing
	return listing, nil
}

func (l folderListing) add(name string, isFolder bool) {
	l.isFolder[name] = isFolder
	l.spelled[foldedName(name)] = name
}

// taken says what stands in the way of a new file at rel: an entry with its name
// in any spelling, a folder on the way there under another spelling, or an entry
// on the way which is no folder, such as a link. It is nil where nothing does.
func (n folderNames) taken(rel string) (why, err error) {
	dir, name := path.Split(rel)
	at := ""
	for part := range strings.SplitSeq(strings.TrimSuffix(dir, "/"), "/") {
		if part == "" {
			break
		}
		listing, err := n.in(at)
		if err != nil {
			return nil, err
		}
		isFolder, exact := listing.isFolder[part]
		other, folded := listing.spelled[foldedName(part)]
		switch {
		case exact && !isFolder:
			return fmt.Errorf("%s is no folder here", path.Join(at, part)), nil
		case !exact && folded:
			return fmt.Errorf("the folder is spelled %q here", path.Join(at, other)), nil
		}
		at = path.Join(at, part)
	}
	listing, err := n.in(at)
	if err != nil {
		return nil, err
	}
	if other, folded := listing.spelled[foldedName(name)]; folded {
		if other == name {
			return errNotListedYet, nil
		}
		return fmt.Errorf("%q is already here", path.Join(at, other)), nil
	}
	return nil, nil
}

// add records that a file was placed at rel, with the folders above it.
func (n folderNames) add(rel string) {
	isFolder := false
	for at := rel; at != "."; at, isFolder = path.Dir(at), true {
		dir := path.Dir(at)
		if dir == "." {
			dir = ""
		}
		if listing, ok := n.read[dir]; ok {
			listing.add(path.Base(at), isFolder)
		}
	}
}
