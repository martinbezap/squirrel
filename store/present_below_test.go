package store

import (
	"bytes"
	"slices"
	"testing"
)

// TestListPresentBelow: the present files of a folder and of those below it, and
// none of a folder whose name only starts the same.
func TestListPresentBelow(t *testing.T) {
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
	for i, file := range []struct{ path, status string }{
		{"talk/a", StatusPresent}, {"talk/2026/b", StatusPresent}, {"talk/gone", StatusMissing},
		{"talk", StatusMissing}, {"talk-2/c", StatusPresent}, {"talk0/d", StatusPresent}, {"x/talk/e", StatusPresent},
	} {
		if err := s.Upsert(ctx, FileRow{
			VolumeID: vol.ID, Path: file.path, Blake3: bytes.Repeat([]byte{byte(i + 1)}, 32), SizeBytes: 1, MtimeNs: 1,
			Status: file.status, FirstSeenRunID: runID, LastSeenRunID: runID, IndexedAtNs: 1,
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.ListPresentBelow(ctx, vol.ID, "talk")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range rows {
		got = append(got, row.Path)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"talk/2026/b", "talk/a"}) {
		t.Errorf("below talk: %q", got)
	}
}
