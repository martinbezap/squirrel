package deletions

import (
	"cmp"
	"context"
	"slices"

	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
)

// Named returns the live rows of the volume which the selectors name, sorted by
// path and without those leaveOut takes out, and the selectors which name none.
func Named(ctx context.Context, s *store.Store, volumeID int64, selectors pathselect.Selectors, leaveOut func(path string) bool) ([]store.FileRow, []string, error) {
	live, err := s.LoadVolumeIndex(ctx, volumeID)
	if err != nil {
		return nil, nil, err
	}
	selection := pathselect.Select(selectors)
	var rows []store.FileRow
	for path, row := range live {
		if !leaveOut(path) && selection.Takes(path) {
			rows = append(rows, row)
		}
	}
	slices.SortFunc(rows, func(a, b store.FileRow) int { return cmp.Compare(a.Path, b.Path) })
	return rows, selection.Missed(), nil
}
