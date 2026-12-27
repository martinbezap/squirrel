package store_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/store"
)

// openUpgradedIndex builds a schema-21 index of volume pics with one offloaded
// file, pushed to the destinations the way that version recorded each, and
// upgrades it. A mirror and a kopia repository got evidence for the whole
// volume and no record per file, a shallow mirror got neither, and a
// content-addressed store got a record of the file.
func openUpgradedIndex(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := store.BuildIndexAtVersion(ctx, dbPath, "lap", 21)
	if err != nil {
		t.Fatalf("build schema 21: %v", err)
	}
	digest := blake3.Sum256([]byte("an offloaded photo"))
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO volumes (id, name, path) VALUES (1, 'pics', '/pics')`, nil},
		{`INSERT INTO runs (id, kind, volume_id, destination, started_at_ns, ended_at_ns, status) VALUES
			(1, 'index', 1, NULL, 1, 2, 'success'), (2, 'sync', 1, 'mirror', 3, 4, 'success'),
			(3, 'sync', 1, 'shallow', 5, 6, 'success'), (4, 'sync', 1, 'archive', 7, 8, 'success'),
			(5, 'sync', 1, 'kopia', 9, 10, 'success')`, nil},
		{`INSERT INTO folders (id, volume_id, parent_id, path) VALUES (1, 1, NULL, '')`, nil},
		{`INSERT INTO contents (id, blake3, size_bytes, origin_node_id, origin_run_id) VALUES (1, ?, 18, NULL, 1)`, []any{digest[:]}},
		{`INSERT INTO files (folder_id, name, content_id, mtime_ns, status, first_seen_run_id, last_seen_run_id, indexed_at_ns)
			VALUES (1, 'a.jpg', 1, 1, 'offloaded', 1, 1, 2)`, nil},
		{`INSERT INTO remote_objects (content_id, destination, uploaded_run_id) VALUES (1, 'archive', 4)`, nil},
		{`INSERT INTO destination_run_ids (volume_id, destination, origin_node_id, origin_run_id, updated_at_ns, verify_method)
			SELECT 1, d.name, n.id, 1, 11, d.method FROM nodes n,
				(SELECT 'mirror' AS name, 'blake3' AS method UNION ALL SELECT 'archive', 'presence+size'
				 UNION ALL SELECT 'kopia', 'kopia-verify' UNION ALL SELECT 'pulled', 'blake3') d
			WHERE n.name = 'lap'`, nil},
		{`INSERT INTO destination_run_ids_history (volume_id, destination, origin_node_id, origin_run_id, at_ns, verify_method)
			SELECT volume_id, destination, origin_node_id, origin_run_id, updated_at_ns, verify_method FROM destination_run_ids`, nil},
	} {
		if _, err := db.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed %q: %v", stmt.sql, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := store.OpenWithOptions(dbPath, store.OpenOptions{NodeName: "lap"})
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func checkMayHold(t *testing.T, s *store.Store, want map[string]bool) {
	t.Helper()
	for destination, may := range want {
		got, err := s.DestinationMayHoldUnrecorded(context.Background(), 1, destination)
		if err != nil || got != may {
			t.Errorf("may %q hold files without a record = %v (err %v), want %v", destination, got, err, may)
		}
	}
}

// TestDestinationMayHoldUnrecorded: an older version's mirror, shallow mirror
// and kopia repository may hold files the index records no upload of, until a
// reset of the destination.
func TestDestinationMayHoldUnrecorded(t *testing.T) {
	ctx := context.Background()
	s := openUpgradedIndex(t)
	checkMayHold(t, s, map[string]bool{
		"mirror": true, "shallow": true, "kopia": true, "pulled": true,
		"archive": false, "never-synced": false,
	})
	if _, _, err := s.ResetDestination(ctx, "mirror"); err != nil {
		t.Fatal(err)
	}
	checkMayHold(t, s, map[string]bool{"mirror": false, "kopia": true})
}

// TestDestinationMayHoldUnrecordedAfterALaterPush: a later push that records
// its own files leaves the older mirror's unrecorded ones possible.
func TestDestinationMayHoldUnrecordedAfterALaterPush(t *testing.T) {
	ctx := context.Background()
	s := openUpgradedIndex(t)
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InsertRemoteObject(ctx, store.RemoteObject{ContentID: 1, Destination: "mirror", UploadedRunID: 2}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDestinationRunIDVerified(ctx, 1, "mirror", self.ID, 1, store.VerifyMethodFingerprint, false); err != nil {
		t.Fatal(err)
	}
	checkMayHold(t, s, map[string]bool{"mirror": true})
}
