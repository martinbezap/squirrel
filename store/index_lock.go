package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

var (
	// ErrIndexInUse refuses a command while another one holds the index.
	ErrIndexInUse = errors.New("another command works on this index: an offload, a destination reset, a db restore or a recover; wait until it has ended, or end its process, then run this command again")
	// ErrIndexReplaced reports that the file a Store opened is no longer the one
	// at its path.
	ErrIndexReplaced = errors.New("the index was replaced, run the command again")
)

// LockIndex holds the index at path alone, for a caller that replaces it or
// clears records of it, until the returned lock is closed or the process ends.
// It leaves the index unopened, so a damaged or missing one can be locked. It
// returns at once, with ErrIndexInUse where the index is taken.
func LockIndex(path string) (io.Closer, error) {
	return lockIndex(path, false)
}

// LockIndex is LockIndex for the index s opened, and returns ErrIndexReplaced
// when another file has taken its place.
func (s *Store) LockIndex() (io.Closer, error) {
	return s.lockOpened(false)
}

// ShareIndex keeps the index s opened in place, with its records, until the
// returned lock is closed or the process ends. Any number of holders share it.
// It returns at once, with ErrIndexInUse or ErrIndexReplaced where it can't.
func (s *Store) ShareIndex() (io.Closer, error) {
	return s.lockOpened(true)
}

func (s *Store) lockOpened(shared bool) (io.Closer, error) {
	lock, err := lockIndex(s.path, shared)
	if err != nil {
		return nil, err
	}
	if now, err := os.Stat(s.path); err != nil || !os.SameFile(s.file, now) {
		_ = lock.Close()
		return nil, ErrIndexReplaced
	}
	return lock, nil
}

func lockIndex(path string, shared bool) (io.Closer, error) {
	path = filepath.Clean(path)
	database, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		database, err = path, nil
	}
	if err != nil {
		return nil, fmt.Errorf("take the index lock: %w", err)
	}
	lock, held, err := lockFile(database+".index.lock", shared)
	switch {
	case err != nil:
		return nil, fmt.Errorf("take the index lock: %w", err)
	case held:
		return nil, ErrIndexInUse
	}
	return lock, nil
}

// fileAt identifies the file at path, or returns nil where there is none.
// Windows reads an identity at the first comparison, so this compares at once.
func fileAt(path string) fs.FileInfo {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	os.SameFile(info, info)
	return info
}
