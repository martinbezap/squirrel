package agent

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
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
	rows, missed, err := namedRows(ctx, s, volume.ID, selectors)
	rep.Missed = missed
	if err != nil || len(rows) == 0 {
		return rep, err
	}
	return rep, deleteHere(ctx, s, vol, volume, rows, opts, &rep)
}

// deleteHere carries out the deletion of the chosen rows on this machine, the
// hub, as one run.
func deleteHere(ctx context.Context, s *store.Store, vol *config.Volume, volume store.Volume, rows []store.FileRow, opts DeleteOptions, rep *DeleteReport) (err error) {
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
	return deleteRows(ctx, s, sess, rows, opts.DryRun, rep)
}

// hubFolder is the volume row of vol, where this machine can delete from it.
func hubFolder(ctx context.Context, s *store.Store, vol *config.Volume) (store.Volume, error) {
	volume, err := s.GetVolumeByName(ctx, vol.Name)
	if store.IsNotFound(err) {
		return volume, fmt.Errorf("volume %q has no index rows; run `squirrel index %[1]s` first", vol.Name)
	}
	if err != nil {
		return volume, err
	}
	receives, err := s.ReceivesSyncs(ctx, volume.ID)
	if err != nil {
		return volume, err
	}
	if !receives {
		return volume, fmt.Errorf("no other machine syncs volume %q to this one, so this machine is no hub for it: delete the files as usual, "+
			"which is enough, because the next sync passes it on", vol.Name)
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

// namedRows returns the live rows the selectors name, without those a sync
// leaves alone, and the selectors which name none.
func namedRows(ctx context.Context, s *store.Store, volumeID int64, selectors pathselect.Selectors) ([]store.FileRow, []string, error) {
	live, err := s.LoadVolumeIndex(ctx, volumeID)
	if err != nil {
		return nil, nil, err
	}
	selection := pathselect.Select(selectors)
	var rows []store.FileRow
	for path, row := range live {
		if !isReservedSyncDir(path) && !syncproto.StaysHere(path) && selection.Takes(path) {
			rows = append(rows, row)
		}
	}
	slices.SortFunc(rows, func(a, b store.FileRow) int { return cmp.Compare(a.Path, b.Path) })
	return rows, selection.Missed(), nil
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

func deleteRows(ctx context.Context, s *store.Store, sess *peerSession, rows []store.FileRow, dryRun bool, rep *DeleteReport) error {
	router := &peerSyncRouter{srv: &Server{store: s}}
	disk := deletions.NewDisk(sess.volume.Path)
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		deleted, err := router.deleteFile(ctx, sess, disk, store.AgreedFile{Path: row.Path, Blake3: row.Blake3}, dryRun)
		switch {
		case err != nil:
			return fmt.Errorf("delete %q: %w", row.Path, err)
		case deleted:
			rep.Deleted = append(rep.Deleted, DeletedHere{Path: row.Path, Kept: sess.deleted[hex.EncodeToString(row.Blake3)]})
		case row.Status != store.StatusPresent:
			rep.Left = append(rep.Left, LeftHere{Path: row.Path, Why: "it is " + row.Status + " here, so there is no file to delete"})
		default:
			rep.Left = append(rep.Left, LeftHere{Path: row.Path, Why: "it can't be read or isn't the listed file any more; run `squirrel index` and try again"})
		}
	}
	return nil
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
