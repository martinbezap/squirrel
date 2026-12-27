package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

func (sess *peerSession) incomingDir() string {
	return index.IncomingDir(sess.volume.Path, sess.receiverRunID)
}

// createTemp creates the temporary file of a write into dstDir: in the incoming
// folder, or in dstDir itself where that lies on another device, such as a
// mounted disk, which a rename from the incoming folder cannot reach.
func createTemp(incoming, dstDir, pattern string) (*os.File, error) {
	if err := os.MkdirAll(incoming, 0o755); err != nil {
		return nil, err
	}
	same, err := sameDevice(incoming, dstDir)
	if err != nil {
		return nil, err
	}
	if !same {
		return os.CreateTemp(dstDir, pattern)
	}
	return os.CreateTemp(incoming, pattern)
}

// placement calls rename once what stands at the destination may be replaced.
type placement func(rename func() error) error

// publishTemp renames the finished temporary file onto dstAbs as place allows.
// Two mounts of one device refuse that rename too, and the file is then copied
// over, through a temporary file beside dstAbs.
func publishTemp(tmpPath, dstAbs string, mtimeNs int64, place placement) error {
	var renamed error
	err := place(func() error {
		renamed = os.Rename(tmpPath, dstAbs)
		return renamed
	})
	if isCrossDevice(renamed) {
		if err = copyFileToPath(tmpPath, dstAbs, filepath.Dir(dstAbs), mtimeNs, nil, place); err == nil {
			err = os.Remove(tmpPath)
		}
	}
	if err != nil {
		return fmt.Errorf("rename temp: %w", err)
	}
	return nil
}

// placeAt is how the sender's version of rel is put into its place and listed: a
// file there with other content is an edit on this machine and is kept as a
// conflict first.
// One with the sender's content is replaced too, for the time the index records,
// and looked at again if it was written to while it was hashed.
func (r *peerSyncRouter) placeAt(ctx context.Context, sess *peerSession, rel string) placement {
	ctx = context.WithoutCancel(ctx)
	abs, entry := filepath.Join(sess.volume.Path, rel), sess.dispositions[rel]
	return func(rename func() error) error {
		sess.placeMu.Lock()
		defer sess.placeMu.Unlock()
		for {
			info, err := os.Lstat(abs)
			if errors.Is(err, os.ErrNotExist) {
				return r.land(ctx, sess, rel, rename)
			}
			if err != nil || !info.Mode().IsRegular() {
				return cmp.Or(err, fmt.Errorf("%s is not a file here", rel))
			}
			digest, size, err := rehashOnDisk(abs)
			now, gone := os.Lstat(abs)
			switch equal := bytesEqual(digest, entry.blake3); {
			case gone != nil || equal && (now.Size() != info.Size() || !now.ModTime().Equal(info.ModTime())):
				continue
			case err != nil:
				return err
			case equal:
				return r.land(ctx, sess, rel, rename)
			}
			if same, err := sameDevice(filepath.Dir(abs), sess.volume.Path); err != nil || !same {
				return cmp.Or(err, fmt.Errorf("%s was edited here and lies on another disk than %s: move it away and sync again", rel, ConflictsDirName))
			}
			row := sess.row("", entry)
			row.Blake3, row.SizeBytes, row.MtimeNs = digest, size, info.ModTime().UnixNano()
			if row.Path, err = r.freeConflictPath(ctx, sess, rel); err != nil {
				return err
			}
			if err := r.keepAsConflict(ctx, sess, rel, entry.blake3, row, nil); err != nil {
				return err
			}
		}
	}
}

// freeConflictPath is conflictPath, numbered where an earlier copy of this run
// has the name, and in another run folder where a file takes a folder's place.
func (r *peerSyncRouter) freeConflictPath(ctx context.Context, sess *peerSession, path string) (string, error) {
	first := sess.conflictPath(path)
	free := first
	for n := 2; ; n++ {
		_, onDisk := os.Lstat(filepath.Join(sess.volume.Path, free))
		_, listed := r.srv.store.GetByPath(ctx, sess.volumeID, free)
		if errors.Is(onDisk, os.ErrNotExist) && store.IsNotFound(listed) {
			return free, nil
		}
		if errors.Is(onDisk, syscall.ENOTDIR) && n < 100 {
			first = fmt.Sprintf("%s/run-%d-%d/%s", ConflictsDirName, sess.receiverRunID, n, path)
		} else if onDisk != nil && listed != nil {
			return "", errors.Join(onDisk, listed)
		}
		free = first + "~" + strconv.Itoa(n)
	}
}

// removeIncoming removes an incoming folder, and the staging directory once it
// is empty.
func removeIncoming(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	staging := filepath.Dir(dir)
	if info, err := os.Lstat(staging); err == nil && info.IsDir() {
		_ = os.Remove(staging)
	}
	return nil
}

func (r *peerSyncRouter) release(sess *peerSession) {
	r.discardIncoming(sess)
	r.releaseVolumeLock(sess.volumeID)
}

func (r *peerSyncRouter) discardIncoming(sess *peerSession) {
	if err := removeIncoming(sess.incomingDir()); err != nil {
		r.srv.cfg.Logger.Warn("sync.incoming.remove_failed", "run_id", sess.receiverRunID, "err", err.Error())
	}
}

// removeLeftoverIncoming removes the incoming folders of the runs a killed agent
// left behind. It runs before the first request, after the caller has ended
// those runs.
func (s *Server) removeLeftoverIncoming(ctx context.Context) {
	for name, vol := range s.live.Get().Volumes {
		if err := s.removeLeftoverIncomingOf(ctx, name, vol.Path); err != nil {
			s.cfg.Logger.Warn("sync.incoming.remove_failed", "volume", name, "err", err.Error())
		}
	}
}

func (s *Server) removeLeftoverIncomingOf(ctx context.Context, name, root string) error {
	v, err := s.store.GetVolumeByName(ctx, name)
	if store.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Join(root, StagingDirName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		dir := filepath.Join(root, StagingDirName, e.Name())
		run, received, err := index.ReceivedRun(ctx, s.store, v.ID, root, dir)
		if err != nil {
			return err
		}
		if !e.IsDir() || !received || run.Status == store.RunStatusRunning {
			continue
		}
		if err := removeIncoming(dir); err != nil {
			return err
		}
		s.cfg.Logger.Info("sync.incoming.removed", "volume", name, "run_id", run.ID)
	}
	return nil
}
