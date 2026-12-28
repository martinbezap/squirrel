package sync

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/index"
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

// TestFreedFilesStayHeldWhereAFileAndAFolderSwap: the laptop frees files and
// then puts a file in the place of their folder, or a folder in the place of the
// file. The sync moves the only copies into the history of nas, which lists them
// there at once.
func TestFreedFilesStayHeldWhereAFileAndAFolderSwap(t *testing.T) {
	cases := map[string]struct {
		freed     map[string]string
		gone, put string
	}{
		"a file for a folder": {freed: map[string]string{"d/a": "photo a", "d/deep/b": "photo b"}, gone: "d", put: "d"},
		"a folder for a file": {freed: map[string]string{"d": "photo d"}, gone: "d", put: "d/new"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			p := requiringNas(t)
			for rel, body := range tc.freed {
				if err := os.MkdirAll(filepath.Join(p.lapVol.Path, path.Dir(rel)), 0o755); err != nil {
					t.Fatal(err)
				}
				p.lapAdds(t, rel, body)
			}
			for rel := range tc.freed {
				p.requireFreed(t, rel)
			}
			if err := os.RemoveAll(filepath.Join(p.lapVol.Path, tc.gone)); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(p.lapVol.Path, path.Dir(tc.put)), 0o755); err != nil {
				t.Fatal(err)
			}

			p.lapAdds(t, tc.put, "new on the laptop")

			if rep := p.verifyNas(t); rep.Freed != len(tc.freed) || len(rep.Lost) != 0 {
				t.Errorf("verify nas = %d freed, lost %+v; want %d freed and none lost", rep.Freed, rep.Lost, len(tc.freed))
			}
			if latches, err := p.nas.ListContestedPaths(ctx); err != nil || len(latches) != 0 {
				t.Errorf("conflicts on nas = %+v, %v; want none", latches, err)
			}
			rep, err := index.Index(ctx, p.nas, p.nasVol.Path, index.Options{Name: p.nasVol.Name})
			if err != nil || rep.Added+rep.Modified+rep.Missing != 0 {
				t.Errorf("index of nas = %+v, %v; want nothing new to it", rep, err)
			}
		})
	}
}

// TestAFreedFileStaysHeldWhenAnotherMachineEditsIt: a tablet and then
// the laptop sent the same file, the laptop freed it, and the tablet edits it.
func TestAFreedFileStaysHeldWhenAnotherMachineEditsIt(t *testing.T) {
	p := requiringNas(t)
	tablet := *p
	tablet.lap = openStoreWithName(t, filepath.Join(t.TempDir(), "tab.db"), "tab")
	tabletVol := *p.lapVol
	tabletVol.Path, tablet.lapVol = t.TempDir(), &tabletVol
	tablet.lapAdds(t, "shared", "both have it")
	p.lapAdds(t, "shared", "both have it")
	p.requireFreed(t, "shared")

	tablet.lapAdds(t, "shared", "edited on the tablet")

	p.requireHeld(t)
}
