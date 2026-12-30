package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// historySubtree selects the files (alias fo) in the folders of runs below
// .squirrel-history: the versions a sync replaced or deleted and kept.
const historySubtree = `fo.path LIKE '.squirrel-history/run-%'`

// sentSubtreeFilter selects the files (alias fo) whose content a push to a
// destination sends: those of the folder and those of its history.
const sentSubtreeFilter = `(` + historySubtree + ` OR ` + reservedSubtreeFilter + `)`

// outsideInnerHistory selects the files (alias fo) in no .squirrel-history folder
// below the top of the volume. Such a folder is the history of a folder which lies
// inside this one, as a machine's, and its files are that machine's to remove.
const outsideInnerHistory = `instr(fo.path || '/', '/.squirrel-history/') = 0`

// InHistory reports whether the volume-relative path is a file in the folder of
// a run below .squirrel-history.
func InHistory(path string) bool {
	rest, ok := strings.CutPrefix(path, ".squirrel-history/run-")
	return ok && strings.Contains(rest, "/")
}

// SplitHistoryPath returns, for a file in the folder of a run below
// .squirrel-history, that run and the path the file had in the volume.
func SplitHistoryPath(path string) (runID int64, rel string, ok bool) {
	rest, ok := strings.CutPrefix(path, ".squirrel-history/run-")
	if !ok {
		return 0, "", false
	}
	folder, rel, ok := strings.Cut(rest, "/")
	number, _, _ := strings.Cut(folder, "-")
	runID, err := strconv.ParseInt(number, 10, 64)
	return runID, rel, ok && err == nil
}

// ListHistoryListedBy returns the volume's present files of the history which a
// run that started at or before ns listed first, in path order.
func (s *Store) ListHistoryListedBy(ctx context.Context, volumeID, ns int64) ([]FileRow, error) {
	rows, err := queryRows(ctx, s.db, `
		SELECT `+fileSelectColumns+` FROM `+fileFromJoin+` JOIN runs r ON r.id = f.first_seen_run_id
		WHERE fo.volume_id = ? AND f.status = 'present' AND r.started_at_ns <= ? AND `+historySubtree+`
		ORDER BY `+pathFromFolderAndName, scanFileRow, volumeID, ns)
	if err != nil {
		return nil, fmt.Errorf("list the old files of volume %d: %w", volumeID, err)
	}
	return rows, nil
}

// RemoveHistoryRow takes a file of the history out of the live rows, once it has
// left its place there. The run which the row names as changing it can have ended.
func (s *Store) RemoveHistoryRow(ctx context.Context, volumeID, runID int64, path string) error {
	if !InHistory(path) {
		return fmt.Errorf("%q is no file of the history", path)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin removing %q: %w", path, err)
	}
	defer tx.Rollback()
	if err := supersedePathTx(ctx, tx, volumeID, runID, path); err != nil {
		return err
	}
	return tx.Commit()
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
