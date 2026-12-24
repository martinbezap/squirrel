package sync

import (
	"context"
	"fmt"

	"github.com/mbertschler/squirrel/store"
)

// contentAddressedHandler pushes a volume to a content-addressed
// destination: one object for each content the destination lacks, then the
// run's manifest segment, through the artifact store. The landing is
// transactional from the durability gate's point of view — the runs row
// reaches success and the destination vector advances only once both
// the objects and the segment are confirmed present at the expected
// size; any earlier failure leaves orphaned objects that are recorded
// (or landed again) and harmless without a segment mapping them.
type contentAddressedHandler struct {
	contentPusher
}

func (h *contentAddressedHandler) TargetName() string { return h.dest.Name }

func (h *contentAddressedHandler) Push(ctx context.Context, opts Options) (Report, error) {
	defer h.art.close()
	if h.vol.Name == ObjectsDirName {
		rep := Report{Volume: h.vol.Name, Destination: h.dest.Name}
		rep.Verification.Method = VerifyMethodPresenceSize
		return rep, fmt.Errorf("volume %q: the name collides with the destination-root %s/ directory of content-addressed destination %q — rename the volume or use a mirrored destination", h.vol.Name, ObjectsDirName, h.dest.Name)
	}
	return pushThrough(ctx, h.target(), h, opts)
}

func (h *contentAddressedHandler) sealed() {}

// translate selects the delta's present content, one source path per hash,
// and splits it by whether the destination already records it.
func (h *contentAddressedHandler) translate(ctx context.Context, p pushPlan) (objectUploads, error) {
	return h.splitRecorded(ctx, plannedUploads(p.delta))
}

// execute lands every object the destination has no record of.
func (h *contentAddressedHandler) execute(ctx context.Context, rep *Report, runID int64, ops objectUploads) error {
	return h.uploadObjects(ctx, rep, runID, ops)
}

// seal writes the run's manifest segment, the layout's landing evidence.
func (h *contentAddressedHandler) seal(ctx context.Context, _ *Report, runID int64, p pushPlan, _ objectUploads) error {
	return h.uploadSegment(ctx, p.delta, runID)
}

// advanceMethod chooses fingerprint-verified when every present content of
// the volume already carries a verified provider fingerprint on this
// destination (the whole-state check, not just this run's uploads), and
// presence+size otherwise: presence+size is not content-verified (crypt
// remotes expose no hashes), so the offload gate's per-object scan-back
// backs it locally, and a single still-pending object holds the upgrade.
// An empty advance advances nothing, so the pending query is skipped.
func (h *contentAddressedHandler) advanceMethod(ctx context.Context, _ *Report, p pushPlan) (string, error) {
	if len(p.advance) == 0 {
		return store.VerifyMethodPresenceSize, nil
	}
	pending, err := h.store.CountVolumeContentsPendingFingerprint(ctx, p.volumeID, h.dest.Name)
	if err != nil {
		return "", err
	}
	if pending == 0 {
		return store.VerifyMethodFingerprint, nil
	}
	return store.VerifyMethodPresenceSize, nil
}

// landed reports whether runID's manifest segment is at the destination.
// Every successful content-addressed run uploads one, so its absence means
// the recorded history belongs to a different layout or a wiped root.
func (h *contentAddressedHandler) landed(ctx context.Context, runID int64) (bool, error) {
	return h.art.exists(ctx, h.segmentName(runID))
}

func (h *contentAddressedHandler) foreignHistory(runID int64) error {
	return fmt.Errorf("destination %q: the last successful sync (run %d) left no manifest segment at %s — its history does not look content-addressed; point the layout at a fresh destination or root, or (after wiping the remote root) run `squirrel destination reset %s`, instead of switching an existing one: %w", h.dest.Name, runID, h.art.where(h.segmentName(runID)), h.dest.Name, ErrRefused)
}
