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
// lock is closed or the process ends, however it ends. It is the operating
// system's lock on a file next to the database, and that file stays: removing
// it would let a second check lock a new one beside a holder of the old.
func (s *Store) LockVerify(destination string) (io.Closer, error) {
	database, err := filepath.EvalSymlinks(s.path)
	if err != nil {
		return nil, fmt.Errorf("resolve the database path for the check lock of %q: %w", destination, err)
	}
	f, err := os.OpenFile(fmt.Sprintf("%s.verify-%x.lock", database, destination), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open the check lock of %q: %w", destination, err)
	}
	held, err := tryLockFile(f)
	if err == nil && !held {
		return f, nil
	}
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("take the check lock of %q: %w", destination, err)
	}
	return nil, fmt.Errorf("%w; wait until it has ended, then run `squirrel verify %s` again", ErrVerifyRunning, destination)
}
