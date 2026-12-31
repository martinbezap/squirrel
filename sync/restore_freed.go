package sync

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
)

// leaveDeletedElsewhere takes out of rows the files which were offloaded here and
// deleted elsewhere since, and returns their paths. A file stays in rows where only
// another version was deleted, where a path names it, and where putBack reports, from
// what is agreed about it by node ID, that it is back on the source.
func leaveDeletedElsewhere(ctx context.Context, s *store.Store, volumeID int64, named pathselect.Selection,
	rows []store.PathDelta, putBack func(path string, agreed map[int64]store.Agreement) bool) (kept []store.PathDelta, left []string, err error) {
	agreed, err := s.ListAgreedOnOffloaded(ctx, volumeID)
	if err != nil {
		return nil, nil, err
	}
	kept = slices.DeleteFunc(rows, func(r store.PathDelta) bool {
		deleted := false
		for _, a := range agreed[r.Path] {
			deleted = deleted || bytes.Equal(a.Blake3, r.Blake3) && deletions.StateOf(r.Status, a) == deletions.FreedAndDeleted
		}
		if !deleted || named.Names(r.Path) || putBack(r.Path, agreed[r.Path]) {
			return false
		}
		left = append(left, r.Path)
		return true
	})
	return kept, left, nil
}

// warnDeletedElsewhere says which files leaveDeletedElsewhere took out, and how to
// get one.
func warnDeletedElsewhere(rep *Report, volume string, left []string) {
	if len(left) > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("%d file(s) which were offloaded from this machine were deleted or renamed elsewhere since, "+
			"such as %s: they are left out. To bring one back, name it, as in `squirrel restore %s <file> --from %s`. "+
			"A renamed one comes back by its new name, from a machine that has it; its old name would add a second copy",
			len(left), firstNames(left), volume, rep.Destination))
	}
}
