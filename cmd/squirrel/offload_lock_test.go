package main

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// TestCLILeavesAWorkingOffloadItsRecord: while the offload's process holds the
// folder's lock, `runs fail` refuses and a starting agent says that it left the
// run alone. Once the process is gone, the record can be ended.
func TestCLILeavesAWorkingOffloadItsRecord(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "index.db")
	s, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	vol, err := s.CreateVolume(ctx, "pics", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lock, err := s.LockOffload(vol.ID)
	if err != nil {
		t.Fatal(err)
	}
	runID, _, err := s.BeginOffloadRunIfClear(ctx, vol.ID)
	if err != nil {
		t.Fatal(err)
	}
	fail := []string{"--db", db, "runs", "fail", strconv.FormatInt(runID, 10)}

	_, err = runCLIExpectErr(t, fail...)
	if !strings.Contains(err.Error(), "offload that still works; end its process first") {
		t.Errorf("runs fail = %v", err)
	}
	var log bytes.Buffer
	if err := reapOrphanedRunsAtStartup(ctx, s, slog.New(slog.NewTextHandler(&log, nil))); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "left running offloads alone") {
		t.Errorf("agent log = %q", log.String())
	}

	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if out := runCLI(t, fail...); !strings.Contains(out, "as failed") {
		t.Errorf("runs fail once the process is gone = %q", out)
	}
}
