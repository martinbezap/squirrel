package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// tombstonedFile frees a.txt of a new volume and gives it a tombstone. It
// returns the volume and the file.
func tombstonedFile(t *testing.T, s *Store) (int64, FreedOnWord) {
	t.Helper()
	v := makeVolume(t, s, "/v")
	freeRequiring(t, s, v, "a.txt", "nas", 1)
	f := freedOn(t, s, "nas")[0]
	row := FileRow{Path: f.Path, ContentID: f.contentID, StatusChangedRunID: sql.NullInt64{Int64: f.runID, Valid: true}}
	if _, err := s.PlaceTombstones(context.Background(), Volume{ID: v, Name: "v"}, []FileRow{row}, "op"); err != nil {
		t.Fatal(err)
	}
	wantTombstoned(t, s, v, 1)
	return v, f
}

func wantTombstoned(t *testing.T, s *Store, volumeID int64, want int) {
	t.Helper()
	got, err := s.ListTombstoned(context.Background(), volumeID)
	if err != nil || len(got) != want {
		t.Fatalf("tombstoned = %v, %v; want %d", got, err, want)
	}
}

// endedAndRunning returns a run that was ended and one that goes on.
func endedAndRunning(t *testing.T, s *Store) (ended, running int64) {
	t.Helper()
	ctx := context.Background()
	ended, err := s.BeginRemoteVerifyRun(ctx)
	if err == nil {
		err = s.FinishRun(ctx, ended, RunStatusFailed, "ended from outside", 0)
	}
	if err == nil {
		running, err = s.BeginRemoteVerifyRun(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	return ended, running
}

// TestEndTombstonesNeedsAProofOnThatDestination: a verified record of each kind
// ends a tombstone, for its own destination alone, and a run that has ended ends
// none.
func TestEndTombstonesNeedsAProofOnThatDestination(t *testing.T) {
	const object = `INSERT INTO remote_objects (content_id, destination, uploaded_run_id, checksum_algo, checksum, verified_at_ns)
		SELECT id, 'x', 1, `
	const mirrorCopy = `INSERT INTO remote_paths (destination, folder_id, name, content_id, written_run_id, displaced_run_id, state, mtime_ns, checksum_algo, checksum, verified_at_ns)
		SELECT 'x', folder_id, name, content_id, 1, `
	pack := func(proof string) []string {
		return []string{
			`INSERT INTO packs (id, pack_key, size_bytes, member_count, created_run_id) VALUES (1, zeroblob(32), 1, 1, 1)`,
			`INSERT INTO pack_members (content_id, pack_id, byte_offset, byte_length) SELECT id, 1, 0, 1 FROM contents`,
			`INSERT INTO remote_packs (pack_id, destination, uploaded_run_id, checksum_algo, checksum, verified_at_ns) VALUES (1, 'x', 1, ` + proof + `)`,
		}
	}
	for name, tc := range map[string]struct {
		records []string
		ends    bool
	}{
		"object":                            {[]string{object + `'blake3', 'aa', 5 FROM contents`}, true},
		"object without its verification":   {[]string{object + `'blake3', 'aa', NULL FROM contents`}, false},
		"object without a checksum":         {[]string{object + `NULL, NULL, 5 FROM contents`}, false},
		"pack":                              {pack(`'blake3', 'aa', 5`), true},
		"pack without its verification":     {pack(`'blake3', 'aa', NULL`), false},
		"pack without a checksum":           {pack(`NULL, NULL, 5`), false},
		"mirror copy":                       {[]string{mirrorCopy + `NULL, 'live', 1, 'blake3', 'aa', 5 FROM files`}, true},
		"mirror copy in history":            {[]string{mirrorCopy + `1, 'displaced', 1, 'blake3', 'aa', 5 FROM files`}, true},
		"mirror copy found lost":            {[]string{mirrorCopy + `NULL, 'lost', 1, 'blake3', 'aa', 5 FROM files`}, false},
		"mirror copy without verification":  {[]string{mirrorCopy + `NULL, 'live', 1, 'blake3', 'aa', NULL FROM files`}, false},
		"mirror copy without a fingerprint": {[]string{mirrorCopy + `NULL, 'live', 1, NULL, NULL, 5 FROM files`}, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := openTestStore(t)
			v, _ := tombstonedFile(t, s)
			for _, q := range tc.records {
				if _, err := s.db.ExecContext(ctx, q); err != nil {
					t.Fatalf("seed %q: %v", q, err)
				}
			}
			ended, running := endedAndRunning(t, s)
			end := func(destination string, run int64, want int) {
				t.Helper()
				if err := s.EndTombstones(ctx, destination, run); err != nil {
					t.Fatal(err)
				}
				wantTombstoned(t, s, v, want)
			}
			end("x", ended, 1)
			end("y", running, 1)
			left := 1
			if tc.ends {
				left = 0
			}
			end("x", running, left)
		})
	}
}

// TestForgetFreedLossEndsTheTombstones: also with no loss on record, and not for
// a run that has ended.
func TestForgetFreedLossEndsTheTombstones(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	v, f := tombstonedFile(t, s)
	ended, running := endedAndRunning(t, s)

	if err := s.ForgetFreedLoss(ctx, "nas", f, ended); err != nil {
		t.Fatal(err)
	}
	wantTombstoned(t, s, v, 1)
	if err := s.ForgetFreedLoss(ctx, "nas", f, running); err != nil {
		t.Fatal(err)
	}
	wantTombstoned(t, s, v, 0)
}

// TestIndexRestoreEndsEveryTombstone: an index installed from a snapshot can't know
// what was proven after the snapshot.
func TestIndexRestoreEndsEveryTombstone(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "index.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v, _ := tombstonedFile(t, s)
	installed := filepath.Join(t.TempDir(), "installed.db")

	if _, err := PrepareSnapshotInstall(ctx, path, installed, "test"); err != nil {
		t.Fatal(err)
	}

	restored, err := Open(installed)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	wantTombstoned(t, restored, v, 0)
	wantTombstoned(t, s, v, 1)
}
