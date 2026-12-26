package store

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func mustLockSync(t *testing.T, s *Store, volume, destination string) io.Closer {
	t.Helper()
	lock, err := s.LockSync(volume, destination)
	if err != nil {
		t.Fatalf("LockSync(%q, %q): %v", volume, destination, err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	return lock
}

func wantSyncLocked(t *testing.T, s *Store, volume, destination string) {
	t.Helper()
	if _, err := s.LockSync(volume, destination); !errors.Is(err, ErrSyncLocked) {
		t.Fatalf("LockSync(%q, %q) = %v, want ErrSyncLocked", volume, destination, err)
	}
}

func TestLockSyncHoldsOneVolumeAtOneDestination(t *testing.T) {
	s := openTestStore(t)
	lock := mustLockSync(t, s, "pics", "usb")
	wantSyncLocked(t, s, "pics", "usb")
	mustLockSync(t, s, "docs", "usb")
	mustLockSync(t, s, "pics", "vault")
	mustLockVerify(t, s, "usb")

	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	mustLockSync(t, s, "pics", "usb")
}

// TestLockSyncTakesLongNames: the lock file's name has one length whatever the
// names are, and tells pairs apart that would read alike run together.
func TestLockSyncTakesLongNames(t *testing.T) {
	s := openTestStore(t)
	long := strings.Repeat("v", 200)
	mustLockSync(t, s, long, long)
	wantSyncLocked(t, s, long, long)
	mustLockSync(t, s, long, long+"x")
	mustLockSync(t, s, "ab", "c")
	mustLockSync(t, s, "a", "bc")
}
