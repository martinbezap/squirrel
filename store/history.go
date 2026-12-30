package store

import (
	"context"
	"fmt"
	"strings"
)

// historySubtree selects the files (alias fo) in the folders of runs below
// .squirrel-history: the versions a sync replaced or deleted and kept.
const historySubtree = `fo.path LIKE '.squirrel-history/run-%'`

// sentSubtreeFilter selects the files (alias fo) whose content a push to a
// destination sends: those of the folder and those of its history.
const sentSubtreeFilter = `(` + historySubtree + ` OR ` + reservedSubtreeFilter + `)`

// InHistory reports whether the volume-relative path is a file in the folder of
// a run below .squirrel-history.
func InHistory(path string) bool {
	rest, ok := strings.CutPrefix(path, ".squirrel-history/run-")
	return ok && strings.Contains(rest, "/")
}

// ListHistoryFiles returns the volume's present files of the history,
// by content and then by path.
func (s *Store) ListHistoryFiles(ctx context.Context, volumeID int64) ([]PathDelta, error) {
	rows, err := queryRows(ctx, s.db, `
		SELECT `+pathFromFolderAndName+`, f.folder_id, f.content_id, c.blake3, c.size_bytes, f.mtime_ns, f.status
		FROM `+fileFromJoin+`
		WHERE fo.volume_id = ? AND f.status = 'present' AND `+historySubtree+`
		ORDER BY f.content_id, `+pathFromFolderAndName+`
	`, scanPathDelta, volumeID)
	if err != nil {
		return nil, fmt.Errorf("list the history of volume %d: %w", volumeID, err)
	}
	return rows, nil
}
