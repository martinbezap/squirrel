package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

// openAtSchemaVersion creates the index at path and migrates it no further than
// version.
func openAtSchemaVersion(t *testing.T, path string, version int) *Store {
	t.Helper()
	ctx := context.Background()
	db, err := openSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_version (version INTEGER NOT NULL PRIMARY KEY) STRICT`); err != nil {
		t.Fatal(err)
	}
	if err := applyV5(ctx, db); err != nil {
		t.Fatal(err)
	}
	registry := buildMigrations(migrationCtx{nodeName: "old"})
	end := slices.IndexFunc(registry, func(m migration) bool { return m.version > version })
	if _, err := runMigrations(ctx, db, freshSchemaBaseline, registry[:end]); err != nil {
		t.Fatal(err)
	}
	return &Store{db: db, path: path}
}

// TestMigrateV35ToV36AddsTheLossColumns: an index of version 35 with a standing
// alarm, withdrawn proofs and a lost mirror row upgrades. Its records know of no
// loss, the alarm stays, and the row blocks no acknowledgement.
func TestMigrateV35ToV36AddsTheLossColumns(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "index.db")
	old := openAtSchemaVersion(t, path, 35)
	for _, q := range []string{
		`INSERT INTO runs (kind, started_at_ns, status) VALUES ('audit', 1, 'success')`,
		`INSERT INTO contents (blake3, size_bytes) VALUES (zeroblob(32), 5)`,
		`INSERT INTO remote_objects (content_id, destination, uploaded_run_id, checksum_algo, checksum) SELECT id, 'vault', 1, 'sha256', 'aa' FROM contents`,
		`INSERT INTO packs (pack_key, size_bytes, member_count, created_run_id) VALUES (zeroblob(32), 9, 1, 1)`,
		`INSERT INTO remote_packs (pack_id, destination, uploaded_run_id, checksum_algo, checksum) SELECT id, 'vault', 1, 'sha256', 'bb' FROM packs`,
		`INSERT INTO destination_alarms (destination, kind, detail, raised_run_id, raised_at_ns) VALUES ('vault', 'verify-mismatch', 'd', 1, 2)`,
		`INSERT INTO volumes (name, path) VALUES ('v', '/v')`,
		`INSERT INTO folders (volume_id, path) SELECT id, '' FROM volumes`,
		`INSERT INTO files (folder_id, name, content_id, mtime_ns, status, first_seen_run_id, last_seen_run_id, indexed_at_ns) SELECT f.id, 'a.txt', c.id, 1, 'offloaded', 1, 1, 1 FROM folders f, contents c`,
		`INSERT INTO remote_paths (destination, folder_id, name, content_id, written_run_id, state, mtime_ns) SELECT 'vault', folder_id, name, content_id, 1, 'lost', 1 FROM files`,
	} {
		if _, err := old.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	if err := old.db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	for _, table := range []string{"remote_objects", "remote_packs"} {
		var records, unknown int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(lost_run_id IS NULL AND loss_acknowledged_at_ns IS NULL), 0) FROM `+table).Scan(&records, &unknown); err != nil {
			t.Fatal(err)
		}
		if records != 1 || unknown != 1 {
			t.Errorf("%s: %d record(s), %d without a loss, want one of each", table, records, unknown)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE `+table+` SET loss_acknowledged_at_ns = 3`); err == nil {
			t.Errorf("%s takes an acknowledgement without a loss", table)
		}
	}
	var lost, withRun int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(lost_run_id) FROM remote_paths WHERE state = 'lost'`).Scan(&lost, &withRun); err != nil {
		t.Fatal(err)
	}
	if lost != 1 || withRun != 0 {
		t.Errorf("remote_paths: %d lost row(s), %d with a run, want one without", lost, withRun)
	}
	if _, err := s.GetDestinationAlarm(ctx, "vault"); err != nil {
		t.Errorf("alarm after the upgrade: %v", err)
	}
	losses, err := s.AcknowledgeDestinationAlarm(ctx, "vault", "tester", 0)
	if err != nil || len(losses) != 1 || losses[0].Copy == nil || losses[0].Copy.Path != "a.txt" {
		t.Errorf("acknowledgement after the upgrade = %v, %v; want the alarm cleared and the lost copy named", losses, err)
	}
}
