//go:build unix

package keys

import (
	"path/filepath"
	"syscall"
	"testing"
)

// A file size limit stops the write partway, as a full disk would.
func TestWriteCutShortLeavesTheOldFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.txt")
	first := mustAddKey(t, nil)
	mustWrite(t, path, first)
	second := mustAddKey(t, first)

	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Skipf("no file size limit here: %v", err)
	}
	restore := func() { _ = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old) }
	defer restore()
	limit := old
	limit.Cur = 64
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Skipf("cannot set a file size limit: %v", err)
	}
	err := Write(path, second)
	restore()

	if err == nil {
		t.Fatal("Write succeeded past the file size limit")
	}
	assertContent(t, path, first)
	assertOnly(t, dir, "key.txt")
}
