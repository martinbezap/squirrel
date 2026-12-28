package store

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// freedIndex is an index at a path of its own with the volumes "docs" and
// "photos", closed once filled has recorded its files.
func freedIndex(t *testing.T, filled func(s *Store, add func(volume, path string, content byte, offloaded bool) FileRow)) string {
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
	filled(s, func(volume, file string, content byte, offloaded bool) FileRow {
		row := upsertPresent(t, s, volumes[volume], runs[volume], file, content)
		if offloaded {
			if err := s.MarkOffloaded(context.Background(), volumes[volume], file, row.ContentID, runs[volume]); err != nil {
				t.Fatal(err)
			}
		}
		return row
	})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// uploadTo records the row's content on destination as a per-hash object, a
// pack member or a mirror path.
func uploadTo(t *testing.T, s *Store, row FileRow, destination, as string) {
	t.Helper()
	ctx := context.Background()
	var err error
	switch as {
	case "object":
		err = s.InsertRemoteObject(ctx, RemoteObject{ContentID: row.ContentID, Destination: destination, UploadedRunID: row.FirstSeenRunID})
	case "pack":
		err = s.RecordPack(ctx, PackWrite{
			Pack:    Pack{PackKey: packKey(byte(row.ContentID)), SizeBytes: 10, CreatedRunID: row.FirstSeenRunID},
			Members: []PackMember{{ContentID: row.ContentID, ByteOffset: 0, ByteLength: 1}},
		}, RemotePack{Destination: destination, UploadedRunID: row.FirstSeenRunID})
	case "path":
		var root Folder
		if root, err = s.GetFolderByPath(ctx, row.VolumeID, ""); err == nil {
			_, err = s.BeginRemotePathCommit(ctx, RemotePathWrite{
				Destination: destination, FolderID: root.ID, Name: row.Path, ContentID: row.ContentID, RunID: row.FirstSeenRunID,
			})
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}

// TestForgottenFreedFiles: an offloaded file is kept track of by an offloaded
// record of the same volume, path and content, and by a present one only in a
// volume about to be restored from a destination the next index has it on. It
// is replaced when the next index records other content at its path in a volume
// about to be restored.
func TestForgottenFreedFiles(t *testing.T) {
	live := freedIndex(t, func(s *Store, add func(string, string, byte, bool) FileRow) {
		add("docs", "both-offloaded", 1, true)
		add("docs", "as-object", 2, true)
		add("docs", "as-pack", 3, true)
		add("docs", "as-path", 4, true)
		add("docs", "sub/other-content", 5, true)
		add("docs", "unknown-there", 6, true)
		add("docs", "present-here", 7, false)
		uploadTo(t, s, add("docs", "only-elsewhere", 8, true), "backup", "object")
		add("photos", "outside", 10, true)
		add("docs", "freed-again", 11, true)
		add("photos", "edited-outside", 12, true)
	})
	next := freedIndex(t, func(s *Store, add func(string, string, byte, bool) FileRow) {
		add("docs", "both-offloaded", 1, true)
		uploadTo(t, s, add("docs", "as-object", 2, false), "backup", "object")
		uploadTo(t, s, add("docs", "as-pack", 3, false), "backup", "pack")
		uploadTo(t, s, add("docs", "as-path", 4, false), "backup", "path")
		uploadTo(t, s, add("docs", "sub/other-content", 9, false), "backup", "object")
		uploadTo(t, s, add("docs", "only-elsewhere", 8, false), "other", "object")
		uploadTo(t, s, add("photos", "outside", 10, false), "backup", "object")
		add("photos", "unknown-there", 6, false)
		add("docs", "freed-again", 13, true)
		add("photos", "edited-outside", 14, false)
	})

	got, err := ForgottenFreedFiles(context.Background(), live, next, []string{"docs"}, "backup")
	if err != nil {
		t.Fatal(err)
	}

	var paths, replaced []string
	for _, f := range got {
		paths = append(paths, f.Volume.Path+"/"+f.File.Path)
		if f.Replaced {
			replaced = append(replaced, f.Volume.Path+"/"+f.File.Path)
		}
	}
	want := []string{"/docs/freed-again", "/docs/only-elsewhere", "/docs/unknown-there", "/docs/sub/other-content",
		"/photos/edited-outside", "/photos/outside"}
	if !slices.Equal(paths, want) {
		t.Errorf("forgotten = %v, want %v", paths, want)
	}
	if want := []string{"/docs/freed-again", "/docs/sub/other-content"}; !slices.Equal(replaced, want) {
		t.Errorf("replaced = %v, want %v", replaced, want)
	}
	missing, err := ForgottenFreedFiles(context.Background(), filepath.Join(t.TempDir(), "none.db"), next, nil, "backup")
	if err != nil || len(missing) != 0 {
		t.Errorf("with no live index: %+v, %v", missing, err)
	}
}

func TestForgottenFreedFilesNamesTheIndexItCantRead(t *testing.T) {
	next := freedIndex(t, func(*Store, func(string, string, byte, bool) FileRow) {})
	damaged := filepath.Join(t.TempDir(), "damaged.db")
	if err := os.WriteFile(damaged, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := ForgottenFreedFiles(context.Background(), damaged, next, nil, "backup")
	if err == nil || !strings.Contains(err.Error(), "read "+damaged) || strings.Contains(err.Error(), next) {
		t.Errorf("err = %v, want one that blames %s alone", err, damaged)
	}
}

// TestForgottenFreedFilesWantsARecordOfTheFile: evidence that a whole volume
// was pushed brings no file back, so a present file without a record of its own
// stays forgotten, although a reset of the destination counts it.
func TestForgottenFreedFilesWantsARecordOfTheFile(t *testing.T) {
	ctx := context.Background()
	live := freedIndex(t, func(_ *Store, add func(string, string, byte, bool) FileRow) {
		add("docs", "freed", 1, true)
	})
	next := freedIndex(t, func(s *Store, add func(string, string, byte, bool) FileRow) {
		row := add("docs", "freed", 1, false)
		if err := s.FinishRun(ctx, row.FirstSeenRunID, RunStatusSuccess, "", 1); err != nil {
			t.Fatal(err)
		}
		run, blocker, err := s.BeginSyncRunIfClear(ctx, SyncRunSpec{VolumeID: row.VolumeID, Destination: "backup"})
		if err != nil || blocker != nil {
			t.Fatalf("begin sync run: %v, %+v", err, blocker)
		}
		if err := s.FinishRun(ctx, run, RunStatusSuccess, "", 0); err != nil {
			t.Fatal(err)
		}
		self, err := s.GetSelfNode(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertDestinationRunIDVerified(ctx, row.VolumeID, "backup", self.ID, run, VerifyMethodChecksum, false); err != nil {
			t.Fatal(err)
		}
		if may, err := s.DestinationMayHoldUnrecorded(ctx, row.VolumeID, "backup"); err != nil || !may {
			t.Fatalf("may hold = %v, %v; the fixture should be what a reset counts", may, err)
		}
	})
	got, err := ForgottenFreedFiles(ctx, live, next, []string{"docs"}, "backup")
	if err != nil || len(got) != 1 {
		t.Fatalf("forgotten = %+v, %v; want the freed file", got, err)
	}
}
