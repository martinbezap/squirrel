package store

import (
	"errors"
	"fmt"
	"io"
)

// ErrVolumeLocked reports that another holder writes a volume's folder.
var ErrVolumeLocked = errors.New("the folder is in use")

// LockVolume reserves a volume's folder, and the files listed for it, for one
// writer: an index run, a received sync or a fetch. It holds until the returned
// lock is closed or the process ends, and returns ErrVolumeLocked at once where
// the folder is held.
func (s *Store) LockVolume(volumeID int64) (io.Closer, error) {
	lock, held, err := s.lockBeside(fmt.Sprintf("folder-%d", volumeID), false)
	if err != nil {
		return nil, fmt.Errorf("take the folder lock: %w", err)
	}
	if held {
		return nil, ErrVolumeLocked
	}
	return lock, nil
}
