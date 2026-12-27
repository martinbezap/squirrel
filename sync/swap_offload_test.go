package sync

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
)

// TestOffloadAfterAnotherMachinePutAFolderWhereTheFileWas: nas moves the
// laptop's a.txt aside for another machine's folder of that name, so it frees
// the laptop's a.txt no more. A file which then takes a folder's place on the
// laptop is freed after its sync.
func TestOffloadAfterAnotherMachinePutAFolderWhereTheFileWas(t *testing.T) {
	p := requiringNas(t)
	tabDir := t.TempDir()
	tab := openStoreWithName(t, filepath.Join(t.TempDir(), "tab.db"), "tab")
	tabVol := *p.lapVol
	tabVol.Path = tabDir
	if err := os.Mkdir(filepath.Join(tabDir, "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tabDir, "a.txt", "b.txt"), []byte("from the tablet"), 0o644); err != nil {
		t.Fatal(err)
	}
	indexPics(t, tab, &tabVol)
	rep, err := SyncNode(context.Background(), tab, &tabVol, p.nasNode, Options{})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("the tablet's sync: status=%q err=%v warnings=%v", rep.Status, err, rep.Warnings)
	}

	if f := p.requireKept(t, "a.txt"); f.Kind != offload.FailureNotHeld {
		t.Errorf("a.txt refused as %+v, want %s", f, offload.FailureNotHeld)
	}

	removeAndIndex(t, p.lap, p.lapVol, "a.txt")
	if err := os.Mkdir(filepath.Join(p.lapVol.Path, "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	p.lapAdds(t, "a.txt/c.txt", "new on the laptop")
	p.requireFreed(t, "a.txt/c.txt")
}
