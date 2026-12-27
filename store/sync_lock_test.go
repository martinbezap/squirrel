package store

import (
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestSyncsShareTheMarkThatOneWorks(t *testing.T) {
	s := openTestStore(t)
	if !s.NoSyncWorks() {
		t.Fatal("a sync works before any started")
	}
	var marks []io.Closer
	for range 2 {
		mark, err := s.ShareSyncing()
		if err != nil {
			t.Fatalf("ShareSyncing: %v", err)
		}
		marks = append(marks, mark)
	}
	for _, mark := range marks {
		if s.NoSyncWorks() {
			t.Error("no sync works while one holds the mark")
		}
		if err := mark.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if !s.NoSyncWorks() {
		t.Error("a sync works after every mark was let go")
	}
}

// TestASyncWaitsOutAProbe: a probe holds the lock alone, and a sync that meets
// it takes its mark once the probe has let go.
func TestASyncWaitsOutAProbe(t *testing.T) {
	s := openTestStore(t)
	database, err := filepath.EvalSymlinks(s.path)
	if err != nil {
		t.Fatal(err)
	}
	probe, held, err := lockFile(database+".syncing.lock", false)
	if err != nil || held {
		t.Fatalf("lockFile: held=%v err=%v", held, err)
	}
	release := time.AfterFunc(50*time.Millisecond, func() { _ = probe.Close() })
	defer release.Stop()

	mark, err := s.ShareSyncing()
	if err != nil {
		t.Fatalf("ShareSyncing beside a probe: %v", err)
	}
	_ = mark.Close()
}
