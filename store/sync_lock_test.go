package store

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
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

// TestLockSyncEndsWithItsProcess runs itself as a second process, which takes
// the lock and is killed while it holds it.
func TestLockSyncEndsWithItsProcess(t *testing.T) {
	const holder = "SQUIRREL_TEST_SYNC_LOCK_DATABASE"
	if database := os.Getenv(holder); database != "" {
		s, err := Open(database)
		if err != nil {
			t.Fatal(err)
		}
		mustLockSync(t, s, "pics", "usb")
		fmt.Println("held")
		time.Sleep(time.Minute)
		return
	}
	s := openTestStore(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockSyncEndsWithItsProcess$")
	cmd.Env = append(os.Environ(), holder+"="+s.path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	if line, err := bufio.NewReader(out).ReadString('\n'); line != "held\n" {
		t.Fatalf("holder printed %q, %v", line, err)
	}
	wantSyncLocked(t, s, "pics", "usb")

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	mustLockSync(t, s, "pics", "usb")
}
