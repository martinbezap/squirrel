package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// recordWhatIsGone leaves in the index what an older version recorded for
// parts squirrel no longer has: a sync to a Kopia repository named repo with
// its evidence for the whole volume, an audit run and a hook run.
func recordWhatIsGone(t *testing.T, dbPath, volumeDir string) {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	v, err := s.GetOrCreateVolume(ctx, volumeDir)
	if err != nil {
		t.Fatalf("GetOrCreateVolume: %v", err)
	}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatalf("GetSelfNode: %v", err)
	}
	run, blocker, err := s.BeginSyncRunIfClear(ctx, store.SyncRunSpec{VolumeID: v.ID, Destination: "repo"})
	if err != nil || blocker != nil {
		t.Fatalf("BeginSyncRunIfClear: err=%v blocker=%+v", err, blocker)
	}
	if err := s.FinishRun(ctx, run, store.RunStatusSuccess, "", 1); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	if err := s.UpsertDestinationRunIDVerified(ctx, v.ID, "repo", self.ID, run, store.VerifyMethodKopia, false); err != nil {
		t.Fatalf("UpsertDestinationRunIDVerified: %v", err)
	}
	insertOldRows(t, dbPath, v.ID)
}

func insertOldRows(t *testing.T, dbPath string, volumeID int64) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	for _, statement := range []string{
		`INSERT INTO runs (kind, volume_id, started_at_ns, ended_at_ns, status) VALUES ('audit', ?1, 1, 2, 'success')`,
		`INSERT INTO hook_runs (volume_id, trigger, changed, started_at_ns, ended_at_ns, status, exit_code)
		 VALUES (?1, 'interval', 0, 1, 2, 'success', 0)`,
	} {
		if _, err := db.Exec(statement, volumeID); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

func TestAnIndexWithWhatIsGoneStillWorks(t *testing.T) {
	f, volumeDir := writeOffloadConfig(t, []string{"vault"}, "vault")
	writeTestFile(t, filepath.Join(volumeDir, "a.txt"), "alpha")
	cli := func(args ...string) string {
		return runCLI(t, append([]string{"--config", f.configPath}, args...)...)
	}
	cli("index", "pics")
	recordWhatIsGone(t, f.dbPath, volumeDir)

	cli("sync", "pics", "--init")
	cli("verify")
	cli("status")
	cli("db", "check")
	runs := cli("runs")
	for _, want := range []string{"audit", "repo"} {
		if !strings.Contains(runs, want) {
			t.Errorf("runs lacks %q:\n%s", want, runs)
		}
	}
	if out := cli("offload", "pics", "."); !strings.Contains(out, "offloaded=1 not_durable=0 drift=0 errors=0") {
		t.Errorf("offload:\n%s", out)
	}
}

// A Kopia copy the index recorded proves nothing to offload, whatever the name
// stands for now.
func TestOffloadGetsNothingFromARecordedKopiaCopy(t *testing.T) {
	t.Run("the name is a packed destination now", func(t *testing.T) {
		f, volumeDir := writeOffloadConfig(t, []string{"repo"}, "repo")
		file := filepath.Join(volumeDir, "a.txt")
		writeTestFile(t, file, "alpha")
		runCLI(t, "--config", f.configPath, "index", "pics")
		recordWhatIsGone(t, f.dbPath, volumeDir)

		out := runCLI(t, "--config", f.configPath, "offload", "pics", ".")

		if !strings.Contains(out, "offloaded=0 not_durable=1") {
			t.Errorf("offload:\n%s", out)
		}
		if _, err := os.Stat(file); err != nil {
			t.Errorf("a.txt is gone: %v", err)
		}
	})
	t.Run("the destination is gone from the config", func(t *testing.T) {
		f, volumeDir := writeOffloadConfig(t, []string{"repo"})
		file := filepath.Join(volumeDir, "a.txt")
		writeTestFile(t, file, "alpha")
		runCLI(t, "--config", f.configPath, "index", "pics")
		recordWhatIsGone(t, f.dbPath, volumeDir)

		_, err := runCLIExpectErr(t, "--config", f.configPath, "offload", "pics", ".")

		if !strings.Contains(err.Error(), "declared neither as a destination nor as a node") {
			t.Errorf("offload = %v", err)
		}
		if _, err := os.Stat(file); err != nil {
			t.Errorf("a.txt is gone: %v", err)
		}
	})
}
