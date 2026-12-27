package store

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// tryLockFile takes a shared or exclusive LockFileEx lock on f's first byte
// without waiting, and reports whether another handle holds it, in this process
// or another.
func tryLockFile(f *os.File, shared bool) (held bool, err error) {
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if !shared {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	err = windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, new(windows.Overlapped))
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return true, nil
	}
	return false, err
}
