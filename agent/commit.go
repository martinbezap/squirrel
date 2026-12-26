package agent

import (
	"context"
	"fmt"
	"slices"

	"github.com/mbertschler/squirrel/store"
)

// closeBatchSize is how many files a close writes in one transaction, as many
// as the indexer does.
const closeBatchSize = 256

// commitFiles records every file the close commits (see peerSession.commits)
// which is not in failedPaths, and returns how many it wrote.
func (r *peerSyncRouter) commitFiles(ctx context.Context, sess *peerSession, status string, failedPaths []string) (int, error) {
	rows, err := r.closeRows(ctx, sess, status, failedPaths)
	if err != nil {
		return 0, err
	}
	written := 0
	for batch := range slices.Chunk(rows, closeBatchSize) {
		if err := r.srv.store.ApplyIndexBatch(ctx, sess.receiverRunID, batch); err != nil {
			return written, fmt.Errorf("record %d files from %s: %w", len(batch), batch[0].Row.Path, err)
		}
		written += len(batch)
	}
	return written, nil
}

// closeRows is one row per file the close records. Each carries its entry's
// declared content origin — the wire-carried (node name, origin-space run) pair
// mapped to a local nodes row — so a forwarded origin survives every hop
// verbatim.
func (r *peerSyncRouter) closeRows(ctx context.Context, sess *peerSession, status string, failedPaths []string) ([]store.IndexBatchEntry, error) {
	skip := make(map[string]struct{}, len(failedPaths))
	for _, p := range failedPaths {
		skip[p] = struct{}{}
	}
	origins := newOriginResolver(r.srv.store, sess)
	var rows []store.IndexBatchEntry
	for path, entry := range sess.dispositions {
		if _, dropped := skip[path]; dropped || !sess.commits(path, entry, status) {
			continue
		}
		prov, err := origins.provenance(ctx, entry)
		if err != nil {
			return nil, fmt.Errorf("resolve origin for %s: %w", path, err)
		}
		rows = append(rows, store.IndexBatchEntry{Kind: store.BatchOpUpsert, Row: sess.row(path, entry), Prov: prov})
	}
	return rows, nil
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
