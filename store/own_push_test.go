package store

import (
	"context"
	"database/sql"
	"testing"
)

// TestOnlyOwnPushesCountAsSyncs: of the sync rows that this version and
// earlier ones wrote, those that record a push of this node answer the
// last-sync lookups. A row of unknown direction stays out.
func TestOnlyOwnPushesCountAsSyncs(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	v, err := s.CreateVolume(ctx, "photos", "/photos")
	if err != nil {
		t.Fatal(err)
	}
	nas, err := s.GetOrCreateOriginNode(ctx, "nas")
	if err != nil {
		t.Fatal(err)
	}
	peer := sql.NullInt64{Int64: nas.ID, Valid: true}
	flag := sql.NullBool{Valid: true}
	rows := []struct {
		destination string
		peer        sql.NullInt64
		shallow     sql.NullBool
		own         bool
	}{
		{"destination push", sql.NullInt64{}, sql.NullBool{}, true},
		{"destination push with the older flag", sql.NullInt64{}, flag, true},
		{"node push", peer, flag, true},
		{"received push, or a node push from before the flag", peer, sql.NullBool{}, false},
	}
	var newestOwn int64
	for _, row := range rows {
		res, err := s.db.ExecContext(ctx, `
			INSERT INTO runs (kind, volume_id, destination, started_at_ns, status, file_count, peer_node_id, shallow)
			VALUES ('sync', ?, ?, 1, 'success', 0, ?, ?)`, v.ID, row.destination, row.peer, row.shallow)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		want := int64(0)
		if row.own {
			want, newestOwn = id, id
		}
		pushed, err := s.LastSuccessfulWholeVolumePushRunID(ctx, v.ID, row.destination)
		if err != nil {
			t.Fatal(err)
		}
		successful, err := s.LatestSuccessfulSyncRun(ctx, v.ID, row.destination)
		if err != nil && !IsNotFound(err) {
			t.Fatal(err)
		}
		finished, err := s.LatestFinishedRun(ctx, RunKindSync, v.ID, row.destination)
		if err != nil && !IsNotFound(err) {
			t.Fatal(err)
		}
		if pushed != want || successful.ID != want || finished.ID != want {
			t.Errorf("%s: push %d, successful %d, finished %d, want %d", row.destination, pushed, successful.ID, finished.ID, want)
		}
	}
	latest, err := s.LatestSuccessfulRunsByVolumeAndKind(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := latest[v.ID][RunKindSync].ID; got != newestOwn {
		t.Errorf("last sync of the volume is run %d, want this node's newest push %d", got, newestOwn)
	}
}
