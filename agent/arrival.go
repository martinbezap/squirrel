package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mbertschler/squirrel/store"
)

// land puts the sender's file at rel into its place with rename and lists it, as
// delivered by this run. A file of a run which has ended stays out, as it could
// not be listed. Where the sender deleted the file it had agreed on and put this
// one there, that deletion is recorded before the rename. The record of the new
// file turns it into "put back", which this machine's syncs tell its own hubs.
// The caller holds placeMu.
func (r *peerSyncRouter) land(ctx context.Context, sess *peerSession, rel string, rename func() error) error {
	if r.runEnded(ctx, sess) {
		return fmt.Errorf("%s stays out: %w", rel, store.ErrAlreadyFinished)
	}
	entry := sess.dispositions[rel]
	if entry.agreedDeleted && len(entry.agreed) > 0 {
		if err := r.srv.store.MarkDeleted(ctx, sess.volumeID, sess.receiverRunID, store.AgreedFile{Path: rel, Blake3: entry.agreed}); err != nil {
			return err
		}
	}
	if err := rename(); err != nil {
		return err
	}
	if entry.mode != 0 {
		if err := os.Chmod(filepath.Join(sess.volume.Path, rel), entry.mode); err != nil {
			r.srv.cfg.Logger.Warn("sync.permissions_failed", "path", rel, "err", err.Error())
		}
	}
	prov, err := r.provenance(ctx, sess, entry)
	if err != nil {
		return fmt.Errorf("resolve origin for %s: %w", rel, err)
	}
	if err := r.srv.store.RecordArrival(ctx, sess.row(rel, entry), prov); err != nil {
		return fmt.Errorf("record %s: %w", rel, err)
	}
	if sess.landed == nil {
		sess.landed = make(map[string]struct{})
	}
	sess.landed[rel] = struct{}{}
	return nil
}

// settle brings the rows of files which arrived in line with what stands at
// their paths by now. A file edited on this machine is listed with its content,
// as written here, and a file that is gone is listed no more. Either one stops
// counting as arrived.
func (r *peerSyncRouter) settle(ctx context.Context, sess *peerSession, paths []string) error {
	sess.placeMu.Lock()
	defer sess.placeMu.Unlock()
	for _, path := range paths {
		entry := sess.dispositions[path]
		if _, landed := sess.landed[path]; !landed || stillHolds(filepath.Join(sess.volume.Path, path), entry) {
			continue
		}
		var err error
		if row, ok := sess.changedRow(path); ok {
			err = r.srv.store.RecordArrival(ctx, row, nil)
		} else {
			err = r.srv.store.SupersedeLivePath(ctx, sess.volumeID, sess.receiverRunID, path)
		}
		if err != nil {
			return fmt.Errorf("record what stands at %s: %w", path, err)
		}
		delete(sess.landed, path)
	}
	return nil
}

// stillHolds reports whether abs is still the file entry describes.
func stillHolds(abs string, entry *sessionEntry) bool {
	fi, err := os.Lstat(abs)
	if err != nil {
		return false
	}
	same, err := sameContent(fi, abs, entry.size, entry.mtimeNs, entry.blake3)
	return err == nil && same
}

// changedRow is the row for what stands where a file arrived.
func (sess *peerSession) changedRow(path string) (store.FileRow, bool) {
	abs := filepath.Join(sess.volume.Path, path)
	if fi, err := os.Lstat(abs); err != nil || !fi.Mode().IsRegular() {
		return store.FileRow{}, false
	}
	found, err := readFound(abs)
	return sess.foundRow(path, found), err == nil
}

// foundRow is the live row for a file written on this machine. Its content is
// listed as introduced here.
func (sess *peerSession) foundRow(path string, found foundFile) store.FileRow {
	return sess.row(path, &sessionEntry{blake3: found.digest, size: found.size, mtimeNs: found.mtimeNs})
}

// row is the live row for entry's version of path.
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

// provenance is the content origin of one entry: the declared origin verbatim
// when the wire carried one, so that a forwarded origin survives every hop, else
// the initiator itself at its declared sync run, in the initiator's run space.
func (r *peerSyncRouter) provenance(ctx context.Context, sess *peerSession, entry *sessionEntry) (*store.Provenance, error) {
	if entry.originNode == "" {
		return &store.Provenance{NodeID: sess.peerNodeID, RunID: sess.correlatedRunID}, nil
	}
	node, err := r.srv.store.GetOrCreateOriginNode(ctx, entry.originNode)
	if err != nil {
		return nil, err
	}
	return &store.Provenance{NodeID: node.ID, RunID: entry.originRun}, nil
}

// fillFolderHashes calculates the folder digests the volume lacks, also after
// the sender has disconnected. A digest left unknown costs a later sync a look
// inside its folder, so a failure is logged and this sync goes on.
func (r *peerSyncRouter) fillFolderHashes(ctx context.Context, volumeID, runID int64) {
	if err := r.srv.store.FillUnknownFolderHashes(context.WithoutCancel(ctx), volumeID, runID); err != nil {
		r.srv.cfg.Logger.Warn("sync.folders.digest_failed", "run_id", runID, "err", err.Error())
	}
}
