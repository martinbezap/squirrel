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

	"github.com/mbertschler/squirrel/sqlitefiles"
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
		switch err := step(ctx, sess, map[string]*sessionEntry{rel: entry}); {
		case err == nil:
		case ofOneFile(err):
			entry.block(rel, err)
		default:
			return err
		}
	}
	return nil
}

// ofOneFile reports whether err is one of the file system, which costs the one
// file it happened at.
func ofOneFile(err error) bool {
	var file *fs.PathError
	var link *os.LinkError
	var call *os.SyscallError
	return errors.As(err, &file) || errors.As(err, &link) || errors.As(err, &call)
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

// listUnlisted lists each file which stands where one of this session goes and
// which no index run has seen, and decides about the path again. Where the disk
// takes the path for another spelling of a listed one, the file there goes to the
// history.
func (r *peerSyncRouter) listUnlisted(ctx context.Context, sess *peerSession, entries map[string]*sessionEntry) error {
	ctx = context.WithoutCancel(ctx)
	for rel, entry := range entries {
		if entry.disposition != syncproto.DispositionTransfer && entry.disposition != syncproto.DispositionCopyFromExisting {
			continue
		}
		found, err := readFound(filepath.Join(sess.volume.Path, rel))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		respelled, err := r.listedRespelled(ctx, sess, rel, found)
		if err != nil {
			return err
		}
		if respelled {
			if _, err := r.moveToHistory(ctx, sess, rel, found); err != nil {
				return err
			}
			continue
		}
		if err := r.srv.store.RecordArrival(ctx, sess.foundRow(rel, found), nil); err != nil {
			return fmt.Errorf("list the file at %s: %w", rel, err)
		}
		entry.copyFromPath = ""
		if entry.disposition, err = r.classify(ctx, sess, rel, entry); err != nil {
			return err
		}
	}
	return nil
}

// listedRespelled reports whether the file found at rel is one that the index
// lists in another spelling of rel.
func (r *peerSyncRouter) listedRespelled(ctx context.Context, sess *peerSession, rel string, found foundFile) (bool, error) {
	rows, err := r.srv.store.ListPresentByContent(ctx, sess.volumeID, found.digest)
	if err != nil {
		return false, err
	}
	here, err := os.Lstat(filepath.Join(sess.volume.Path, rel))
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(rows, func(row store.FileRow) bool {
		listed, err := os.Lstat(filepath.Join(sess.volume.Path, row.Path))
		return err == nil && sameName(rel)(row.Path) && os.SameFile(here, listed)
	}), nil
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
	history, err := sess.freeHistoryPath(rel)
	if err != nil {
		return "", fmt.Errorf("find a place in the history for %s: %w", rel, err)
	}
	return r.moveListed(ctx, sess, rel, history, found)
}

// moveListed is moveToHistory to any free path, dstAbs.
func (r *peerSyncRouter) moveListed(ctx context.Context, sess *peerSession, rel, dstAbs string, found foundFile) (kept string, err error) {
	row, unlisted := r.srv.store.GetByPath(ctx, sess.volumeID, rel)
	if err := r.unlistAndMove(ctx, sess, rel, dstAbs); err != nil {
		return "", err
	}
	if _, gone := os.Lstat(dstAbs); gone != nil || unlisted != nil || row.Status != store.StatusPresent {
		return "", nil
	}
	if kept, err = filepath.Rel(sess.volume.Path, dstAbs); err != nil {
		return "", err
	}
	kept = filepath.ToSlash(kept)
	if found.drifted {
		row = sess.foundRow(rel, found)
	}
	row.Path, row.FirstSeenRunID, row.LastSeenRunID = kept, sess.receiverRunID, sess.receiverRunID
	return kept, r.srv.store.RecordArrival(ctx, row, nil)
}

// makeWay moves the file at rel to the name which the plan gave it, beside the
// version which returns, once in a session. Damaged bytes go to the history, and
// so do bytes which lie at that name already. It first records the version which
// leaves as deleted, so that the record of the returning one turns it into "put
// back", which this machine's syncs tell its own hubs.
func (r *peerSyncRouter) makeWay(ctx context.Context, sess *peerSession, rel string) error {
	entry := sess.dispositions[rel]
	abs, beside := filepath.Join(sess.volume.Path, rel), filepath.Join(sess.volume.Path, entry.keptAs)
	found, err := readSource(abs, entry.priorRow.Blake3)
	if err != nil || bytesEqual(found.digest, entry.blake3) {
		return err
	}
	if err := sqlitefiles.InUse(abs, abs); err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	there, err := readFound(beside)
	toHistory := found.missing || entry.priorRow.DamagedInto(found.digest, found.size, found.mtimeNs) ||
		err == nil && bytesEqual(there.digest, found.digest)
	if !toHistory && !errors.Is(err, os.ErrNotExist) {
		return cmp.Or[error](err, &fs.PathError{Op: "move to", Path: entry.keptAs, Err: errTakenHere})
	}
	left := store.AgreedFile{Path: rel, Blake3: entry.priorRow.Blake3}
	if err := r.srv.store.MarkDeleted(ctx, sess.volumeID, sess.receiverRunID, left); err != nil {
		return err
	}
	entry.mode = found.mode
	if toHistory {
		_, err = r.moveToHistory(ctx, sess, rel, found)
	} else {
		_, err = r.moveListed(ctx, sess, rel, beside, found)
	}
	entry.restores = err != nil
	return err
}
