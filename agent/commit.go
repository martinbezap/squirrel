package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/mbertschler/squirrel/store"
)

// closeGroupSize is how many files a close writes in one transaction, as many
// as the indexer does.
const closeGroupSize = 256

// closeGroups collects the rows of one close and writes them in groups.
type closeGroups struct {
	store   *store.Store
	runID   int64
	pending []store.IndexBatchEntry
	written int
}

func (g *closeGroups) add(ctx context.Context, row store.FileRow, prov *store.Provenance) error {
	g.pending = append(g.pending, store.IndexBatchEntry{Kind: store.BatchOpUpsert, Row: row, Prov: prov})
	if len(g.pending) < closeGroupSize {
		return nil
	}
	return g.flush(ctx)
}

// flush writes the pending files. A group the index refuses is written again
// file by file, so that each file which can be recorded is, and the first
// refusal is returned.
func (g *closeGroups) flush(ctx context.Context) error {
	group := g.pending
	g.pending = nil
	if g.store.ApplyIndexBatch(ctx, g.runID, group) == nil {
		g.written += len(group)
		return nil
	}
	var refusal error
	for _, e := range group {
		err := g.store.ApplyIndexBatch(ctx, g.runID, []store.IndexBatchEntry{e})
		switch {
		case err == nil:
			g.written++
		case refusal == nil:
			refusal = fmt.Errorf("upsert %s: %w", e.Row.Path, err)
		}
	}
	return refusal
}

// commitFiles records every file the close commits (see peerSession.commits)
// which is not in failedPaths, and returns how many it wrote. Each row carries
// its entry's declared content origin — the wire-carried (node name,
// origin-space run) pair mapped to a local nodes row — so a forwarded origin
// survives every hop verbatim.
func (r *peerSyncRouter) commitFiles(ctx context.Context, sess *peerSession, status string, failedPaths []string) (int, error) {
	skip := make(map[string]struct{}, len(failedPaths))
	for _, p := range failedPaths {
		skip[p] = struct{}{}
	}
	origins := newOriginResolver(r.srv.store, sess)
	groups := &closeGroups{store: r.srv.store, runID: sess.receiverRunID}
	for path, entry := range sess.dispositions {
		if _, dropped := skip[path]; dropped || !sess.commits(path, entry, status) {
			continue
		}
		prov, err := origins.provenance(ctx, entry)
		if err != nil {
			flushErr := groups.flush(ctx)
			return groups.written, errors.Join(fmt.Errorf("resolve origin for %s: %w", path, err), flushErr)
		}
		if err := groups.add(ctx, sess.row(path, entry), prov); err != nil {
			return groups.written, err
		}
	}
	err := groups.flush(ctx)
	return groups.written, err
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
