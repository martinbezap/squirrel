package agent

import (
	"cmp"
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
	"github.com/mbertschler/squirrel/volmark"
)

// handleFiles implements POST /v1/sync/files: what this node holds of a volume,
// for a node which restores from it, or of some of its folders, for a node which
// syncs with it.
func (r *peerSyncRouter) handleFiles(w http.ResponseWriter, req *http.Request) {
	var body syncproto.FilesRequest
	if err := decodeJSON(w, req, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if caller := callerNodeName(req); caller != "" {
		body.Node = caller
	}
	if len(body.Folders) > 0 {
		r.handleFolders(w, req, body)
		return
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

// handleFolders answers a files request that names folders. It needs no session.
func (r *peerSyncRouter) handleFolders(w http.ResponseWriter, req *http.Request, body syncproto.FilesRequest) {
	if err := requireProtocol(body.ProtocolVersion, body.Node); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateFolders(body.Folders); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	vol, volumeID, status, err := r.servedVolume(req.Context(), body.Volume)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	if status, err := r.requireMode(req.Context(), vol); err != nil {
		writeError(w, status, err.Error())
		return
	}
	if err := r.requireFolder(req.Context(), store.Volume{ID: volumeID, Name: vol.Name}, vol.Path); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp, err := r.describeFolders(req.Context(), volumeID, body.Folders)
	resp.Mode, resp.MutableNames = vol.Mode.Name, vol.Mode.MutableNames
	if err == nil {
		resp.LastReceivedRun, resp.LastSentRun, err = r.lastRunWith(req.Context(), volumeID, body.Node)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// lastRunWith is the last sync of the volume which this machine received from the
// asker, by the number each of them gave it.
func (r *peerSyncRouter) lastRunWith(ctx context.Context, volumeID int64, asker string) (received, sent int64, err error) {
	node, err := r.srv.store.GetNodeByName(ctx, asker)
	if store.IsNotFound(err) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("look up node %q: %w", asker, err)
	}
	return r.srv.store.LatestReceivedRun(ctx, store.Peer{NodeID: node.ID, VolumeID: volumeID})
}

func validateFolders(folders []syncproto.KnownFolder) error {
	if len(folders) > syncproto.MaxFoldersPerRequest {
		return fmt.Errorf("the request names %d folders, and %d is the most", len(folders), syncproto.MaxFoldersPerRequest)
	}
	for _, f := range folders {
		if err := validateFolderPath(f.Path); err != nil {
			return fmt.Errorf("path %q: %w", f.Path, err)
		}
	}
	return nil
}

// describeFolders digests each folder and lists the present and the deleted files
// directly in those whose shallow hash isn't the known one.
func (r *peerSyncRouter) describeFolders(ctx context.Context, volumeID int64, folders []syncproto.KnownFolder) (syncproto.FilesResponse, error) {
	resp := syncproto.FilesResponse{Files: []syncproto.FileEntry{}}
	for _, known := range folders {
		digest, err := r.folderDigest(ctx, volumeID, known.Path)
		if err != nil {
			return resp, fmt.Errorf("folder %q: %w", known.Path, err)
		}
		resp.Folders = append(resp.Folders, digest)
		if !digest.Present || digest.ShallowHex != "" && digest.ShallowHex == known.KnownHex {
			continue
		}
		folder, err := r.srv.store.GetFolderByPath(ctx, volumeID, known.Path)
		if err != nil {
			return resp, fmt.Errorf("folder %q: %w", known.Path, err)
		}
		rows, err := r.srv.store.ListPresentFilesInFolder(ctx, folder.ID)
		if err != nil {
			return resp, err
		}
		for _, f := range rows {
			resp.Files = append(resp.Files, syncproto.FileEntry{Path: f.Path, Blake3Hex: hex.EncodeToString(f.Blake3), SizeBytes: f.SizeBytes, MtimeNs: f.MtimeNs})
		}
		deleted, err := r.srv.store.ListDeletedInFolder(ctx, volumeID, known.Path)
		if err != nil {
			return resp, err
		}
		for _, f := range deleted {
			resp.Deleted = append(resp.Deleted, syncproto.DeletedFile{Path: f.Path, Blake3Hex: hex.EncodeToString(f.Blake3)})
		}
	}
	return resp, nil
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
	deleted, err := r.srv.store.ListDeletedInVolume(ctx, volumeID)
	if err != nil {
		return resp, err
	}
	for _, f := range deleted {
		resp.Deleted = append(resp.Deleted, syncproto.DeletedFile{Path: f.Path, Blake3Hex: hex.EncodeToString(f.Blake3),
			SizeBytes: f.SizeBytes, MtimeNs: f.MtimeNs})
	}
	resp.LastReceivedRun, resp.LastSentRun, err = r.lastRunWith(ctx, volumeID, asker)
	return resp, err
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
	var unread unreadCopyError
	switch {
	case errors.As(err, &none):
		writeError(w, http.StatusGone, none.Error())
	case errors.As(err, &unread):
		writeError(w, http.StatusUnprocessableEntity, unread.Error())
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
	default:
		defer func() { _ = f.Close() }()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		_, _ = io.CopyN(w, f, size)
	}
}

// noGoodCopyError says why this node doesn't have a content: its index has no
// file with it, or every such file is gone or changed. The asker may give the
// content up on it.
type noGoodCopyError string

func (e noGoodCopyError) Error() string { return string(e) }

// unreadCopyError says why this node can't tell whether it has a content: a file
// with it couldn't be looked at, opened or read.
type unreadCopyError struct{ error }

// openContent opens the first present file of the volume with the digest which
// is still good on disk, inside the volume's folder. A folder without the volume's
// marker says nothing about the files that aren't in it: its disk may not be
// mounted.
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
	if len(rows) == 0 {
		return nil, 0, noGoodCopyError("its index has no file with this content")
	}
	var why noGoodCopyError
	var unread error
	for _, row := range rows {
		f, err := openGoodCopy(root, row)
		var none noGoodCopyError
		switch {
		case err == nil:
			return f, row.SizeBytes, nil
		case errors.As(err, &none):
			why = noGoodCopyError(row.Path + ": " + string(none))
		default:
			unread = unreadCopyError{fmt.Errorf("%s: %w", row.Path, err)}
		}
	}
	if err := volmark.Validate(vol.Path, vol.Name); err != nil {
		return nil, 0, fmt.Errorf("it can't tell whether it still has %s: %w; mount the disk of volume %q, or, if it is mounted, run `squirrel index %[3]s` on that machine",
			rows[0].Path, err, vol.Name)
	}
	return nil, 0, cmp.Or(unread, error(why))
}

// openGoodCopy opens the file of row where it is still good on disk. A
// noGoodCopyError says that it is gone or changed.
func openGoodCopy(root *os.Root, row store.FileRow) (*os.File, error) {
	differs, err := compareOnDisk(root, row)
	if err != nil {
		return nil, err
	}
	if differs != "" {
		return nil, noGoodCopyError(differs)
	}
	f, err := root.Open(row.Path)
	if err != nil {
		return nil, fmt.Errorf("it can't open the file: %w", err)
	}
	return f, nil
}
