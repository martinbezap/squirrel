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
	// ErrOffloadsWorking refuses to replace or clear an index that an offload
	// works on.
	ErrOffloadsWorking = errors.New("an offload still works on this index; wait until it has ended, or end its process, then run the command again")
	// ErrIndexHeld reports that another holder replaces or clears the index.
	ErrIndexHeld = errors.New("a destination reset, db restore or recover is working on this index; run the command again once it has ended")
	// ErrIndexReplaced reports that the file a Store opened is no longer the one
	// at its path.
	ErrIndexReplaced = errors.New("the index was replaced, run the command again")
)

// LockIndex holds the index at path alone, for a caller that replaces it or
// clears records of it, until the returned lock is closed or the process ends.
// It leaves the index unopened, so a damaged or missing one can be locked. It
// returns at once, with ErrOffloadsWorking or ErrIndexHeld where the index is
// taken.
func LockIndex(path string) (io.Closer, error) {
	lock, held, err := lockIndexFile(path, false)
	if err != nil || !held {
		return lock, err
	}
	shared, held, err := lockIndexFile(path, true)
	switch {
	case err != nil:
		return nil, err
	case held:
		return nil, ErrIndexHeld
	}
	_ = shared.Close()
	return nil, ErrOffloadsWorking
}

// LockIndex is LockIndex for the index s opened, and returns ErrIndexReplaced
// when another file has taken its place.
func (s *Store) LockIndex() (io.Closer, error) {
	lock, err := LockIndex(s.path)
	if err != nil {
		return nil, err
	}
	return s.ifStillOpened(lock)
}

// ShareIndex keeps the index s opened in place, with its records, until the
// returned lock is closed or the process ends. Any number of holders share it.
// It returns at once, with ErrIndexHeld or ErrIndexReplaced where it can't.
func (s *Store) ShareIndex() (io.Closer, error) {
	lock, held, err := lockIndexFile(s.path, true)
	switch {
	case err != nil:
		return nil, err
	case held:
		return nil, ErrIndexHeld
	}
	return s.ifStillOpened(lock)
}

func (s *Store) ifStillOpened(lock io.Closer) (io.Closer, error) {
	if now, err := os.Stat(s.path); err != nil || !os.SameFile(s.file, now) {
		_ = lock.Close()
		return nil, ErrIndexReplaced
	}
	return lock, nil
}

func lockIndexFile(path string, shared bool) (lock io.Closer, held bool, err error) {
	path = filepath.Clean(path)
	database, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		database, err = path, nil
	}
	if err == nil {
		lock, held, err = lockFile(database+".offloads.lock", shared)
	}
	if err != nil {
		err = fmt.Errorf("take the index lock: %w", err)
	}
	return lock, held, err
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
