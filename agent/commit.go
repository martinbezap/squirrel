package agent

import "context"

// fillFolderHashes calculates the folder digests the volume lacks, also after
// the sender has disconnected. A digest left unknown costs a later sync a look
// inside its folder, so a failure is logged and this sync goes on.
func (r *peerSyncRouter) fillFolderHashes(ctx context.Context, volumeID, runID int64) {
	if err := r.srv.store.FillUnknownFolderHashes(context.WithoutCancel(ctx), volumeID, runID); err != nil {
		r.srv.cfg.Logger.Warn("sync.folders.digest_failed", "run_id", runID, "err", err.Error())
	}
}
