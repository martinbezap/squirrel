package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"syscall"

	"github.com/mbertschler/squirrel/store"
)

// historyToSend returns one file for each content of the folder's
// .squirrel-history that the destination has no copy of and that sending does
// not name. A file that is gone or holds other bytes by now is left out, with a
// warning.
func historyToSend(ctx context.Context, t pushTarget, rep *Report, volumeID int64, sending []store.PathDelta) ([]store.PathDelta, error) {
	files, err := t.store.ListHistoryFiles(ctx, volumeID)
	if err != nil || len(files) == 0 {
		return nil, err
	}
	ids := make([]int64, len(files))
	for i, f := range files {
		ids[i] = f.ContentID
	}
	taken, err := t.store.ContentsRecordedOn(ctx, t.dest.Name, ids)
	if err != nil {
		return nil, err
	}
	for _, d := range sending {
		if d.Status == store.StatusPresent {
			taken[d.ContentID] = true
		}
	}
	var out, changed []store.PathDelta
	for _, f := range files {
		switch {
		case taken[f.ContentID]:
		case noLongerHolds(filepath.Join(t.vol.Path, filepath.FromSlash(f.Path)), f):
			changed = append(changed, f)
		default:
			taken[f.ContentID] = true
			out = append(out, f)
		}
	}
	warnChangedHistory(rep, t.vol.Name, changed, taken)
	return out, nil
}

// noLongerHolds reports whether the file at abs is certainly not the one f
// lists: it is gone, or reads as other bytes. A file that can't be read stays in
// the push, which fails on it as on any other.
func noLongerHolds(abs string, f store.PathDelta) bool {
	digest, err := hashLocalFile(abs)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
	}
	return !bytes.Equal(digest, f.Blake3)
}

// warnChangedHistory names the history files whose content no other file of the
// history could stand in for.
func warnChangedHistory(rep *Report, volume string, changed []store.PathDelta, sent map[int64]bool) {
	var lost []string
	for _, f := range changed {
		if !sent[f.ContentID] {
			sent[f.ContentID] = true
			lost = append(lost, f.Path)
		}
	}
	if len(lost) > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("%d version(s) of the history are gone or changed on disk, so they were not sent, such as %s; `squirrel index %s` lists what is there now",
			len(lost), Printable(lost[0]), volume))
	}
}
