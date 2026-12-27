package store

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func openIndex(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func wantIndexInUse(t *testing.T, path string) {
	t.Helper()
	lock, err := LockIndex(path)
	if !errors.Is(err, ErrIndexInUse) {
		t.Errorf("LockIndex(%s) = %v, want ErrIndexInUse", path, err)
	}
	if err == nil {
		_ = lock.Close()
	}
}

func TestOpenStoresShareTheIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	first, second := openIndex(t, path), openIndex(t, path)

	wantIndexInUse(t, path)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	wantIndexInUse(t, path)
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	alone, err := LockIndex(path)
	if err != nil {
		t.Fatalf("LockIndex once every store is closed: %v", err)
	}
	wantIndexInUse(t, path)
	if err := alone.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOpenMakesNoIndexWhileItIsReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	install, err := LockIndex(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = install.Close() }()

	s, err := Open(path)

	if !errors.Is(err, ErrIndexBeingReplaced) {
		t.Errorf("Open = %v, want ErrIndexBeingReplaced", err)
	}
	if err == nil {
		_ = s.Close()
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open made an index: %v", err)
	}
}

// TestIndexLockFollowsALinkToAMissingFile: whoever opened the index through a
// link to a file that has since gone holds the same lock as whoever comes now.
func TestIndexLockFollowsALinkToAMissingFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "data", "index.db")
	links := map[string]string{
		filepath.Join(dir, "relative.db"): filepath.Join("data", "index.db"),
		filepath.Join(dir, "chain.db"):    filepath.Join(dir, "relative.db"),
	}
	openIndex(t, target)
	for link, to := range links {
		if err := os.Symlink(to, link); err != nil {
			t.Skipf("no symlinks here: %v", err)
		}
	}
	openIndex(t, filepath.Join(dir, "chain.db"))
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}

	wantIndexInUse(t, target)
	for link := range links {
		wantIndexInUse(t, link)
	}
}

// TestLocksWorkOnLockFilesThatCantBeWritten: a command run by root leaves lock
// files that others can only read.
func TestLocksWorkOnLockFilesThatCantBeWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	takeAll := func() {
		t.Helper()
		s := openIndex(t, path)
		for _, lock := range []func() error{
			func() error { return closeLock(s.LockOffload(1)) },
			func() error { return closeLock(s.LockVerify("backup")) },
			func() error { return closeLock(s.LockSync("docs", "backup")) },
		} {
			if err := lock(); err != nil {
				t.Error(err)
			}
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := closeLock(LockIndex(path)); err != nil {
			t.Error(err)
		}
	}
	takeAll()
	locks, err := filepath.Glob(path + ".*.lock")
	if err != nil || len(locks) != 4 {
		t.Fatalf("lock files: %v, %v; want 4", locks, err)
	}
	for _, lock := range locks {
		if err := os.Chmod(lock, 0o444); err != nil {
			t.Fatal(err)
		}
	}

	takeAll()
}

func closeLock(lock io.Closer, err error) error {
	if err != nil {
		return err
	}
	return lock.Close()
}
