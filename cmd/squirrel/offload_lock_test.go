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

// TestCLILeavesAWorkingOffloadItsRecord: while the offload's process works,
// `runs fail` refuses and a starting agent says that it left the run alone.
// Once the process is gone, the record can be ended.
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
	runID, _, err := s.BeginOffloadRunIfClear(ctx, vol.ID)
	if err != nil {
		t.Fatal(err)
	}
	fail := []string{"--db", db, "runs", "fail", strconv.FormatInt(runID, 10)}

	_, err = runCLIExpectErr(t, fail...)
	if !strings.Contains(err.Error(), "is an offload's, and its process still works; end that process first") {
		t.Errorf("runs fail = %v", err)
	}
	var log bytes.Buffer
	if err := reapDeadRunsAtStartup(ctx, s, slog.New(slog.NewTextHandler(&log, nil))); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "left running runs alone") {
		t.Errorf("agent log = %q", log.String())
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if out := runCLI(t, fail...); !strings.Contains(out, "recorded as aborted") {
		t.Errorf("runs fail once the process is gone = %q", out)
	}
}

// TestCLIRestoreIntoTheFolderWaitsForAnOffload: while an offload holds the
// folder's lock, a restore into that folder is refused. A dry run and a restore
// elsewhere go on.
func TestCLIRestoreIntoTheFolderWaitsForAnOffload(t *testing.T) {
	m, db, _ := syncedMachine(t)
	held := holdOffload(t, m.cfgPath, db)
	restore := []string{"--config", m.cfgPath, "restore", "docs"}

	out, _ := runCLIExpectErr(t, append(restore, "--in-place")...)
	if !strings.Contains(out, "an offload or a restore of this folder is already running") {
		t.Errorf("restore into the folder beside an offload:\n%s", out)
	}
	runCLI(t, append(restore, "--in-place", "--dry-run")...)
	runCLI(t, append(restore, "--to", filepath.Join(t.TempDir(), "elsewhere"))...)

	held.letGo()
	<-held.done
	runCLI(t, append(restore, "--in-place")...)
}

// TestCLIOffloadWaitsForARestore holds the folder's lock as a restore into it
// does.
func TestCLIOffloadWaitsForARestore(t *testing.T) {
	ctx := context.Background()
	m, db, _ := syncedMachine(t)
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	vol, err := s.GetVolumeByName(ctx, "docs")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := s.LockOffload(vol.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()

	out, err := runAnyway([]string{"--config", m.cfgPath, "offload", "docs", "."})
	if err == nil || !strings.Contains(err.Error(), "an offload or a restore of this folder is already running") {
		t.Errorf("offload beside a restore = %v\n%s", err, out)
	}
}

// TestAResetLetsTheRunOfADeadOffloadBeEnded: a reset holds the offloads out
// without taking the lock that says a folder's offload still works.
func TestAResetLetsTheRunOfADeadOffloadBeEnded(t *testing.T) {
	db := filepath.Join(t.TempDir(), "index.db")
	s, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	vol, err := s.CreateVolume(t.Context(), "pics", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	killed, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	runID, _, err := killed.BeginOffloadRunIfClear(t.Context(), vol.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := killed.Close(); err != nil {
		t.Fatal(err)
	}
	release, err := holdDestination(t.Context(), s, "backup")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	runCLI(t, "--db", db, "runs", "fail", strconv.FormatInt(runID, 10))
}
