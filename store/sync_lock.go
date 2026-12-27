package store

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/zeebo/blake3"
)

// ErrSyncLocked reports that another holder has the volume's tree on the
// destination.
var ErrSyncLocked = errors.New("a sync of this volume to this destination holds its lock")

// LockSync reserves a volume's tree on a destination until the returned lock
// is closed or the process ends, however it ends: a sync holds it while it
// works, and a verify pass while it takes a copy back. It returns ErrSyncLocked
// at once where the tree is held.
//
// The lock file is named after a hash of the two names, with a "/" between
// them, which neither can hold.
func (s *Store) LockSync(volume, destination string) (io.Closer, error) {
	pair := blake3.Sum256([]byte(volume + "/" + destination))
	lock, held, err := s.lockBeside(fmt.Sprintf("sync-%x", pair[:8]), false)
	if err != nil {
		return nil, fmt.Errorf("take the sync lock of %q at %q: %w", volume, destination, err)
	}
	if held {
		return nil, ErrSyncLocked
	}
	return lock, nil
}

// shareWait outlasts a probe, which holds the lock of working syncs alone for a
// moment. probeWait does the same for a second probe.
const (
	shareWait    = time.Second
	probeWait    = 20 * time.Millisecond
	syncingRetry = 2 * time.Millisecond
)

// ShareSyncing marks that a sync works on this index, until the returned lock
// is closed or the process ends, however it ends. Any number of syncs hold it
// together.
func (s *Store) ShareSyncing() (io.Closer, error) {
	return s.lockSyncing(true, shareWait)
}

// NoSyncWorks reports that no sync of any process holds that mark. It reports
// false where that can't be told.
func (s *Store) NoSyncWorks() bool {
	lock, err := s.lockSyncing(false, probeWait)
	if err != nil {
		return false
	}
	_ = lock.Close()
	return true
}

func (s *Store) lockSyncing(shared bool, wait time.Duration) (io.Closer, error) {
	database, err := filepath.EvalSymlinks(s.path)
	if err != nil {
		return nil, fmt.Errorf("resolve the database path: %w", err)
	}
	for giveUp := time.Now().Add(wait); ; time.Sleep(syncingRetry) {
		lock, held, err := lockFile(database+".syncing.lock", shared)
		switch {
		case err != nil:
			return nil, fmt.Errorf("take the lock of working syncs: %w", err)
		case !held:
			return lock, nil
		case time.Now().After(giveUp):
			return nil, errors.New("the lock of working syncs is held")
		}
	}
}
