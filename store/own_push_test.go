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
		to          PushKind // the kind it counts for, 0 for none
	}{
		{"destination push", sql.NullInt64{}, sql.NullBool{}, PushToDestination},
		{"destination push with the older flag", sql.NullInt64{}, flag, PushToDestination},
		{"node push", peer, flag, PushToPeer},
		{"received push, or a node push from before the flag", peer, sql.NullBool{}, 0},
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
		if row.to != 0 {
			newestOwn = id
		}
		for _, to := range []PushKind{PushToDestination, PushToPeer} {
			want := int64(0)
			if row.to == to {
				want = id
			}
			requirePushLookups(t, s, v.ID, row.destination, to, want)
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

// requirePushLookups checks that each lookup of pushes of kind to finds run
// want, or none when want is 0.
func requirePushLookups(t *testing.T, s *Store, volumeID int64, destination string, to PushKind, want int64) {
	t.Helper()
	ctx := context.Background()
	pushed, err := s.LastSuccessfulWholeVolumePushRunID(ctx, volumeID, destination, to)
	if err != nil {
		t.Fatal(err)
	}
	successful, err := s.LatestSuccessfulSyncRun(ctx, volumeID, destination, to)
	if err != nil && !IsNotFound(err) {
		t.Fatal(err)
	}
	finished, err := s.LatestFinishedPush(ctx, volumeID, destination, to)
	if err != nil && !IsNotFound(err) {
		t.Fatal(err)
	}
	if pushed != want || successful.ID != want || finished.ID != want {
		t.Errorf("%s, kind %d: push %d, successful %d, finished %d, want %d", destination, to, pushed, successful.ID, finished.ID, want)
	}
}
