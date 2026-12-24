package store

import (
	"context"
	"slices"
	"testing"
)

// TestMigrateV34ToV35AddsTheKeyColumn takes the column away, as a v34 index
// has it, and replays the v35 step: the records that were there name no key,
// and a new one holds its keys.
func TestMigrateV34ToV35AddsTheKeyColumn(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	contentID, runID := remoteObjectFixture(t, s)
	for _, q := range []string{
		`ALTER TABLE remote_objects DROP COLUMN key_fingerprints`,
		`ALTER TABLE remote_packs DROP COLUMN key_fingerprints`,
		`DELETE FROM schema_version WHERE version = 35`,
		`INSERT INTO remote_objects (content_id, destination, uploaded_run_id) SELECT id, 'old', (SELECT MAX(id) FROM runs) FROM contents`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}

	if err := migrateV34ToV35(ctx, s.db); err != nil {
		t.Fatalf("migrateV34ToV35: %v", err)
	}
	keys := []string{"0123456789abcdef", "fedcba9876543210"}
	if err := s.InsertRemoteObject(ctx, RemoteObject{ContentID: contentID, Destination: "new", UploadedRunID: runID, KeyFingerprints: keys}); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
	packID := landPack(t, s, makeVolume(t, s, "/packs"), contentID, "new", 0x07)

	for destination, want := range map[string][]string{"old": nil, "new": keys} {
		got, err := s.GetRemoteObject(ctx, contentID, destination)
		if err != nil || !slices.Equal(got.KeyFingerprints, want) {
			t.Errorf("object on %q: keys %v (err %v), want %v", destination, got.KeyFingerprints, err, want)
		}
	}
	if got, err := s.GetRemotePack(ctx, packID, "new"); err != nil || got.KeyFingerprints != nil {
		t.Errorf("pack without keys: %v, err %v", got.KeyFingerprints, err)
	}
}
