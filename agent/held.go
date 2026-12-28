package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// handleHeld implements POST /v1/sync/held: which of a peer's files this node
// still has on its disk. A peer asks right before it frees its own copies.
func (r *peerSyncRouter) handleHeld(w http.ResponseWriter, req *http.Request) {
	var body syncproto.HeldRequest
	if err := decodeJSON(w, req, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	digests, err := heldDigests(body.Files)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	vol, ok := r.srv.live.Get().Volumes[body.Volume]
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("volume %q is not declared on this node", body.Volume))
		return
	}
	root, err := os.OpenRoot(vol.Path)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = root.Close() }()
	answers, err := r.heldAnswers(req.Context(), body, digests, root)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, syncproto.HeldResponse{Answers: answers})
}

// heldDigests validates the requested paths and decodes their hashes.
func heldDigests(files []syncproto.HeldFile) ([][]byte, error) {
	digests := make([][]byte, len(files))
	for i, f := range files {
		if err := validateRelPath(f.Path); err != nil {
			return nil, fmt.Errorf("path %q: %w", f.Path, err)
		}
		digest, err := hex.DecodeString(f.Blake3Hex)
		if err != nil || len(digest) != 32 {
			return nil, fmt.Errorf("path %q: blake3 must be 64 hex characters", f.Path)
		}
		digests[i] = digest
	}
	return digests, nil
}

// heldAnswers looks for an open offload of the volume before it reads the index
// and the disk: a run that ends between the two has then left its mark on the
// index.
func (r *peerSyncRouter) heldAnswers(ctx context.Context, body syncproto.HeldRequest, digests [][]byte, root *os.Root) ([]syncproto.HeldAnswer, error) {
	v, err := r.srv.store.GetVolumeByName(ctx, body.Volume)
	if err != nil {
		return nil, fmt.Errorf("index of volume %q: %w", body.Volume, err)
	}
	freeing, err := r.srv.store.HasRunningRun(ctx, store.RunKindOffload, v.ID, "")
	if err != nil {
		return nil, err
	}
	if freeing {
		return slices.Repeat([]syncproto.HeldAnswer{notHeld(syncproto.HeldWhyFreeing)}, len(body.Files)), nil
	}
	if err := r.requireFolder(ctx, v, root.Name()); err != nil {
		return nil, err
	}
	return r.heldByIndex(ctx, v.ID, body.Files, digests, root)
}

// requireFolder refuses to answer for a volume that has been indexed or scanned
// and whose folder has no marker now, as the mount point of an unmounted disk.
func (r *peerSyncRouter) requireFolder(ctx context.Context, v store.Volume, dir string) error {
	err := volmark.Validate(dir, v.Name)
	if !errors.Is(err, volmark.ErrMissing) {
		return err
	}
	for _, kind := range []string{store.RunKindIndex, store.RunKindAudit} {
		if _, err := r.srv.store.LatestFinishedRun(ctx, kind, v.ID); !store.IsNotFound(err) {
			return cmp.Or(err, fmt.Errorf("the folder of volume %q has no %s marker; mount its disk, or, if it is mounted, run `squirrel index %s` on this machine", v.Name, volmark.MarkerName, v.Name))
		}
	}
	return nil
}

func (r *peerSyncRouter) heldByIndex(ctx context.Context, volumeID int64, files []syncproto.HeldFile, digests [][]byte, root *os.Root) ([]syncproto.HeldAnswer, error) {
	answers := make([]syncproto.HeldAnswer, len(files))
	for i, f := range files {
		row, err := r.srv.store.GetByPath(ctx, volumeID, f.Path)
		switch {
		case store.IsNotFound(err):
			answers[i] = notHeld("its index has no file at this path")
			if fi, err := root.Lstat(f.Path); err == nil && fi.IsDir() {
				answers[i] = notHeld(syncproto.HeldWhyFolder)
			}
		case err != nil:
			return nil, fmt.Errorf("lookup %s: %w", f.Path, err)
		case row.Status == store.StatusOffloaded:
			answers[i] = notHeld("it offloaded the file itself")
		case row.Status != store.StatusPresent:
			answers[i] = notHeld("its index marks the file missing")
		case !bytes.Equal(row.Blake3, digests[i]):
			answers[i] = notHeld("it has other content at this path")
		default:
			answers[i] = heldOnDisk(root, row)
		}
		if !answers[i].Held {
			moved, err := r.heldElsewhere(ctx, volumeID, f.Path, digests[i], root)
			if err != nil {
				return nil, fmt.Errorf("look for %s elsewhere: %w", f.Path, err)
			}
			if moved {
				answers[i] = notHeld(syncproto.HeldWhyMoved)
			}
		}
	}
	return answers, nil
}

// heldElsewhere reports whether another path of the volume than except holds the
// content, as indexed and on disk.
func (r *peerSyncRouter) heldElsewhere(ctx context.Context, volumeID int64, except string, digest []byte, root *os.Root) (bool, error) {
	observations, err := r.srv.store.GetByBlake3(ctx, digest)
	if err != nil {
		return false, err
	}
	for _, o := range observations {
		row := o.File
		if row.VolumeID == volumeID && row.Path != except && row.Status == store.StatusPresent && heldOnDisk(root, row).Held {
			return true, nil
		}
	}
	return false, nil
}

func notHeld(why string) syncproto.HeldAnswer {
	return syncproto.HeldAnswer{Why: why}
}

// heldOnDisk compares the file on disk with its index row.
func heldOnDisk(root *os.Root, row store.FileRow) syncproto.HeldAnswer {
	fi, err := root.Lstat(row.Path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return notHeld("the file is gone from its disk")
	case err != nil:
		return notHeld("it can't look at the file: " + err.Error())
	}
	same, err := sameContent(fi, filepath.Join(root.Name(), row.Path), row.SizeBytes, row.MtimeNs, row.Blake3)
	switch {
	case err != nil:
		return notHeld("it can't read the file: " + err.Error())
	case !same:
		return notHeld("the file on its disk changed since it was indexed")
	}
	return syncproto.HeldAnswer{Held: true}
}

// sameContent reports whether abs, described by fi, is a regular file that still
// holds the recorded content. The content is read only when the size matches and
// the time differs, or none is recorded.
func sameContent(fi fs.FileInfo, abs string, size, mtimeNs int64, digest []byte) (bool, error) {
	if !fi.Mode().IsRegular() || fi.Size() != size {
		return false, nil
	}
	if mtimeNs != 0 && fi.ModTime().UnixNano() == mtimeNs {
		return true, nil
	}
	actual, err := hashOnDisk(abs)
	return err == nil && bytes.Equal(actual, digest), err
}
