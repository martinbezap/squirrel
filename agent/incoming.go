package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// incomingDir holds the temporary files of what the session receives.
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

func sameDevice(a, b string) (bool, error) {
	first, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	second, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return first.Sys().(*syscall.Stat_t).Dev == second.Sys().(*syscall.Stat_t).Dev, nil
}

// publishTemp renames the finished temporary file onto dstAbs. Two mounts of one
// device refuse that rename too, and the file is then copied over, through a
// temporary file beside dstAbs.
func publishTemp(tmpPath, dstAbs string, mtimeNs int64) error {
	err := os.Rename(tmpPath, dstAbs)
	if errors.Is(err, syscall.EXDEV) {
		if err = copyFileToPath(tmpPath, dstAbs, filepath.Dir(dstAbs), mtimeNs); err == nil {
			err = os.Remove(tmpPath)
		}
	}
	if err != nil {
		return fmt.Errorf("rename temp: %w", err)
	}
	return nil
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

// release removes what the session left in its incoming folder and frees its
// volume.
func (r *peerSyncRouter) release(sess *peerSession) {
	if err := removeIncoming(sess.incomingDir()); err != nil {
		r.srv.cfg.Logger.Warn("sync.incoming.remove_failed", "run_id", sess.receiverRunID, "err", err.Error())
	}
	r.releaseVolumeLock(sess.volumeID)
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
