package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/volmark"
)

// maxMarkerBytes bounds how much of a destination's marker squirrel reads.
const maxMarkerBytes = 64 << 10

// gateOnMarker gates a push that writes on the volume marker, the guard
// against pushing to an unmounted disk or a mistyped root. A refusal is
// recorded as its own refused run, so a disk that stays unplugged shows up
// in `squirrel runs` and the TUI. A dry run skips the gate: it writes
// nothing.
func (h *destinationRoot) gateOnMarker(ctx context.Context, rep *Report, volumeID int64, opts Options) error {
	if opts.DryRun {
		return nil
	}
	merr := h.ensureMarker(ctx, opts.Init)
	if merr == nil {
		return nil
	}
	_, err := recordSyncRefusal(ctx, h.store, volumeID, h.dest.Name, rep, merr)
	return err
}

// ensureMarker is a native destination's gate against a wrong or unmounted
// root: the destination's <volume>/.squirrel-volume must name this volume.
// A missing marker is written only under init, on a root that holds the
// uploads squirrel records (see requireUploadedMarker), and a marker naming
// another volume, or one that does not parse, is always refused and never
// overwritten; so is, on a packed destination, one naming another node. A
// local root that does not exist yet is created under init while squirrel
// records no upload there, so a first push can land on an empty disk, and
// refused otherwise.
func (h *destinationRoot) ensureMarker(ctx context.Context, init bool) error {
	if err := h.ensureLocalRoot(ctx, init); err != nil {
		return err
	}
	tr, err := h.guarded(ctx, nameGuard{volumeDir: h.volumeDir, bootstrap: init})
	if err != nil {
		return err
	}
	name := path.Join(h.volumeDir, volmark.MarkerName)
	data, err := readSmallFile(ctx, tr, name, maxMarkerBytes)
	switch {
	case err == nil:
		return h.checkMarker(ctx, name, data)
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("destination %q: read %s: %w", h.dest.Name, name, err)
	case !init:
		return fmt.Errorf("destination %q has no %s at %s — %s: %w", h.dest.Name, volmark.MarkerName, h.where(name), h.bootstrapHint(ctx), ErrRefused)
	}
	if err := h.requireUploadedMarker(ctx, tr); err != nil {
		return err
	}
	return h.writeMarker(ctx, tr, name)
}

// requireUploadedMarker holds a root about to be marked to the upload
// records of the destination: it must carry the marker of at least one
// volume they belong to. A root without one is another root, or was wiped,
// and a push would skip everything the records name.
func (h *destinationRoot) requireUploadedMarker(ctx context.Context, tr transport) error {
	volumes, err := h.store.ListVolumesUploadedTo(ctx, h.dest.Name)
	if err != nil {
		return fmt.Errorf("destination %q: list the volumes uploaded to it: %w", h.dest.Name, err)
	}
	for _, volume := range volumes {
		name := path.Join(volume, volmark.MarkerName)
		held, err := present(ctx, tr, name)
		if err != nil {
			return fmt.Errorf("destination %q: look for %s: %w", h.dest.Name, h.where(name), err)
		}
		if held {
			return nil
		}
	}
	if len(volumes) == 0 {
		return nil
	}
	return h.uploadsMissing()
}

// uploadsMissing refuses a root that lacks the uploads squirrel records.
func (h *destinationRoot) uploadsMissing() error {
	return fmt.Errorf("destination %q: squirrel records uploads that %s does not hold, so it is another root or was wiped. Put the right root back in the config, or run `squirrel destination reset %s` and then sync each volume with `--init`: %w",
		h.dest.Name, h.where("."), h.dest.Name, ErrRefused)
}

func (h *destinationRoot) ensureLocalRoot(ctx context.Context, init bool) error {
	if h.dest.Type != "local" {
		return nil
	}
	_, err := os.Stat(h.dest.Root)
	switch {
	case !errors.Is(err, fs.ErrNotExist):
		return nil
	case init:
		return h.createLocalRoot(ctx)
	}
	return fmt.Errorf("destination %q has no root at %s — %s: %w", h.dest.Name, h.dest.Root, h.bootstrapHint(ctx), ErrRefused)
}

func (h *destinationRoot) createLocalRoot(ctx context.Context) error {
	recorded, err := h.store.DestinationHasUploadRecords(ctx, h.dest.Name)
	if err != nil {
		return err
	}
	if recorded {
		return h.uploadsMissing()
	}
	if err := os.MkdirAll(h.dest.Root, 0o755); err != nil {
		return fmt.Errorf("destination %q: create root %s: %w", h.dest.Name, h.dest.Root, err)
	}
	return nil
}

