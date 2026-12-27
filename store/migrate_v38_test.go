package store

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"testing"
)

// everyRow reads every row of every table of the index.
func everyRow(t *testing.T, s *Store) map[string]string {
	t.Helper()
	ctx := context.Background()
	tables, err := queryRows(ctx, s.db, `SELECT name FROM sqlite_master WHERE type = 'table'`,
		func(sc rowScanner) (name string, err error) { err = sc.Scan(&name); return name, err })
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, table := range tables {
		rows, err := s.db.QueryContext(ctx, `SELECT * FROM `+table)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		values, targets := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		for rows.Next() {
			if err := rows.Scan(targets...); err != nil {
				t.Fatal(err)
			}
			out[table] += fmt.Sprintln(values...)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestMigrateV37ToV38KeepsEverything(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "index.db")
	old := openAtSchemaVersion(t, path, 37)
	for _, q := range []string{
		`INSERT INTO runs (kind, started_at_ns, status) VALUES ('audit', 1, 'success')`,
		`INSERT INTO contents (blake3, size_bytes) VALUES (zeroblob(32), 5)`,
		`INSERT INTO volumes (name, path) VALUES ('v', '/v')`,
		`INSERT INTO folders (volume_id, path) SELECT id, '' FROM volumes`,
		`INSERT INTO files (folder_id, name, content_id, mtime_ns, status, first_seen_run_id, last_seen_run_id, indexed_at_ns, status_changed_run_id) SELECT f.id, 'a.txt', c.id, 1, 'offloaded', 1, 1, 1, 1 FROM folders f, contents c`,
		`INSERT INTO remote_paths (destination, folder_id, name, content_id, written_run_id, state, mtime_ns, lost_run_id) SELECT 'vault', folder_id, name, content_id, 1, 'lost', 1, 1 FROM files`,
		`INSERT INTO freed_losses (machine, folder_id, name, content_id, freed_run_id, lost_run_id) SELECT 'nas', folder_id, name, content_id, 1, 1 FROM files`,
		`INSERT INTO destination_alarms (destination, kind, detail, raised_run_id, raised_at_ns) VALUES ('vault', 'verify-mismatch', 'd', 1, 2)`,
	} {
		if _, err := old.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	before := everyRow(t, old)
	if err := old.db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	after := everyRow(t, s)
	delete(before, "schema_version")
	delete(after, "schema_version")
	if !maps.Equal(after, before) {
		t.Errorf("rows after the upgrade = %q, want %q", after, before)
	}
	placed, err := s.ListTombstoned(ctx, 1)
	if err != nil || len(placed) != 0 {
		t.Errorf("tombstones after the upgrade = %v, %v; want none", placed, err)
	}
}
