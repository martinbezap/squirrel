package store

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

const lockHelperDB = "SQUIRREL_TEST_LOCK_DB"

func openLockStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func mustLockVerify(t *testing.T, s *Store, destination string) io.Closer {
	t.Helper()
	lock, err := s.LockVerify(destination)
	if err != nil {
		t.Fatalf("LockVerify(%q): %v", destination, err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	return lock
}

func requireVerifyRunning(t *testing.T, s *Store, destination string) {
	t.Helper()
	if _, err := s.LockVerify(destination); !errors.Is(err, ErrVerifyRunning) {
		t.Fatalf("LockVerify(%q) = %v, want ErrVerifyRunning", destination, err)
	}
}

func TestLockVerifyHoldsOneDestination(t *testing.T) {
	s := openLockStore(t)
	lock := mustLockVerify(t, s, "vault")
	requireVerifyRunning(t, s, "vault")
	mustLockVerify(t, s, "usb")
	mustLockVerify(t, s, "Vault")
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	mustLockVerify(t, s, "vault")
}

func TestLockVerifyThroughASymlink(t *testing.T) {
	s := openLockStore(t)
	link := filepath.Join(t.TempDir(), "link.db")
	if err := os.Symlink(s.Path(), link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	linked, err := Open(link)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = linked.Close() })
	mustLockVerify(t, s, "vault")
	requireVerifyRunning(t, linked, "vault")
}

// TestHelperProcess is the other process of the test below: it takes a check
// lock and a sync lock in the database it is told, says ready and waits to be
// killed.
func TestHelperProcess(t *testing.T) {
	path := os.Getenv(lockHelperDB)
	if path == "" {
		t.Skip("runs as a child of the lock tests")
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	mustLockVerify(t, s, "vault")
	mustLockSync(t, s, "pics", "usb")
	fmt.Println("ready")
	time.Sleep(time.Minute)
}

// startHelper runs TestHelperProcess and returns once it is ready.
func startHelper(t *testing.T, database string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), lockHelperDB+"="+database)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if lines := bufio.NewScanner(out); !lines.Scan() || lines.Text() != "ready" {
		t.Fatalf("helper said %q, %v", lines.Text(), lines.Err())
	}
	return cmd
}

func TestLocksOfAKilledProcessAreFree(t *testing.T) {
	s := openLockStore(t)
	helper := startHelper(t, s.Path())
	requireVerifyRunning(t, s, "vault")
	wantSyncLocked(t, s, "pics", "usb")
	if err := helper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helper.Wait()
	mustLockVerify(t, s, "vault")
	mustLockSync(t, s, "pics", "usb")
}
