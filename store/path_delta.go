package store

import (
	"context"
	"fmt"
)

// PathDelta is one path-level state change, as exported into a
// packed destination's manifest segment: the volume-relative
// path, its content coordinates, and the status the change left the row
// in. Status is one of the files statuses — 'present' (the path's
// current content), 'superseded' (an outgoing content observation),
// 'missing' or 'offloaded' (the path's current content with its local
// bytes gone — unexpectedly or intentionally).
type PathDelta struct {
	Path      string
	FolderID  int64 // with the path's last component, the files row key
	ContentID int64
	Blake3    []byte // raw 32-byte BLAKE3-256 digest
	SizeBytes int64
	MtimeNs   int64
	Status    string
}

// reservedSubtreeFilter excludes the squirrel-reserved sync subtrees
// from a files read (table alias fo). Content under them never travels
// to a destination, so destination-facing reads — the durability vector
// and the manifest delta — must not see it.
const reservedSubtreeFilter = `fo.path != '.squirrel-history'         AND fo.path NOT LIKE '.squirrel-history/%'
		  AND fo.path != '.squirrel-conflicts'       AND fo.path NOT LIKE '.squirrel-conflicts/%'
		  AND fo.path != '.squirrel-restore-history' AND fo.path NOT LIKE '.squirrel-restore-history/%'
		  AND fo.path != '.squirrel-index'           AND fo.path NOT LIKE '.squirrel-index/%'
		  AND fo.path != '.squirrel-staging'         AND fo.path NOT LIKE '.squirrel-staging/%'`

// runsUnendedAtStart selects the volume's runs before a given one that had not
// ended when it started, and so could commit rows it never saw. Its parameters
// are the id of that run and the volume id.
const runsUnendedAtStart = `
	SELECT r.id FROM runs r JOIN runs since ON since.id = ?
	WHERE r.volume_id = ? AND r.id < since.id
	  AND (r.ended_at_ns IS NULL OR r.ended_at_ns >= since.started_at_ns)`

// ListRunsUnendedAtStart returns the ids of the volume's earlier runs that had
// not ended when run runID started; none for runID 0.
func (s *Store) ListRunsUnendedAtStart(ctx context.Context, volumeID, runID int64) (map[int64]bool, error) {
	ids, err := queryRows(ctx, s.db, runsUnendedAtStart, scanID, runID, volumeID)
	if err != nil {
		return nil, fmt.Errorf("list runs unended at the start of run %d: %w", runID, err)
	}
	unended := make(map[int64]bool, len(ids))
	for _, id := range ids {
		unended[id] = true
	}
	return unended, nil
}

func scanID(s rowScanner) (int64, error) {
	var id int64
	err := s.Scan(&id)
	return id, err
}

// ListPathDeltaSince returns every row in the volume whose status a push that
// started with run sinceRunID may not have seen: it last changed in a later
// run, or in an earlier one that had not ended when sinceRunID started and so
// could still commit rows. A row can come back that the push did see.
// The rows are ordered by (path, status) so the export is deterministic.
// sinceRunID = 0 reads the volume's full recorded state.
// The reserved sync subtrees are excluded — they never travel to a
// destination. status_changed_run_id is maintained by every status
// writer from v18 on; the COALESCE covers rows a pre-v18 binary wrote
// after the backfill ran (their insert run is the one recorded
// coordinate).
func (s *Store) ListPathDeltaSince(ctx context.Context, volumeID, sinceRunID int64) ([]PathDelta, error) {
	return queryRows(ctx, s.db, `
		SELECT `+pathFromFolderAndName+`, f.folder_id, f.content_id, c.blake3, c.size_bytes, f.mtime_ns, f.status
		FROM `+fileFromJoin+`
		WHERE fo.volume_id = ?
		  AND (COALESCE(f.status_changed_run_id, f.first_seen_run_id) > ?
		    OR COALESCE(f.status_changed_run_id, f.first_seen_run_id) IN (`+runsUnendedAtStart+`))
		  AND `+reservedSubtreeFilter+`
		ORDER BY `+pathFromFolderAndName+`, f.status
	`, scanPathDelta, volumeID, sinceRunID, sinceRunID, volumeID)
}

// restorableStatusFilter selects the files rows (alias f) a restore brings
// back: the paths holding content now, whether its bytes are local or were
// offloaded. Both are only reachable through a destination once the local
// disk is gone.
const restorableStatusFilter = `f.status IN ('present', 'offloaded')`

// ListRestorableContent returns the volume's live 'present' and 'offloaded'
// rows, and those a restore gave up, as (path, content) references, what a
// restore brings back: the offloaded ones first, then the others, each by path.
// An offloaded path has no local copy, so it gets a name two rows can't both
// have. The reserved sync subtrees are excluded (they never travel to a
// destination), matching ListPathDeltaSince.
func (s *Store) ListRestorableContent(ctx context.Context, volumeID int64) ([]PathDelta, error) {
	return queryRows(ctx, s.db, `
		SELECT `+pathFromFolderAndName+`, f.folder_id, f.content_id, c.blake3, c.size_bytes, f.mtime_ns, f.status
		FROM `+fileFromJoin+`
		WHERE fo.volume_id = ?
		  AND (`+restorableStatusFilter+` OR `+givenUpByRestore+`)
		  AND `+reservedSubtreeFilter+`
		ORDER BY f.status != 'offloaded', `+pathFromFolderAndName, scanPathDelta, volumeID)
}

// restorableRows is the rows of one volume a restore brings back, in order.
const restorableRows = `
		FROM ` + fileFromJoin + `
		WHERE fo.volume_id = ?
		  AND ` + restorableStatusFilter + `
		  AND ` + reservedSubtreeFilter + `
		ORDER BY f.status != 'offloaded', ` + pathFromFolderAndName

// ListContentMissingOnDestination returns the volume's present rows, the
// ones with local bytes to upload, whose
// content the index records nowhere on the destination: no remote_objects
// row, and no pack recorded in remote_packs. An upload still waiting for its
// fingerprint counts as on the destination. A mirror copy is at its path
// rather than where the packed layout reads its bytes, so remote_paths is
// left to the mirror's own records.
func (s *Store) ListContentMissingOnDestination(ctx context.Context, volumeID int64, destination string) ([]PathDelta, error) {
	return queryRows(ctx, s.db, `
		SELECT `+pathFromFolderAndName+`, f.folder_id, f.content_id, c.blake3, c.size_bytes, f.mtime_ns, f.status
		FROM `+fileFromJoin+`
		WHERE fo.volume_id = ?
		  AND f.status = 'present'
		  AND `+reservedSubtreeFilter+`
		  AND NOT EXISTS (
			SELECT 1 FROM remote_objects ro
			WHERE ro.content_id = f.content_id AND ro.destination = ?
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM pack_members pm
			JOIN remote_packs rp ON rp.pack_id = pm.pack_id
			WHERE pm.content_id = f.content_id AND rp.destination = ?
		  )
		ORDER BY `+pathFromFolderAndName+`
	`, scanPathDelta, volumeID, destination, destination)
}

func scanPathDelta(s rowScanner) (PathDelta, error) {
	var d PathDelta
	err := s.Scan(&d.Path, &d.FolderID, &d.ContentID, &d.Blake3, &d.SizeBytes, &d.MtimeNs, &d.Status)
	return d, err
}
