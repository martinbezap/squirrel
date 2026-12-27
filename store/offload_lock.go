package store

import (
	"errors"
	"fmt"
	"io"
)

// ErrOffloadRunning reports that another holder has the folder's offload lock.
var ErrOffloadRunning = errors.New("an offload of this folder is already running, or a destination reset, which holds every folder")

// LockOffload reserves a volume's folder for one offload until the returned
// lock is closed or the process ends, however it ends. It returns
// ErrOffloadRunning at once where the folder is held.
func (s *Store) LockOffload(volumeID int64) (io.Closer, error) {
	lock, held, err := s.lockBeside(fmt.Sprintf("offload-%d", volumeID))
	if err != nil {
		return nil, fmt.Errorf("take the offload lock: %w", err)
	}
	if held {
		return nil, ErrOffloadRunning
	}
	return lock, nil
}

// StillOffloading reports whether the running record r belongs to an offload
// whose process holds its lock. Only that process may end it: it can be between
// the record of a file and its deletion.
func (s *Store) StillOffloading(r Run) (bool, error) {
	if r.Kind != RunKindOffload || !r.VolumeID.Valid {
		return false, nil
	}
	lock, err := s.LockOffload(r.VolumeID.Int64)
	switch {
	case errors.Is(err, ErrOffloadRunning):
		return true, nil
	case err != nil:
		return false, err
	}
	return false, lock.Close()
}
