package store

import (
	"errors"
	"fmt"
	"io"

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
