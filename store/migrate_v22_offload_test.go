package store_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

const v21Photo = "a photo from before the upgrade"

// seedV21 records, the way a schema-21 index holds it, one file of volume
// pics, a successful sync to usb and to offsite, and for each a
// component at a high run. That schema names no source: usb's
// stands for this node's own, offsite's for one a pull brought in.
func seedV21(t *testing.T, dbPath, volDir string) {
	t.Helper()
	ctx := context.Background()
	db, err := store.BuildIndexAtVersion(ctx, dbPath, "lap", 21)
	if err != nil {
		t.Fatalf("build schema 21: %v", err)
	}
	defer db.Close()
	photo := filepath.Join(volDir, "a.txt")
	if err := os.WriteFile(photo, []byte(v21Photo), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(photo)
	if err != nil {
		t.Fatal(err)
	}
	digest := blake3.Sum256([]byte(v21Photo))
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO volumes (id, name, path) VALUES (1, 'pics', ?)`, []any{volDir}},
		{`INSERT INTO runs (id, kind, volume_id, destination, started_at_ns, ended_at_ns, status) VALUES
			(1, 'index', 1, NULL, 1, 2, 'success'), (2, 'sync', 1, 'usb', 3, 4, 'success'), (3, 'sync', 1, 'offsite', 5, 6, 'success')`, nil},
		{`INSERT INTO folders (id, volume_id, parent_id, path) VALUES (1, 1, NULL, '')`, nil},
		{`INSERT INTO contents (id, blake3, size_bytes, origin_node_id, origin_run_id) VALUES (1, ?, ?, NULL, 1)`, []any{digest[:], len(v21Photo)}},
		{`INSERT INTO files (folder_id, name, content_id, mtime_ns, status, first_seen_run_id, last_seen_run_id, indexed_at_ns)
			VALUES (1, 'a.txt', 1, ?, 'present', 1, 1, 2)`, []any{info.ModTime().UnixNano()}},
		{`INSERT INTO destination_run_ids (volume_id, destination, origin_node_id, origin_run_id, updated_at_ns, verify_method)
			SELECT 1, 'usb', id, 1000, 7, 'fingerprint-verified' FROM nodes WHERE name = 'lap'
			UNION ALL SELECT 1, 'offsite', id, 1000, 7, 'fingerprint-verified' FROM nodes WHERE name = 'lap'`, nil},
	} {
		if _, err := db.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed %q: %v", stmt.sql, err)
		}
	}
}

// TestOffloadOnAnUpgradedIndexWaitsForTheNextPush: a component that nothing
// says when it was verified frees nothing and status does not count it, until
// this node's next push renews it at whatever run that push covers.
func TestOffloadOnAnUpgradedIndexWaitsForTheNextPush(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	volDir, dbPath := filepath.Join(root, "pics"), filepath.Join(root, "index.db")
	if err := os.MkdirAll(volDir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedV21(t, dbPath, volDir)
	s, err := store.OpenWithOptions(dbPath, store.OpenOptions{NodeName: "lap"})
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	cfg := v21Config(t, root, volDir)
	if _, err := index.Index(ctx, s, volDir, index.Options{Name: "pics"}); err != nil {
		t.Fatalf("index: %v", err)
	}

	report, err := status.Build(ctx, s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range report.Volumes[0].Targets {
		if got := status.DurableLabel(target); got == "yes" {
			t.Errorf("status says %s is durable = %q before any push of this binary", target.Name, got)
		}
	}
	res := offloadPhoto(t, s, cfg, volDir)
	for _, f := range res.Failures {
		if f.Kind != offload.FailureNoEvidence {
			t.Errorf("before a push: %s refuses as %q, want the old component ignored", f.Target, f.Kind)
		}
	}
	if _, err := os.Lstat(filepath.Join(volDir, "a.txt")); err != nil || len(res.Failures) != 2 {
		t.Fatalf("before a push: file %v, result %+v; want it kept and both targets refusing", err, res)
	}

	for _, name := range []string{"usb", "offsite"} {
		pair := sync.Pair{Volume: cfg.Volumes["pics"], Destination: cfg.Destinations[name]}
		if rep, err := sync.RunPair(ctx, s, nil, pair, sync.Options{Init: true}); err != nil || rep.Status != store.RunStatusSuccess {
			t.Fatalf("push to %s: status=%q err=%v warnings=%v", name, rep.Status, err, rep.Warnings)
		}
	}
	if res := offloadPhoto(t, s, cfg, volDir); res.Outcome != offload.OutcomeOffloaded {
		t.Fatalf("after the pushes = %+v, want it offloaded", res)
	}
}

func looksAt(cfg *config.Config, source string) map[string]offload.Look {
	looks := map[string]offload.Look{}
	for name, dest := range cfg.Destinations {
		looks[name] = sync.DestinationLook(dest, source)
	}
	return looks
}

func v21Config(t *testing.T, root, volDir string) *config.Config {
	t.Helper()
	body := fmt.Sprintf("[volumes.pics]\npath = %q\nsync_to = [\"usb\", \"offsite\"]\noffload_requires = [\"usb\", \"offsite\"]\n", volDir)
	for _, name := range []string{"usb", "offsite"} {
		body += fmt.Sprintf("[destinations.%s]\ntype = \"local\"\nroot = %q\nformat = \"encrypted\"\n", name, filepath.Join(root, name))
	}
	path := filepath.Join(root, "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	key := []byte("AGE-SECRET-KEY-PQ-17USVN837Y6L9SGY3TA9NYJLNTXQRE3W9G4JV32YG54MGXELCQ6ZSDVXHLM\n")
	if err := os.WriteFile(filepath.Join(root, "key.txt"), key, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func offloadPhoto(t *testing.T, s *store.Store, cfg *config.Config, volDir string) offload.FileResult {
	t.Helper()
	rep, err := offload.Offload(context.Background(), s, volDir, offload.Options{
		Name: "pics", Paths: []string{"a.txt"}, Require: []string{"usb", "offsite"}, RequireDests: cfg.Destinations, Looks: looksAt(cfg, volDir),
		KeyRefusal: func([]string) (string, string) { return "", "" },
	})
	if err != nil || len(rep.Results) != 1 {
		t.Fatalf("offload: %+v, %v", rep.Results, err)
	}
	return rep.Results[0]
}
