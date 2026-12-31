package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"github.com/zeebo/blake3"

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
	freeing, err := r.srv.store.HasLiveRun(ctx, store.RunKindOffload, v.ID, "")
	if err != nil {
		return nil, err
	}
	if freeing {
		return slices.Repeat([]syncproto.HeldAnswer{notHeld(syncproto.HeldWhyFreeing)}, len(body.Files)), nil
	}
	if err := r.requireFolder(ctx, v, root.Name()); err != nil {
		return nil, err
	}
	check := heldOnDisk
	if body.Read {
		check = func(root *os.Root, row store.FileRow) syncproto.HeldAnswer {
			return r.heldAfterRead(ctx, body.Volume, root, row)
		}
	}
	return r.heldByIndex(ctx, v.ID, body, digests, root, check)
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

// diskCheck answers whether the file of an index row is still good on disk.
type diskCheck func(root *os.Root, row store.FileRow) syncproto.HeldAnswer

func (r *peerSyncRouter) heldByIndex(ctx context.Context, volumeID int64, body syncproto.HeldRequest, digests [][]byte, root *os.Root, check diskCheck) ([]syncproto.HeldAnswer, error) {
	answers := make([]syncproto.HeldAnswer, len(body.Files))
	for i, f := range body.Files {
		if body.NotWrittenOver {
			over, err := r.srv.store.WrittenOver(ctx, volumeID, f.Path, digests[i])
			if err != nil {
				return nil, err
			}
			if over {
				answers[i] = notHeld(syncproto.HeldWhyWrittenOver)
				continue
			}
		}
		row, err := r.srv.store.GetByPath(ctx, volumeID, f.Path)
		switch {
		case store.IsNotFound(err):
			answers[i] = notHeld(syncproto.HeldWhyNoFile)
			switch fi, err := root.Lstat(f.Path); {
			case err == nil && fi.IsDir():
				answers[i] = notHeld(syncproto.HeldWhyFolder)
			case err != nil && !errors.Is(err, fs.ErrNotExist):
				answers[i] = notHeld("it can't look at the path: " + err.Error())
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
			answers[i] = check(root, row)
		}
		if !answers[i].Held {
			elsewhere, err := r.heldElsewhere(ctx, volumeID, f.Path, digests[i], root, check)
			if err != nil {
				return nil, fmt.Errorf("look for %s elsewhere: %w", f.Path, err)
			}
			if elsewhere.Held {
				answers[i] = notHeld(syncproto.HeldWhyMoved)
			} else if body.Read && elsewhere.Why != "" {
				answers[i] = elsewhere
			}
		}
	}
	return answers, nil
}

// heldElsewhere reports whether another path of the volume than except holds the
// content, as indexed and on disk. If the index lists such paths and none is good,
// Why is about one of them.
func (r *peerSyncRouter) heldElsewhere(ctx context.Context, volumeID int64, except string, digest []byte, root *os.Root, check diskCheck) (syncproto.HeldAnswer, error) {
	rows, err := r.srv.store.ListCopies(ctx, volumeID, digest)
	var answer syncproto.HeldAnswer
	if err != nil {
		return answer, err
	}
	for _, row := range rows {
		if row.Path == except {
			continue
		}
		if answer = check(root, row); answer.Held {
			return answer, nil
		}
		answer.Why = row.Path + ": " + answer.Why
	}
	return answer, nil
}

func notHeld(why string) syncproto.HeldAnswer {
	return syncproto.HeldAnswer{Why: why}
}

// heldOnDisk compares the file on disk with its index row.
func heldOnDisk(root *os.Root, row store.FileRow) syncproto.HeldAnswer {
	differs, err := compareOnDisk(root, row)
	switch {
	case err != nil:
		return notHeld(err.Error())
	case differs != "":
		return notHeld(differs)
	}
	return syncproto.HeldAnswer{Held: true}
}

// compareOnDisk says how the file on disk differs from its index row, and is
// empty where it is still good. It fails where the disk doesn't tell.
func compareOnDisk(root *os.Root, row store.FileRow) (differs string, err error) {
	fi, err := root.Lstat(row.Path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "the file is gone from its disk", nil
	case err != nil:
		return "", fmt.Errorf("it can't look at the file: %w", err)
	}
	same, err := sameContent(fi, filepath.Join(root.Name(), row.Path), row.SizeBytes, row.MtimeNs, row.Blake3)
	switch {
	case err != nil:
		return "", fmt.Errorf("it can't read the file: %w", err)
	case !same:
		return "the file on its disk changed since it was indexed", nil
	}
	return "", nil
}

// heldAfterRead is heldOnDisk for a peer that gives up its own copy: it also reads
// the file in full. The log names a file that is damaged or can't be read, and the
// next full index finds it too.
func (r *peerSyncRouter) heldAfterRead(ctx context.Context, volume string, root *os.Root, row store.FileRow) syncproto.HeldAnswer {
	answer := heldOnDisk(root, row)
	if !answer.Held {
		return answer
	}
	digest, err := readUnchanged(ctx, root, row.Path)
	switch {
	case err != nil:
		answer = notHeld("it can't read the file: " + err.Error())
	case !bytes.Equal(digest, row.Blake3):
		answer = notHeld("the file is damaged: its size and time are those of the index, and its content is not")
	default:
		return answer
	}
	if ctx.Err() == nil {
		r.srv.cfg.Logger.Warn("sync.held.no_good_copy", "volume", volume, "path", row.Path, "why", answer.Why)
	}
	return answer
}

// readUnchanged is the BLAKE3 of the file at rel. It fails where the file changed
// while it was read, and stops when ctx ends.
func readUnchanged(ctx context.Context, root *os.Root, rel string) ([]byte, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	defer context.AfterFunc(ctx, func() { _ = f.Close() })()
	before, err := f.Stat()
	if err != nil {
		return nil, err
	}
	h := blake3.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, cmp.Or(ctx.Err(), err)
	}
	after, err := root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return nil, errors.New("it changed meanwhile")
	}
	return h.Sum(nil), nil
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
