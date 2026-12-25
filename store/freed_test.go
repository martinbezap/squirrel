package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

// freedIndex is an index at a path of its own with the volumes "docs" and
// "photos", closed once filled has recorded its files.
func freedIndex(t *testing.T, filled func(s *Store, add func(volume, path string, content byte, offloaded bool))) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "in dex%.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	volumes := map[string]int64{"docs": 0, "photos": 0}
	runs := map[string]int64{}
	for name := range volumes {
		v, err := s.CreateVolume(context.Background(), name, "/"+name)
		if err != nil {
			t.Fatal(err)
		}
		volumes[name], runs[name] = v.ID, makeRun(t, s, v.ID)
	}
	filled(s, func(volume, file string, content byte, offloaded bool) {
		row := upsertPresent(t, s, volumes[volume], runs[volume], file, content)
		if !offloaded {
			return
		}
		if err := s.MarkOffloaded(context.Background(), volumes[volume], file, row.ContentID, runs[volume]); err != nil {
			t.Fatal(err)
		}
	})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestForgottenFreedFiles: an offloaded file is kept track of by an offloaded
// record of the same volume, path and content, and by a present one only in a
// volume about to be restored.
func TestForgottenFreedFiles(t *testing.T) {
	live := freedIndex(t, func(_ *Store, add func(string, string, byte, bool)) {
		add("docs", "both-offloaded", 1, true)
		add("docs", "present-there", 2, true)
		add("docs", "sub/other-content", 3, true)
		add("docs", "unknown-there", 4, true)
		add("docs", "present-here", 5, false)
		add("photos", "present-there", 6, true)
	})
	next := freedIndex(t, func(_ *Store, add func(string, string, byte, bool)) {
		add("docs", "both-offloaded", 1, true)
		add("docs", "present-there", 2, false)
		add("docs", "sub/other-content", 9, false)
		add("photos", "present-there", 6, false)
		add("photos", "unknown-there", 4, false)
	})

	got, err := ForgottenFreedFiles(context.Background(), live, next, []string{"docs"})
	if err != nil {
		t.Fatal(err)
	}

	want := []FreedFile{
		{Volume: "docs", VolumePath: "/docs", Path: "unknown-there"},
		{Volume: "docs", VolumePath: "/docs", Path: "sub/other-content"},
		{Volume: "photos", VolumePath: "/photos", Path: "present-there"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("forgotten = %+v, want %+v", got, want)
	}
	missing, err := ForgottenFreedFiles(context.Background(), filepath.Join(t.TempDir(), "none.db"), next, nil)
	if err != nil || len(missing) != 0 {
		t.Errorf("with no live index: %+v, %v", missing, err)
	}
}
