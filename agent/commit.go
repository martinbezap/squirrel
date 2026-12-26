package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/mbertschler/squirrel/store"
)

// closeBatchSize is how many files a close writes in one transaction, as many
// as the indexer does.
const closeBatchSize = 256

// commitFiles writes the rows of a close, and returns how many of them record a
// file which arrived.
func (r *peerSyncRouter) commitFiles(ctx context.Context, sess *peerSession, status string, failedPaths []string) (int, error) {
	rows, arrived, err := r.closeRows(ctx, sess, status, failedPaths)
	if err != nil {
		return 0, err
	}
	written := 0
	for batch := range slices.Chunk(rows, closeBatchSize) {
		if err := r.srv.store.ApplyIndexBatch(ctx, sess.receiverRunID, batch); err != nil {
			return min(written, arrived), fmt.Errorf("record %d files from %s: %w", len(batch), batch[0].Row.Path, err)
		}
		written += len(batch)
	}
	return arrived, nil
}

// closeRows is one row per file the close records, the arrived ones first (see
// peerSession.commits), and how many those are. None of failedPaths has a row.
// An arrived file carries its entry's declared content origin — the
// wire-carried (node name, origin-space run) pair mapped to a local nodes row —
// so a forwarded origin survives every hop verbatim.
func (r *peerSyncRouter) closeRows(ctx context.Context, sess *peerSession, status string, failedPaths []string) ([]store.IndexBatchEntry, int, error) {
	skip := make(map[string]struct{}, len(failedPaths))
	for _, p := range failedPaths {
		skip[p] = struct{}{}
	}
	origins := newOriginResolver(r.srv.store, sess)
	var rows, changed []store.IndexBatchEntry
	for path, entry := range sess.dispositions {
		if _, dropped := skip[path]; dropped {
			continue
		}
		if !sess.commits(path, entry, status) {
			if row, ok := sess.changedRow(path, entry); ok {
				changed = append(changed, store.IndexBatchEntry{Kind: store.BatchOpUpsert, Row: row})
			}
			continue
		}
		prov, err := origins.provenance(ctx, entry)
		if err != nil {
			return nil, 0, fmt.Errorf("resolve origin for %s: %w", path, err)
		}
		rows = append(rows, store.IndexBatchEntry{Kind: store.BatchOpUpsert, Row: sess.row(path, entry), Prov: prov})
	}
	return append(rows, changed...), len(rows), nil
}

// changedRow is the row for a file which arrived and has other content by now:
// what stands there, as content introduced on this machine, so that another
// version from the sender meets a conflict.
func (sess *peerSession) changedRow(path string, entry *sessionEntry) (store.FileRow, bool) {
	if !materializesAtPath(entry.disposition) || !sess.hasLanded(path) {
		return store.FileRow{}, false
	}
	abs := filepath.Join(sess.volume.Path, path)
	fi, err := os.Lstat(abs)
	if err != nil || !fi.Mode().IsRegular() {
		return store.FileRow{}, false
	}
	digest, size, err := rehashOnDisk(abs)
	if err != nil {
		return store.FileRow{}, false
	}
	row := sess.row(path, entry)
	row.Blake3, row.SizeBytes, row.MtimeNs = digest, size, fi.ModTime().UnixNano()
	return row, true
}

// row is the live row a close records for path.
func (sess *peerSession) row(path string, entry *sessionEntry) store.FileRow {
	return store.FileRow{
		VolumeID:       sess.volumeID,
		Path:           path,
		Blake3:         entry.blake3,
		SizeBytes:      entry.size,
		MtimeNs:        entry.mtimeNs,
		Status:         store.StatusPresent,
		FirstSeenRunID: sess.receiverRunID,
		LastSeenRunID:  sess.receiverRunID,
		IndexedAtNs:    store.NowNs(),
	}
}

// fillFolderHashes calculates the folder digests the volume lacks, also after
// the sender has disconnected. A digest left unknown costs a later sync a look
// inside its folder, so a failure is logged and this sync goes on.
func (r *peerSyncRouter) fillFolderHashes(ctx context.Context, volumeID, runID int64) {
	if err := r.srv.store.FillUnknownFolderHashes(context.WithoutCancel(ctx), volumeID, runID); err != nil {
		r.srv.cfg.Logger.Warn("sync.folders.digest_failed", "run_id", runID, "err", err.Error())
	}
}
