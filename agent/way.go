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
		if err := r.clearPath(ctx, sess, rel); err != nil {
			return err
		}
	}
	return nil
}

func (r *peerSyncRouter) clearPath(ctx context.Context, sess *peerSession, rel string) error {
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
			return r.moveFolderAside(ctx, sess, at)
		case info.Mode().IsRegular() && at != rel:
			return r.moveAside(ctx, sess, at)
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
func (r *peerSyncRouter) moveFolderAside(ctx context.Context, sess *peerSession, rel string) error {
	var folders []string
	err := filepath.WalkDir(filepath.Join(sess.volume.Path, rel), func(abs string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir():
			folders = append(folders, abs)
		case d.Type().IsRegular():
			below, err := filepath.Rel(sess.volume.Path, abs)
			return cmp.Or(err, r.moveAside(ctx, sess, filepath.ToSlash(below)))
		}
		return nil
	})
	for _, folder := range slices.Backward(folders) {
		err = cmp.Or(err, os.Remove(folder))
	}
	return err
}

// moveAside takes the file at rel out of the way, into the history.
func (r *peerSyncRouter) moveAside(ctx context.Context, sess *peerSession, rel string) error {
	ctx = context.WithoutCancel(ctx)
	row, err := r.srv.store.GetByPath(ctx, sess.volumeID, rel)
	if err != nil && !store.IsNotFound(err) {
		return err
	}
	var found foundFile
	if err == nil && row.Status == store.StatusPresent {
		if found, err = readSource(filepath.Join(sess.volume.Path, rel), row.Blake3); err != nil {
			return err
		}
	}
	_, err = r.moveToHistory(ctx, sess, rel, found)
	return err
}

// moveToHistory moves the file at rel into the history of this run and lists it
// there if it was listed, with the content that was found: a machine may have
// freed it on this one's word. kept is its path there, and empty where nothing is
// listed.
func (r *peerSyncRouter) moveToHistory(ctx context.Context, sess *peerSession, rel string, found foundFile) (kept string, err error) {
	row, unlisted := r.srv.store.GetByPath(ctx, sess.volumeID, rel)
	history, err := sess.freeHistoryPath(rel)
	if err != nil {
		return "", fmt.Errorf("find a place in the history for %s: %w", rel, err)
	}
	if err := r.unlistAndMove(ctx, sess, rel, history); err != nil {
		return "", err
	}
	if _, gone := os.Lstat(history); gone != nil || unlisted != nil || row.Status != store.StatusPresent {
		return "", nil
	}
	if kept, err = filepath.Rel(sess.volume.Path, history); err != nil {
		return "", err
	}
	kept = filepath.ToSlash(kept)
	if found.drifted {
		row = sess.foundRow(rel, found)
	}
	row.Path, row.FirstSeenRunID, row.LastSeenRunID = kept, sess.receiverRunID, sess.receiverRunID
	return kept, r.srv.store.RecordArrival(ctx, row, nil)
}
