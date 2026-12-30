package agent

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// DeleteOptions shapes one Delete.
type DeleteOptions struct {
	// Paths name files and folders of the volume, as pathselect reads them.
	Paths    []string
	Operator string
	DryRun   bool
}

// DeleteReport is what Delete did, or with a dry run would do.
type DeleteReport struct {
	Deleted []DeletedHere
	// Left are the named files which stay.
	Left []LeftHere
	// Missed are the paths which name no file of the index.
	Missed []string
}

// DeletedHere is a deleted file and where the history of the folder has it,
// both relative to the volume. Kept is empty in a dry run.
type DeletedHere struct{ Path, Kept string }

// LeftHere is a named file which stays, and why.
type LeftHere struct{ Path, Why string }

// Delete deletes files from the folder of vol on a machine which others sync
// to, as a deletion does which one of them sends: each file goes to the history
// and its path is marked, so that every machine removes it.
func Delete(ctx context.Context, s *store.Store, vol *config.Volume, opts DeleteOptions) (rep DeleteReport, err error) {
	selectors, err := pathselect.Clean(opts.Paths)
	if err != nil {
		return rep, err
	}
	volume, err := hubFolder(ctx, s, vol)
	if err != nil {
		return rep, err
	}
	if !opts.DryRun {
		locks, err := lockForDelete(s, volume)
		if err != nil {
			return rep, err
		}
		defer closeAll(locks)
	}
	rows, missed, err := deletions.Named(ctx, s, volume.ID, selectors, func(path string) bool {
		return isReservedSyncDir(path) || vol.Ignored.Has(path)
	})
	rep.Missed = missed
	if err != nil || len(rows) == 0 {
		return rep, err
	}
	files := make([]store.AgreedFile, len(rows))
	for i, row := range rows {
		files[i] = store.AgreedFile{Path: row.Path, Blake3: row.Blake3}
	}
	return rep, deleteHere(ctx, s, vol, volume, files, opts, &rep)
}

// handleDelete implements POST /v1/sync/delete: a machine which syncs a volume to
// this one deletes files of it here.
func (r *peerSyncRouter) handleDelete(w http.ResponseWriter, req *http.Request) {
	var body syncproto.DeleteRequest
	if err := decodeJSON(w, req, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if caller := callerNodeName(req); caller != "" {
		body.Node = caller
	}
	rep, status, err := r.deleteAsked(req.Context(), body)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	var resp syncproto.DeleteResponse
	for _, file := range rep.Deleted {
		resp.Deleted = append(resp.Deleted, file.Path)
	}
	for _, file := range rep.Left {
		resp.Left = append(resp.Left, syncproto.LeftFile{Path: file.Path, Why: file.Why})
	}
	writeJSON(w, http.StatusOK, resp)
}

// deleteAsked is Delete for the files another machine names, which the audit
// trail records as its operator.
func (r *peerSyncRouter) deleteAsked(ctx context.Context, body syncproto.DeleteRequest) (rep DeleteReport, status int, err error) {
	files, err := validDeletions(body.Files)
	if err == nil {
		err = requireProtocol(body.ProtocolVersion, body.Node)
	}
	if err != nil || body.Node == "" {
		return rep, http.StatusBadRequest, cmp.Or(err, errors.New("node is required"))
	}
	vol, ok := r.srv.live.Get().Volumes[body.Volume]
	if !ok {
		return rep, http.StatusNotFound, fmt.Errorf("volume %q is not declared on this node", body.Volume)
	}
	if status, err := r.requireMode(ctx, vol); err != nil {
		return rep, status, err
	}
	s := r.srv.store
	volume, err := indexedFolder(ctx, s, vol)
	if err != nil {
		return rep, http.StatusConflict, fmt.Errorf("%w on that machine", err)
	}
	if !body.DryRun {
		locks, err := lockForDelete(s, volume)
		if err != nil {
			return rep, http.StatusConflict, err
		}
		defer closeAll(locks)
	}
	opts := DeleteOptions{Paths: body.Paths, Operator: body.Node, DryRun: body.DryRun}
	if err := deleteHere(ctx, s, vol, volume, files, opts, &rep); err != nil {
		return rep, http.StatusInternalServerError, err
	}
	return rep, http.StatusOK, nil
}

// deleteHere carries out the deletion of the chosen files on this machine, the
// hub, as one run.
func deleteHere(ctx context.Context, s *store.Store, vol *config.Volume, volume store.Volume, files []store.AgreedFile, opts DeleteOptions, rep *DeleteReport) (err error) {
	sess := &peerSession{volume: vol, volumeID: volume.ID}
	if !opts.DryRun {
		if sess.receiverRunID, err = beginDelete(ctx, s, volume); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, finishDelete(ctx, s, sess, *rep, err)) }()
		note := fmt.Sprintf("volume=%s paths=%q", volume.Name, opts.Paths)
		audit := store.RunAuditEntry{RunID: sess.receiverRunID, Transition: store.TransitionDelete, Operator: opts.Operator, Note: note}
		if err := s.AppendRunAudit(ctx, audit); err != nil {
			return err
		}
	}
	return deleteNamed(ctx, s, sess, files, opts.DryRun, rep)
}

