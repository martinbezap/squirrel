package agent

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// deleteAll carries out the deletions of the sender and answers each. A deleted file
// goes to the history. A dry run answers alone.
func (r *peerSyncRouter) deleteAll(ctx context.Context, sess *peerSession, files []syncproto.DeletedFile, dryRun bool) ([]syncproto.PlanDisposition, error) {
	named, err := validDeletions(files)
	if err != nil {
		return nil, err
	}
	disk := deletions.NewDisk(sess.volume.Path)
	answers := make([]syncproto.PlanDisposition, len(files))
	for i, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		deleted, err := r.deleteFile(ctx, sess, disk, named[i], dryRun)
		if err != nil {
			return nil, fmt.Errorf("delete %q: %w", f.Path, err)
		}
		answers[i] = syncproto.PlanDisposition{Path: f.Path, Blake3Hex: f.Blake3Hex, Disposition: syncproto.DispositionKept}
		if deleted {
			answers[i].Disposition = syncproto.DispositionDeleted
		}
	}
	return answers, nil
}

// validDeletions is files with their hashes decoded, once every path is safe.
func validDeletions(files []syncproto.DeletedFile) ([]store.AgreedFile, error) {
	out := make([]store.AgreedFile, len(files))
	for i, f := range files {
		if err := validateRelPath(f.Path); err != nil {
			return nil, fmt.Errorf("deletion of %q: %w", f.Path, err)
		}
		digest, err := hex.DecodeString(f.Blake3Hex)
		if err != nil || len(digest) != 32 {
			return nil, fmt.Errorf("deletion of %q: invalid blake3 hex %q", f.Path, f.Blake3Hex)
		}
		out[i] = store.AgreedFile{Path: f.Path, Blake3: digest}
	}
	return out, nil
}

// deleteFile reports whether file is deleted here now, or was before.
func (r *peerSyncRouter) deleteFile(ctx context.Context, sess *peerSession, disk *deletions.Disk, file store.AgreedFile, dryRun bool) (bool, error) {
	if sess.volume.Ignored.Has(file.Path) {
		return false, nil
	}
	row, err := r.srv.store.GetByPath(ctx, sess.volumeID, file.Path)
	if store.IsNotFound(err) {
		if at, err := disk.At(file.Path); err != nil || at.Exists {
			return false, ignoreFileError(err)
		}
		return r.deletedAlready(ctx, sess, file, dryRun)
	}
	if err != nil {
		return false, err
	}
	if row.Status != store.StatusPresent || !bytesEqual(row.Blake3, file.Blake3) {
		return false, nil
	}
	if there, err := disk.StillFile(file.Path); err != nil || !there || dryRun {
		return there, ignoreFileError(err)
	}
	ctx = context.WithoutCancel(ctx)
	found, err := readSource(filepath.Join(sess.volume.Path, file.Path), file.Blake3)
	if err != nil || found.missing || found.drifted {
		return false, ignoreFileError(err)
	}
	kept, err := r.moveToHistory(ctx, sess, file.Path, found)
	if err != nil || kept == "" {
		return false, err
	}
	if err := r.srv.store.MarkDeleted(ctx, sess.volumeID, sess.receiverRunID, file); err != nil {
		return false, err
	}
	disk.Removed(file.Path, sess.volume.Ignored)
	sess.rememberDeleted(file, kept)
	return true, nil
}

func (sess *peerSession) rememberDeleted(file store.AgreedFile, kept string) {
	if sess.deleted == nil {
		sess.deleted = map[string]string{}
	}
	sess.deleted[hex.EncodeToString(file.Blake3)] = kept
	sess.deletions++
}

// deletedAlready answers for a path without a file. One whose content left the path
// for the history counts as deleted from now on, as when a sync was cut after the
// move, or another file needed the place.
func (r *peerSyncRouter) deletedAlready(ctx context.Context, sess *peerSession, file store.AgreedFile, dryRun bool) (bool, error) {
	deleted, err := r.srv.store.KeepsDeleted(ctx, sess.volumeID, file.Path)
	if err != nil || deleted {
		return deleted, err
	}
	rows, err := r.srv.store.ListHistoryByPath(ctx, sess.volumeID, file.Path)
	if err != nil {
		return false, err
	}
	if _, had := findContent(rows, file.Blake3); !had {
		return false, nil
	}
	copies, err := r.srv.store.ListPresentByContent(ctx, sess.volumeID, file.Blake3)
	if err != nil || len(copies) == 0 || dryRun {
		return err == nil && len(copies) > 0, err
	}
	return true, r.srv.store.MarkDeleted(ctx, sess.volumeID, sess.receiverRunID, file)
}

// ignoreFileError is err, or nil where it is one of the file system, which costs the
// one file it is about.
func ignoreFileError(err error) error {
	if errors.As(err, new(*fs.PathError)) {
		return nil
	}
	return err
}

// deletedBefore reports whether the sender has an earlier version of a file which was
// deleted here, and whose content is still here. One it put back or edited since is a
// new file.
func (r *peerSyncRouter) deletedBefore(ctx context.Context, sess *peerSession, rel string, entry *sessionEntry, replaced []store.FileRow) (bool, error) {
	same, had := findContent(replaced, entry.blake3)
	if entry.agreedDeleted || !had || madeFrom(replaced, entry, same) {
		return false, nil
	}
	copies, err := r.srv.store.ListPresentByContent(ctx, sess.volumeID, entry.blake3)
	if err != nil || len(copies) == 0 {
		return false, err
	}
	return r.srv.store.KeepsDeleted(ctx, sess.volumeID, rel)
}
