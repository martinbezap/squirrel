package sync

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain resolves the temporary directory, so an SFTP destination in it has
// the path the server's real path names. The test server keeps the symlinks of
// a path, such as macOS's /var.
func TestMain(m *testing.M) {
	if dir, err := filepath.EvalSymlinks(os.TempDir()); err == nil {
		if err := os.Setenv("TMPDIR", dir); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}
