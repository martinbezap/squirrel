package agent

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// handleFiles implements POST /v1/sync/files: what this node holds of a volume,
// for a node which restores from it.
func (r *peerSyncRouter) handleFiles(w http.ResponseWriter, req *http.Request) {
	var body syncproto.FilesRequest
	if err := decodeJSON(w, req, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if caller := callerNodeName(req); caller != "" {
		body.Node = caller
	}
	_, volumeID, status, err := r.servedVolume(req.Context(), body.Volume)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	resp, err := r.listFiles(req.Context(), volumeID, body.Node)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// servedVolume is a volume this node's config declares, with the id of its row,
// which is zero until the volume has one.
func (r *peerSyncRouter) servedVolume(ctx context.Context, name string) (*config.Volume, int64, int, error) {
	vol, ok := r.srv.live.Get().Volumes[name]
	if !ok {
		return nil, 0, http.StatusNotFound, fmt.Errorf("volume %q is not declared on this node", name)
	}
	v, err := r.srv.store.GetVolumeByName(ctx, name)
	if err != nil && !store.IsNotFound(err) {
		return nil, 0, http.StatusInternalServerError, fmt.Errorf("index of volume %q: %w", name, err)
	}
	return vol, v.ID, http.StatusOK, nil
}

func (r *peerSyncRouter) listFiles(ctx context.Context, volumeID int64, asker string) (syncproto.FilesResponse, error) {
	var resp syncproto.FilesResponse
	peer, err := r.srv.store.GetNodeByName(ctx, asker)
	if err != nil && !store.IsNotFound(err) {
		return resp, fmt.Errorf("look up node %q: %w", asker, err)
	}
	rows, err := r.srv.store.ListRestorableFrom(ctx, volumeID, peer.ID)
	if err != nil {
		return resp, err
	}
	if resp.Missing, err = r.srv.store.CountMissingFilesInVolume(ctx, volumeID); err != nil {
		return resp, err
	}
	resp.Files = make([]syncproto.FileEntry, len(rows))
	for i, f := range rows {
		resp.Files[i] = syncproto.FileEntry{Path: f.Path, Blake3Hex: hex.EncodeToString(f.Blake3),
			SizeBytes: f.SizeBytes, MtimeNs: f.MtimeNs, AskerRunID: f.PeerRunID}
	}
	return resp, nil
}

// handleFetch implements POST /v1/sync/fetch: the bytes of one content of a
// volume. The path they are read from comes from this node's index.
func (r *peerSyncRouter) handleFetch(w http.ResponseWriter, req *http.Request) {
	var body syncproto.FetchRequest
	if err := decodeJSON(w, req, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	digest, err := hex.DecodeString(body.Blake3Hex)
	if err != nil || len(digest) != 32 {
		writeError(w, http.StatusBadRequest, "blake3 must be 64 hex characters")
		return
	}
	vol, volumeID, status, err := r.servedVolume(req.Context(), body.Volume)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	f, size, err := r.openContent(req.Context(), vol, volumeID, digest)
	var none noGoodCopyError
	switch {
	case errors.As(err, &none):
		writeError(w, http.StatusGone, none.Error())
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
	default:
		defer func() { _ = f.Close() }()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		_, _ = io.CopyN(w, f, size)
	}
}

// noGoodCopyError says why this node can't send a content.
type noGoodCopyError string

func (e noGoodCopyError) Error() string { return string(e) }

// openContent opens the first present file of the volume with the digest which
// is still good on disk (see heldOnDisk), inside the volume's folder.
func (r *peerSyncRouter) openContent(ctx context.Context, vol *config.Volume, volumeID int64, digest []byte) (*os.File, int64, error) {
	rows, err := r.srv.store.ListPresentByContent(ctx, volumeID, digest)
	if err != nil {
		return nil, 0, err
	}
	root, err := os.OpenRoot(vol.Path)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = root.Close() }()
	why := noGoodCopyError("its index has no file with this content")
	for _, row := range rows {
		answer := heldOnDisk(root, row)
		if answer.Held {
			f, err := root.Open(row.Path)
			if err == nil {
				return f, row.SizeBytes, nil
			}
			answer.Why = "it can't open the file: " + err.Error()
		}
		why = noGoodCopyError(row.Path + ": " + answer.Why)
	}
	return nil, 0, why
}