// hubFolder is the volume row of vol, where this machine can delete from it.
func hubFolder(ctx context.Context, s *store.Store, vol *config.Volume) (store.Volume, error) {
	volume, err := indexedFolder(ctx, s, vol)
	if err != nil {
		return volume, err
	}
	receives, err := s.ReceivesSyncs(ctx, volume.ID)
	if err != nil {
		return volume, err
	}
	if !receives {
		return volume, fmt.Errorf("volume %q syncs to no other machine, and none syncs it to this one: delete the files as usual", vol.Name)
	}
	return volume, nil
}

// indexedFolder is the volume row of vol, where the indexed folder is there.
func indexedFolder(ctx context.Context, s *store.Store, vol *config.Volume) (store.Volume, error) {
	volume, err := s.GetVolumeByName(ctx, vol.Name)
	if store.IsNotFound(err) {
		return volume, fmt.Errorf("volume %q has no index rows; run `squirrel index %[1]s` first", vol.Name)
	}
	if err != nil {
		return volume, err
	}
	if volume.Path != vol.Path {
		return volume, volmark.MovedError(vol.Name, volume.Path, vol.Path)
	}
	if err := volmark.Validate(vol.Path, vol.Name); err != nil {
		return volume, fmt.Errorf("delete from %s refused: %w at %s; mount its disk, or, if it is mounted, run `squirrel index %[1]s`",
			vol.Name, err, vol.Path)
	}
	return volume, nil
}

// lockForDelete keeps offloads, restores, index runs and syncs off the folder.
func lockForDelete(s *store.Store, volume store.Volume) ([]io.Closer, error) {
	offload, err := s.LockOffload(volume.ID)
	if err != nil {
		return nil, fmt.Errorf("delete from %s refused: %w", volume.Name, err)
	}
	folder, err := s.LockVolume(volume.ID)
	if err != nil {
		_ = offload.Close()
		return nil, fmt.Errorf("delete from %s refused, %w: an index run or a sync is writing into it; run the command again in a moment", volume.Name, err)
	}
	return []io.Closer{offload, folder}, nil
}

func closeAll(locks []io.Closer) {
	for _, lock := range locks {
		_ = lock.Close()
	}
}

func beginDelete(ctx context.Context, s *store.Store, volume store.Volume) (int64, error) {
	runID, blocker, err := s.BeginDeleteRunIfClear(ctx, volume.ID)
	if err != nil {
		return 0, fmt.Errorf("begin the deletion: %w", err)
	}
	if blocker != nil {
		return 0, fmt.Errorf("delete from %s refused: %s run %d is already running (started %s); if its process is gone, run `squirrel runs fail %d`",
			volume.Name, blocker.Kind, blocker.ID, time.Unix(0, blocker.StartedAtNs).UTC().Format(time.RFC3339), blocker.ID)
	}
	return runID, nil
}

func deleteNamed(ctx context.Context, s *store.Store, sess *peerSession, files []store.AgreedFile, dryRun bool, rep *DeleteReport) error {
	router := &peerSyncRouter{srv: &Server{store: s}}
	disk := deletions.NewDisk(sess.volume.Path)
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		deleted, err := router.deleteFile(ctx, sess, disk, file, dryRun)
		if err != nil {
			return fmt.Errorf("delete %q: %w", file.Path, err)
		}
		if deleted {
			rep.Deleted = append(rep.Deleted, DeletedHere{Path: file.Path, Kept: sess.deleted[hex.EncodeToString(file.Blake3)]})
			continue
		}
		why, err := whyKept(ctx, s, sess, file)
		if err != nil {
			return err
		}
		rep.Left = append(rep.Left, LeftHere{Path: file.Path, Why: why})
	}
	return nil
}

// whyKept says why deleteFile left the file where it is.
func whyKept(ctx context.Context, s *store.Store, sess *peerSession, file store.AgreedFile) (string, error) {
	row, err := s.GetByPath(ctx, sess.volumeID, file.Path)
	switch {
	case sess.volume.Ignored.Has(file.Path):
		return "its name is ignored", nil
	case store.IsNotFound(err):
		return "the index has no such file", nil
	case err != nil:
		return "", err
	case !bytesEqual(row.Blake3, file.Blake3):
		return "it is another version", nil
	case row.Status != store.StatusPresent:
		return "it is " + row.Status + ", so there is no file to delete", nil
	}
	return "it can't be read or isn't the listed file any more; run `squirrel index` and try again", nil
}

func finishDelete(ctx context.Context, s *store.Store, sess *peerSession, rep DeleteReport, failed error) error {
	status, message := store.RunStatusSuccess, ""
	switch {
	case failed != nil && ctx.Err() != nil:
		status, message = store.RunStatusAborted, failed.Error()
	case failed != nil:
		status, message = store.RunStatusFailed, failed.Error()
	case len(rep.Left) > 0:
		status = store.RunStatusPartial
	}
	ctx = context.WithoutCancel(ctx)
	digests := s.FillUnknownFolderHashes(ctx, sess.volumeID, sess.receiverRunID)
	n := int64(len(rep.Deleted))
	return errors.Join(digests, s.FinishRunChanged(ctx, sess.receiverRunID, status, message, n, n))
}
