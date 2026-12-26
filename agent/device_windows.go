package agent

import (
	"errors"
	"syscall"
)

// errNotSameDevice is ERROR_NOT_SAME_DEVICE, what Windows answers a rename
// across volumes with.
const errNotSameDevice = syscall.Errno(17)

// sameDevice reports true on Windows, where the refused rename is what finds a
// destination on another volume.
func sameDevice(string, string) (bool, error) { return true, nil }

func isCrossDevice(err error) bool { return errors.Is(err, errNotSameDevice) }
