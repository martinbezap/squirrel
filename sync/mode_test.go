package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/pathselect"
)

var archive = pathselect.Mode{Name: pathselect.ModeArchive}

// secondHub serves another machine that the folder syncs to, with the mode.
func (f *nodeFixture) secondHub(t *testing.T, mode pathselect.Mode) (*config.Node, *config.Volume) {
	t.Helper()
	vol := &config.Volume{Name: "pics", Path: t.TempDir(), Mode: mode}
	node := serveNode(t, "nas2", openStoreWithName(t, filepath.Join(t.TempDir(), "nas2.db"), "nas2"),
		&config.Config{Volumes: map[string]*config.Volume{"pics": vol}})
	return node, vol
}

func (f *nodeFixture) requireSync(t *testing.T, node *config.Node) {
	t.Helper()
	if rep, err := SyncNode(context.Background(), f.initStore, f.initVol, node, Options{}); err != nil {
		t.Fatalf("sync to %s: %v (%+v)", node.Name, err, rep)
	}
}

func (f *nodeFixture) requireRefused(t *testing.T, node *config.Node, opts Options, want string) {
	t.Helper()
	_, err := SyncNode(context.Background(), f.initStore, f.initVol, node, opts)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("sync to %s: err = %v, want one with %q", node.Name, err, want)
	}
}

func TestASyncIsRefusedWhereThisMachinesLineDiffers(t *testing.T) {
	f := setupNodeFixture(t)
	f.initVol.Mode = archive
	writeFile(t, filepath.Join(f.initVol.Path, "cat.jpg"), "a cat")
	f.indexInitiator(t)

	f.requireRefused(t, f.node, Options{}, "pics is mutable on nas and an archive on init. No sync of it to nas until both say the same")
	if _, err := os.Stat(filepath.Join(f.recvVol.Path, "cat.jpg")); err == nil {
		t.Error("a refused sync sent the file")
	}
	f.initVol.Mode = mutable
	f.requireSync(t, f.node)
}

func TestASyncIsRefusedWhileTwoHubsDiffer(t *testing.T) {
	f := setupNodeFixture(t)
	nas2, vol2 := f.secondHub(t, archive)
	f.initVol.SyncTo = []string{"nas", "nas2"}
	writeFile(t, filepath.Join(f.initVol.Path, "cat.jpg"), "a cat")
	f.indexInitiator(t)
	f.requireSync(t, f.node)

	f.requireRefused(t, nas2, Options{}, "pics is an archive on nas2 and mutable on nas. No sync of it to either")
	f.requireRefused(t, f.node, Options{}, "pics is mutable on nas and an archive on nas2. No sync of it to either")
	if _, err := os.Stat(filepath.Join(vol2.Path, "cat.jpg")); err == nil {
		t.Error("a refused sync sent the file")
	}

	f.initVol.SyncTo = []string{"nas"}
	f.requireSync(t, f.node)

	f.initVol.SyncTo = []string{"nas", "nas2"}
	vol2.Mode = mutable
	f.requireSync(t, nas2)
	f.requireSync(t, f.node)
}

func TestADryRunRecordsNoMode(t *testing.T) {
	f := setupNodeFixture(t)
	nas2, _ := f.secondHub(t, archive)
	f.initVol.SyncTo = []string{"nas", "nas2"}
	f.indexInitiator(t)
	if _, err := SyncNode(context.Background(), f.initStore, f.initVol, nas2, Options{DryRun: true}); err != nil {
		t.Fatal(err)
	}
	f.requireSync(t, f.node)
	f.requireRefused(t, nas2, Options{DryRun: true}, "No sync of it to either")
}
