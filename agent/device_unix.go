//go:build unix

package agent

import (
	"errors"
	"os"
	"syscall"
)

func sameDevice(a, b string) (bool, error) {
	first, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	second, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return first.Sys().(*syscall.Stat_t).Dev == second.Sys().(*syscall.Stat_t).Dev, nil
}

func isCrossDevice(err error) bool { return errors.Is(err, syscall.EXDEV) }
