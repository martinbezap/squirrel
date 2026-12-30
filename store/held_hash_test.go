package store

import (
	"bytes"
	"testing"
)

// TestHeldShallowHashCountsOffloadedFiles: a folder whose files were freed keeps
// the digest it has on a machine that kept them, and a missing file is no part
// of it.
func TestHeldShallowHashCountsOffloadedFiles(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	vol, err := s.CreateVolume(ctx, "pics", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runID, err := s.BeginIndexRun(ctx, RunKindIndex, vol.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	add := func(rel, status string, fill byte) {
		t.Helper()
		if err := s.Upsert(ctx, FileRow{
			VolumeID: vol.ID, Path: rel, Blake3: bytes.Repeat([]byte{fill}, 32), SizeBytes: 1, MtimeNs: 1,
			Status: status, FirstSeenRunID: runID, LastSeenRunID: runID, IndexedAtNs: 1,
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	add("trips/cat.jpg", StatusPresent, 1)
	add("trips/dog.jpg", StatusOffloaded, 2)
	add("trips/gone.jpg", StatusMissing, 3)
	add("trips/2026/eel.jpg", StatusPresent, 4)

	want := ComputeShallowHash([]ShallowEntry{
		{Name: "cat.jpg", Blake3: bytes.Repeat([]byte{1}, 32)}, {Name: "dog.jpg", Blake3: bytes.Repeat([]byte{2}, 32)},
	})
	if got, err := s.HeldShallowHash(ctx, vol.ID, "trips"); err != nil || !bytes.Equal(got, want) {
		t.Errorf("trips = %x, %v, want %x", got, err, want)
	}
	if got, err := s.HeldShallowHash(ctx, vol.ID, "nowhere"); err != nil || !bytes.Equal(got, ComputeShallowHash(nil)) {
		t.Errorf("a folder the volume doesn't have = %x, %v", got, err)
	}
}
