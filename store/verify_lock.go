package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ErrVerifyRunning refuses a check of a destination that another one is
// checking.
var ErrVerifyRunning = errors.New("another check of this destination is running")

// LockVerify reserves the destination for one verify pass until the returned
// lock is closed or the process ends, however it ends.
func (s *Store) LockVerify(destination string) (io.Closer, error) {
	lock, held, err := s.lockBeside(fmt.Sprintf("verify-%x", destination), false)
	if err != nil {
		return nil, fmt.Errorf("take the check lock of %q: %w", destination, err)
	}
	if held {
		return nil, fmt.Errorf("%w; wait until it has ended, then run `squirrel verify %s` again", ErrVerifyRunning, destination)
	}
	return lock, nil
}

// lockBeside takes the operating system's lock on the file
// <database>.<name>.lock without waiting, and reports whether another open file
// holds it. That file stays: removing it would let a second holder lock a new
// one beside a holder of the old.
func (s *Store) lockBeside(name string, shared bool) (lock io.Closer, held bool, err error) {
	database, err := filepath.EvalSymlinks(s.path)
	if err != nil {
		return nil, false, fmt.Errorf("resolve the database path: %w", err)
	}
	return lockFile(database+"."+name+".lock", shared)
}

// lockFile is lockBeside for the lock file at path. A shared lock holds beside
// other shared ones. Read access is enough to lock, so a lock file another user
// made locks too.
func lockFile(path string, shared bool) (lock io.Closer, held bool, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0o644)
	if err != nil {
		return nil, false, err
	}
	held, err = tryLockFile(f, shared)
	if err == nil && !held {
		return f, false, nil
	}
	_ = f.Close()
	return nil, held, err
}
