package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// dispositionBlocked is the verdict for a path which cannot be written. The
// sender is told to transfer it, and hears why when it does.
const dispositionBlocked = "blocked"

func (entry *sessionEntry) block(rel string, err error) {
	entry.disposition, entry.blocked = dispositionBlocked, fmt.Errorf("%s cannot be written: %w", rel, err)
}

// planStep is a step of the plan over some entries of a session.
type planStep func(context.Context, *peerSession, map[string]*sessionEntry) error

// pathByPath runs step for one path of the session at a time. An error of the
// file system costs the path it happened at, and any other ends the plan.
func (sess *peerSession) pathByPath(ctx context.Context, step planStep) error {
	for rel, entry := range sess.dispositions {
		err := step(ctx, sess, map[string]*sessionEntry{rel: entry})
		var file *fs.PathError
		var link *os.LinkError
		var call *os.SyscallError
		switch {
		case err == nil:
		case errors.As(err, &file), errors.As(err, &link), errors.As(err, &call):
			entry.block(rel, err)
		default:
			return err
		}
	}
	return nil
}

// clearTheWay moves aside what stands where a file of this session needs a
// folder, or needs its own place and finds a folder.
func (r *peerSyncRouter) clearTheWay(ctx context.Context, sess *peerSession, entries map[string]*sessionEntry) error {
	for rel, entry := range entries {
		if !materializesAtPath(entry.disposition) {
			continue
		}
		if err := r.clearPath(ctx, sess, rel, entry); err != nil {
			return err
		}
	}
	return nil
}

// gaveWay reports whether this machine once listed entry's content at rel, and a
// listed file of others now stands where the old file needs its place: below a
// folder at rel, or at the name of a folder above it.
func (r *peerSyncRouter) gaveWay(ctx context.Context, sess *peerSession, rel string, entry *sessionEntry) (bool, error) {
	replaced, err := r.replacedRows(ctx, sess, rel, entry)
	if err != nil || len(replaced) == 0 {
		return false, err
	}
	inTheWay, err := r.srv.store.ListPresentBelow(ctx, sess.volumeID, rel)
	if err != nil {
		return false, err
	}
	for above := path.Dir(rel); above != "."; above = path.Dir(above) {
		row, err := r.srv.store.GetByPath(ctx, sess.volumeID, above)
		if err != nil && !store.IsNotFound(err) {
			return false, err
		}
		if err == nil && row.Status == store.StatusPresent {
			inTheWay = append(inTheWay, row)
		}
	}
	return slices.ContainsFunc(inTheWay, func(row store.FileRow) bool {
		verdict, _ := r.dispositionForExisting(ctx, sess, row, entry)
		return verdict == syncproto.DispositionConflict
	}), nil
}

func (r *peerSyncRouter) clearPath(ctx context.Context, sess *peerSession, rel string, entry *sessionEntry) error {
	at := ""
	for part := range strings.SplitSeq(rel, "/") {
		at = path.Join(at, part)
		abs := filepath.Join(sess.volume.Path, at)
		info, err := os.Lstat(abs)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil
		case err != nil:
			return err
		case info.IsDir() && at == rel:
			return r.moveFolderAside(ctx, sess, at, entry)
		case info.Mode().IsRegular() && at != rel:
			return r.moveAside(ctx, sess, at, entry)
		case !info.IsDir() && !info.Mode().IsRegular():
			if target, err := os.Stat(abs); at == rel || err != nil || !target.IsDir() {
				return &fs.PathError{Op: "clear", Path: at, Err: errors.New("neither a file nor a folder")}
			}
		}
	}
	return nil
}

// moveFolderAside moves every file below the folder at rel aside and removes the
// folders which that leaves empty.
func (r *peerSyncRouter) moveFolderAside(ctx context.Context, sess *peerSession, rel string, entry *sessionEntry) error {
	var folders []string
	err := filepath.WalkDir(filepath.Join(sess.volume.Path, rel), func(abs string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir():
			folders = append(folders, abs)
		case d.Type().IsRegular():
			below, err := filepath.Rel(sess.volume.Path, abs)
			return cmp.Or(err, r.moveAside(ctx, sess, filepath.ToSlash(below), entry))
		}
		return nil
	})
	for _, folder := range slices.Backward(folders) {
		err = cmp.Or(err, os.Remove(folder))
	}
	return err
}

// moveAside takes the file at rel out of the way of entry. One which no row
// lists, or which is this sender's delivery and unchanged since, goes to the
// history, and any other is kept as a conflict.
func (r *peerSyncRouter) moveAside(ctx context.Context, sess *peerSession, rel string, entry *sessionEntry) error {
	ctx = context.WithoutCancel(ctx)
	abs := filepath.Join(sess.volume.Path, rel)
	row, err := r.srv.store.GetByPath(ctx, sess.volumeID, rel)
	if err != nil && !store.IsNotFound(err) {
		return err
	}
	if err == nil && row.Status == store.StatusPresent {
		state, err := rehashSource(abs, row.Blake3)
		if err != nil {
			return err
		}
		if verdict, _ := r.dispositionForExisting(ctx, sess, row, entry); state.drifted || verdict == syncproto.DispositionConflict {
			return r.keepAside(ctx, sess, rel, row)
		}
	}
	return r.moveToHistory(ctx, sess, rel)
}

// moveToHistory moves the file at rel into the history of this run and lists it
// there if it was listed: a machine may have freed it on this one's word.
func (r *peerSyncRouter) moveToHistory(ctx context.Context, sess *peerSession, rel string) error {
	row, unlisted := r.srv.store.GetByPath(ctx, sess.volumeID, rel)
	history, err := sess.freeHistoryPath(rel)
	if err != nil {
		return fmt.Errorf("find a place in the history for %s: %w", rel, err)
	}
	if err := r.unlistAndMove(ctx, sess, rel, history); err != nil {
		return err
	}
	if _, gone := os.Lstat(history); gone != nil || unlisted != nil || row.Status != store.StatusPresent {
		return nil
	}
	kept, err := filepath.Rel(sess.volume.Path, history)
	row.Path, row.FirstSeenRunID, row.LastSeenRunID = filepath.ToSlash(kept), sess.receiverRunID, sess.receiverRunID
	return cmp.Or(err, r.srv.store.RecordArrival(ctx, row, nil))
}

// keepAside keeps the listed file at rel as a conflict.
func (r *peerSyncRouter) keepAside(ctx context.Context, sess *peerSession, rel string, row store.FileRow) error {
	preserved, err := r.freeConflictPath(ctx, sess, rel)
	if err != nil {
		return err
	}
	listed := &sessionEntry{priorRow: &row}
	kept, err := r.conflictRowForPreStage(sess, rel, filepath.Join(sess.volume.Path, rel), preserved, listed)
	if err != nil {
		return err
	}
	return r.keepAsConflict(ctx, sess, rel, nil, kept, priorProvenance(listed.priorRow))
}
