package deletions

import (
	"context"
	"maps"
	"path/filepath"
	"slices"

	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/sqlitefiles"
	"github.com/mbertschler/squirrel/store"
)

// Changes are the files of an archived folder which were edited, went missing or
// got another name here since a machine agreed on them.
type Changes struct {
	Edited, Missing []string
	Renamed         []Rename
	// Heard is set once a machine has answered the folder's mode. Until then the
	// files of every mode are named.
	Heard bool
}

// Rename is a file which is at To and no longer at From, the path a machine agreed
// on.
type Rename struct{ From, To string }

// Changed finds the files of the volume in root which the next sync brings back,
// and those whose old name it takes away:
// those of a path which every machine that agreed on it has as archived. It finds
// none on a machine that others sync to, and leaves out ignored names and
// databases in use.
func Changed(ctx context.Context, s *store.Store, root string, volumeID int64, ignored pathselect.Names) (Changes, error) {
	receives, err := s.ReceivesSyncs(ctx, volumeID)
	if err != nil || receives {
		return Changes{}, err
	}
	modes, err := s.PeerModes(ctx, volumeID)
	if err != nil {
		return Changes{}, err
	}
	out := Changes{Heard: len(modes) > 0}
	if out.Heard && !slices.ContainsFunc(slices.Collect(maps.Values(modes)), isArchive) {
		return out, nil
	}
	files, err := s.ListChangedSinceAgreed(ctx, volumeID)
	if err != nil {
		return Changes{}, err
	}
	if out.Heard {
		files = slices.DeleteFunc(files, func(f store.ChangedFile) bool { _, heard := modes[f.Peer]; return !heard })
	}
	mutable := map[string]bool{}
	for _, f := range files {
		mutable[f.Path] = mutable[f.Path] || modes[f.Peer].Mutable(f.Path)
	}
	for i, f := range files {
		at := filepath.Join(root, filepath.FromSlash(f.Path))
		switch {
		case i > 0 && files[i-1].Path == f.Path, mutable[f.Path], ignored.Has(f.Path):
		case f.RenamedTo != "":
			out.Renamed = append(out.Renamed, Rename{From: f.Path, To: f.RenamedTo})
		case f.Missing:
			out.Missing = append(out.Missing, f.Path)
		case sqlitefiles.InUse(at, at) == nil:
			out.Edited = append(out.Edited, f.Path)
		}
	}
	return out, nil
}

func isArchive(m pathselect.Mode) bool { return m.Name == pathselect.ModeArchive }
