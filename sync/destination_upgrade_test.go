package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/volmark"
)

// TestMissingMarkerOnSFTPNamesTheReset: an older version wrote no marker on an
// sftp destination, so the refusal names the reset beside the unmounted disk.
func TestMissingMarkerOnSFTPNamesTheReset(t *testing.T) {
	f := setupMirrorFixtureOn(t, sftpBackend)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	if _, err := f.push(t, Options{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(volmark.Path(filepath.Join(f.dst, "pics"))); err != nil {
		t.Fatal(err)
	}

	rep, err := f.push(t, Options{})

	if err == nil || !strings.Contains(err.Error(), "`squirrel destination reset usb` — see the upgrading guide") {
		t.Fatalf("push = %q, %v; want the reset named", rep.Status, err)
	}
}
