package store

import (
	"bytes"
	"context"
	"testing"
	"time"
)

// TestPendingFingerprintCountJudgesEachContentOnce: many lost copies of one
// content are counted in a time that grows with their number, well inside the
// deadline that a count growing with its square misses.
func TestPendingFingerprintCountJudgesEachContentOnce(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vol, err := s.CreateVolume(ctx, "pics", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.BeginRun(ctx, RunKindSync, vol.ID, "usb")
	if err != nil {
		t.Fatal(err)
	}
	seed := FileRow{VolumeID: vol.ID, Path: "seed", Blake3: bytes.Repeat([]byte{1}, 32), SizeBytes: 1,
		Status: StatusPresent, FirstSeenRunID: run, LastSeenRunID: run}
	if err := s.Upsert(ctx, seed, nil); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 5000)
		 INSERT INTO files (folder_id, name, content_id, mtime_ns, status, first_seen_run_id, last_seen_run_id, indexed_at_ns)
		 SELECT folder_id, 'f' || i, content_id, 0, 'present', first_seen_run_id, last_seen_run_id, 0 FROM files, n`,
		`INSERT INTO remote_paths (destination, folder_id, name, content_id, written_run_id, state, mtime_ns)
		 SELECT 'usb', folder_id, name, content_id, first_seen_run_id, 'lost', 0 FROM files`,
	} {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}

	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	pending, err := s.CountVolumeContentsPendingFingerprint(bounded, vol.ID, "usb")
	if err != nil || pending != 1 {
		t.Fatalf("pending = %d, %v; want 1", pending, err)
	}
}
