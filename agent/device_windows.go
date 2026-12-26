package agent

import (
	"errors"
	"syscall"
)

// errNotSameDevice is ERROR_NOT_SAME_DEVICE, what Windows answers a rename
// across volumes with.
const errNotSameDevice = syscall.Errno(17)

// sameDevice reports true, since os.Stat names no device on Windows: a
// destination on another volume is found out by the refused rename.
func sameDevice(string, string) (bool, error) { return true, nil }

func isCrossDevice(err error) bool { return errors.Is(err, errNotSameDevice) }
