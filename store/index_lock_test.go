package store

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// moveIndexAside and putIndexThere are the two halves of an install.
func moveIndexAside(t *testing.T, path string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Rename(path+suffix, path+".aside"+suffix); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}

func putIndexThere(t *testing.T, path string) {
	t.Helper()
	staged, err := Open(path + ".incoming")
	if err != nil {
		t.Fatal(err)
	}
	if err := staged.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".incoming", path); err != nil {
		t.Fatal(err)
	}
}

func openIndex(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func wantIndexLocks(t *testing.T, s *Store, want error) {
	t.Helper()
	for name, take := range map[string]func() (io.Closer, error){"ShareIndex": s.ShareIndex, "LockIndex": s.LockIndex} {
		lock, err := take()
		if !errors.Is(err, want) {
			t.Errorf("%s = %v, want %v", name, err, want)
		}
		if err == nil {
			_ = lock.Close()
		}
	}
}

// TestIndexLocksRefuseAStoreOfAReplacedIndex: whenever a store opened the index,
// before an install, in the middle of one or behind a link to the old file, it
// gets a lock only while its file is the one at the path.
func TestIndexLocksRefuseAStoreOfAReplacedIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	before := openIndex(t, path)
	link := filepath.Join(t.TempDir(), "link.db")
	if err := os.Symlink(path, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	linked := openIndex(t, link)
	wantIndexLocks(t, before, nil)

	install, err := LockIndex(path)
	if err != nil {
		t.Fatal(err)
	}
	wantIndexLocks(t, before, ErrIndexHeld)
	moveIndexAside(t, path)
	inBetween := openIndex(t, path)
	putIndexThere(t, path)
	after := openIndex(t, path)
	wantIndexLocks(t, after, ErrIndexHeld)
	if err := install.Close(); err != nil {
		t.Fatal(err)
	}

	wantIndexLocks(t, before, ErrIndexReplaced)
	wantIndexLocks(t, inBetween, ErrIndexReplaced)
	wantIndexLocks(t, linked, ErrIndexReplaced)
	wantIndexLocks(t, after, nil)

	overALink := openIndex(t, link)
	wantIndexLocks(t, overALink, nil)
	moveIndexAside(t, link)
	putIndexThere(t, link)
	wantIndexLocks(t, overALink, ErrIndexReplaced)
}

func TestIndexLockIsSharedOrAlone(t *testing.T) {
	s := openLockStore(t)
	var shared []io.Closer
	for range 2 {
		lock, err := s.ShareIndex()
		if err != nil {
			t.Fatal(err)
		}
		shared = append(shared, lock)
	}
	for _, lock := range shared {
		if _, err := LockIndex(s.Path()); !errors.Is(err, ErrOffloadsWorking) {
			t.Errorf("LockIndex beside a shared holder = %v", err)
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
	}
	alone, err := s.LockIndex()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = alone.Close() }()
	if _, err := LockIndex(s.Path()); !errors.Is(err, ErrIndexHeld) {
		t.Errorf("LockIndex beside a lone holder = %v", err)
	}
}
