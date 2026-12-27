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
	"strconv"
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
		case info.IsDir() && at == rel, info.Mode().IsRegular() && at != rel:
			spelled, err := spelledOnDisk(sess.volume.Path, at)
			if err != nil || info.IsDir() {
				return cmp.Or(err, r.moveFolderAside(ctx, sess, spelled, entry))
			}
			return r.moveAside(ctx, sess, spelled, entry)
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
	history := filepath.Join(sess.volume.Path, HistoryDirName, "run-"+strconv.FormatInt(sess.receiverRunID, 10), rel)
	if err := os.MkdirAll(filepath.Dir(history), 0o755); err != nil {
		return err
	}
	return r.unlistAndMove(ctx, sess, rel, history)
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

// spelledOnDisk is rel as the folders spell it. A file system which ignores case
// finds a file under other spellings too, which no row of it has.
func spelledOnDisk(root, rel string) (string, error) {
	spelled := ""
	for part := range strings.SplitSeq(rel, "/") {
		names, err := os.ReadDir(filepath.Join(root, spelled))
		if err != nil {
			return "", err
		}
		if !slices.ContainsFunc(names, func(e fs.DirEntry) bool { return e.Name() == part }) {
			if i := slices.IndexFunc(names, func(e fs.DirEntry) bool { return strings.EqualFold(e.Name(), part) }); i >= 0 {
				part = names[i].Name()
			}
		}
		spelled = path.Join(spelled, part)
	}
	return spelled, nil
}