// bootstrapHint is what a refusal over a missing root or marker asks for.
// A volume that synced to the destination before points at an unmounted
// disk or a moved root, not at --init, which would bootstrap a new, empty
// destination in its place.
func (h *destinationRoot) bootstrapHint(ctx context.Context) string {
	if h.volumeSyncedBefore(ctx) {
		return fmt.Sprintf("volume %q has synced to it before, so the disk is most likely not mounted or the root moved; mount it and sync again (--init is only for a new, empty destination)", h.volumeDir)
	}
	return "re-run with --init to bootstrap (refusing in case the root is a typo or the disk is not mounted)"
}

func (h *destinationRoot) volumeSyncedBefore(ctx context.Context) bool {
	v, err := h.store.GetVolumeByName(ctx, h.volumeDir)
	if err != nil {
		return false
	}
	_, err = h.store.LatestSuccessfulSyncRun(ctx, v.ID, h.dest.Name)
	return err == nil
}

func (h *destinationRoot) checkMarker(ctx context.Context, name string, data []byte) error {
	m, err := volmark.Parse(data)
	if err != nil {
		return fmt.Errorf("destination %q: %w at %s: %w", h.dest.Name, err, h.where(name), ErrRefused)
	}
	if m.Volume != h.volumeDir {
		return fmt.Errorf("destination %q: %s at %s names volume %q, want %q (refusing to sync over a different volume's tree): %w",
			h.dest.Name, volmark.MarkerName, h.where(name), m.Volume, h.volumeDir, ErrRefused)
	}
	if h.dest.Layout != config.LayoutPacked || m.Node == "" {
		return nil
	}
	return h.checkPusher(ctx, name, m.Node)
}

// checkPusher holds a volume on a packed destination to the node that
// pushes it: two indexes would mix their run numbers in the volume and
// rotate each other's index snapshots away.
func (h *destinationRoot) checkPusher(ctx context.Context, name, node string) error {
	self, err := h.store.GetSelfNode(ctx)
	if err != nil {
		return fmt.Errorf("destination %q: resolve self node: %w", h.dest.Name, err)
	}
	if node == self.Name {
		return nil
	}
	return fmt.Errorf("destination %q: %s at %s says node %q pushes volume %q, and this index belongs to node %q, but one node pushes a volume to a packed destination. If this machine replaces %q and the destination holds its index snapshot, recover it with `squirrel recover --from %s`; otherwise give this machine a destination root of its own: %w",
		h.dest.Name, volmark.MarkerName, h.where(name), node, h.volumeDir, self.Name, node, h.dest.Name, ErrRefused)
}

// writeMarker stages the marker, then renames it onto name, so a write
// that fails halfway never leaves a marker that does not parse; its bytes
// are flushed before the rename and the rename before it returns. A copy
// an earlier --init left staged is cleared first.
func (h *destinationRoot) writeMarker(ctx context.Context, tr transport, name string) error {
	m, err := selfMarker(ctx, h.store, h.volumeDir)
	if err != nil {
		return fmt.Errorf("destination %q: %w", h.dest.Name, err)
	}
	data, err := volmark.Marshal(m)
	if err != nil {
		return fmt.Errorf("destination %q: %w", h.dest.Name, err)
	}
	staged := markerStagingName(h.volumeDir)
	if err := tr.Remove(ctx, staged); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("destination %q: clear the staged marker %s: %w", h.dest.Name, h.where(staged), err)
	}
	if err := tr.Put(ctx, staged, bytes.NewReader(data), time.Now()); err != nil {
		return fmt.Errorf("destination %q: write %s: %w", h.dest.Name, h.where(staged), err)
	}
	if err := landStaged(ctx, tr, staged, name); err != nil {
		return fmt.Errorf("destination %q: write %s: %w", h.dest.Name, h.where(name), err)
	}
	return nil
}

// landStaged renames a staged file onto name, flushing its bytes before
// the rename and the rename after it, so neither a crash nor a power cut
// leaves name holding anything but the whole file.
func landStaged(ctx context.Context, tr transport, staged, name string) error {
	if err := tr.Flush(ctx); err != nil {
		return err
	}
	if err := tr.Rename(ctx, staged, name); err != nil {
		return err
	}
	return tr.Flush(ctx)
}

// where names a destination-relative name for a message: the path on a
// local disk, host:path on an sftp server.
func (h *destinationRoot) where(name string) string {
	full := path.Join(h.dest.Root, name)
	if h.dest.Type == "sftp" {
		return h.dest.Params["host"] + ":" + full
	}
	return full
}

// readSmallFile reads the whole regular file at name, refusing one larger
// than limit.
func readSmallFile(ctx context.Context, tr transport, name string, limit int64) ([]byte, error) {
	rc, err := tr.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(ctxReader{ctx: ctx, r: rc}, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, limit)
	}
	return data, nil
}
