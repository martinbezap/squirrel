package sync

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// offloadFile removes rel's local file under root and records it offloaded.
func offloadFile(t *testing.T, s *store.Store, volumeID int64, root, rel string) {
	t.Helper()
	ctx := context.Background()
	row, err := s.GetByPath(ctx, volumeID, rel)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, rel)); err != nil {
		t.Fatal(err)
	}
	run, err := s.BeginRun(ctx, store.RunKindOffload, volumeID, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkOffloaded(ctx, volumeID, rel, row.ContentID, run); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, run, store.RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}
}

// TestNoMirrorPushPlansAnOffloadedFile: the destination records nothing
// after a reset, and the push still sends no offloaded file.
func TestNoMirrorPushPlansAnOffloadedFile(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "cold.txt", "cold")
	f.index(t)
	f.mustPush(t)
	offloadFile(t, f.store, f.volumeID(t), f.src, "cold.txt")
	if _, _, err := f.store.ResetDestination(context.Background(), "usb"); err != nil {
		t.Fatal(err)
	}
	f.moveAwayAllButTheMarker(t)

	if rep := f.mustPush(t); rep.Transfer.Transferred != 0 {
		t.Fatalf("transferred %d, want the offloaded file left out", rep.Transfer.Transferred)
	}
}

// TestNoPackedPushPlansAnOffloadedFile is the same for a packed
// destination, for an object and a pack member.
func TestNoPackedPushPlansAnOffloadedFile(t *testing.T) {
	f, _ := pushed(t, "8B", map[string]string{"large.txt": "a larger file", "small.txt": "alpha"})
	offloadFile(t, f.store, f.volumeID(t), f.src, "large.txt")
	offloadFile(t, f.store, f.volumeID(t), f.src, "small.txt")
	if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
		t.Fatal(err)
	}

	if rep := f.mustPush(t); rep.Transfer.Transferred != 0 {
		t.Fatalf("transferred %d, want the offloaded files left out", rep.Transfer.Transferred)
	}
}

// TestNoNodePushPlansAnOffloadedFile: a peer that never received an
// offloaded file is not offered it.
func TestNoNodePushPlansAnOffloadedFile(t *testing.T) {
	f := setupNodeFixture(t)
	ctx := context.Background()
	for _, rel := range []string{"cold.txt", "warm.txt"} {
		if err := os.WriteFile(filepath.Join(f.initVol.Path, rel), []byte(rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.indexInitiator(t)
	v, err := f.initStore.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatal(err)
	}
	offloadFile(t, f.initStore, v.ID, f.initVol.Path, "cold.txt")

	rep, err := SyncNode(ctx, f.initStore, f.initVol, f.node, Options{})
	if err != nil || rep.Status != store.RunStatusSuccess || rep.Transfer.Transferred != 1 {
		t.Fatalf("SyncNode = %+v, %v; want warm.txt alone", rep, err)
	}
}

// TestRestoreLeavesMissingFilesOut: a path that left the disk without
// squirrel deleting it does not come back, although the destination holds
// its bytes.
func TestRestoreLeavesMissingFilesOut(t *testing.T) {
	t.Run("mirror", func(t *testing.T) {
		f := setupMirrorFixture(t)
		f.write(t, "kept.txt", "kept")
		f.write(t, "gone.txt", "gone")
		f.index(t)
		f.mustPush(t)
		if err := os.Remove(filepath.Join(f.src, "gone.txt")); err != nil {
			t.Fatal(err)
		}
		f.index(t)

		scratch := t.TempDir()
		if _, err := f.restoreTo(t, scratch); err != nil {
			t.Fatal(err)
		}
		if scratchFile(t, scratch, "kept.txt") != "kept" || scratchFile(t, scratch, "gone.txt") != "" {
			t.Fatal("want kept.txt alone restored")
		}
	})
	t.Run("packed", func(t *testing.T) {
		f, _ := pushed(t, "8B", map[string]string{"kept.txt": "kept", "gone.txt": "a larger file"})
		f.remove(t, "gone.txt")
		f.index(t)

		scratch := t.TempDir()
		if _, err := f.restore(t, RestoreOptions{ToPath: scratch}); err != nil {
			t.Fatal(err)
		}
		if scratchFile(t, scratch, "kept.txt") != "kept" || scratchFile(t, scratch, "gone.txt") != "" {
			t.Fatal("want kept.txt alone restored")
		}
	})
}
