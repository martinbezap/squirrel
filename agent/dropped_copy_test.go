package agent

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/store"
)

// TestADroppedSyncListsNoCopyOfAChangedSource pins what the hub may list for a
// file it copied itself from a source which had changed since it was indexed,
// at the same size: the content that stands there, or nothing.
func TestADroppedSyncListsNoCopyOfAChangedSource(t *testing.T) {
	const renamed = "docs/renamed.txt"
	ctx := context.Background()
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.writeOnHub(t, strings.ToUpper(firstVersion))
	if err := os.Rename(filepath.Join(p.laptopVol.Path, droppedPath), filepath.Join(p.laptopVol.Path, renamed)); err != nil {
		t.Fatal(err)
	}
	p.indexLaptop(t)
	p.loseVerify.Store(true)
	if _, err := p.push(); err == nil {
		t.Fatal("the sync went through a lost connection")
	}

	rep, err := p.push()
	t.Logf("next sync = (%q, %v)", rep.Status, err)

	v, err := p.hub.GetVolumeByName(ctx, p.hubVol.Name)
	if err != nil {
		t.Fatal(err)
	}
	row, err := p.hub.GetByPath(ctx, v.ID, renamed)
	if store.IsNotFound(err) {
		return
	}
	want := blake3.Sum256([]byte(firstVersion))
	got, readErr := os.ReadFile(filepath.Join(p.hubVol.Path, renamed))
	if err != nil || readErr != nil || !bytes.Equal(row.Blake3, want[:]) || string(got) != firstVersion {
		t.Errorf("the hub lists %x (%v) for a file holding (%q, %v), want the original or no row", row.Blake3, err, got, readErr)
	}
}

// TestAnEditOfACopyFromADroppedSyncConflicts pins that a file the hub copied
// from content of its own, in a sync which dropped, meets the sender's edit as a
// conflict which keeps both versions.
func TestAnEditOfACopyFromADroppedSyncConflicts(t *testing.T) {
	const imported = "import/own.txt"
	p := newDroppedPair(t)
	abs := filepath.Join(p.hubVol.Path, imported)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(firstVersion), 0o644); err != nil {
		t.Fatal(err)
	}
	p.indexHub(t)
	p.sendAndDisconnect(t, firstVersion)
	p.edit(t, secondVersion)

	rep, err := p.push()
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.NodeConflicts) != 1 {
		t.Fatalf("conflicts = %+v, want one", rep.NodeConflicts)
	}
	p.requireHubHolds(t, secondVersion)
	kept, err := os.ReadFile(filepath.Join(p.hubVol.Path, rep.NodeConflicts[0].PreservedAtPath))
	if err != nil || string(kept) != firstVersion {
		t.Errorf("preserved copy = %q, %v; want the version which arrived", kept, err)
	}
}
