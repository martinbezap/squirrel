package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// freeRequiring records an offload run that required targets and frees rel.
func freeRequiring(t *testing.T, s *Store, volumeID int64, rel, targets string, d byte) {
	t.Helper()
	ctx := context.Background()
	indexRun := makeRun(t, s, volumeID)
	row := upsertPresent(t, s, volumeID, indexRun, rel, d)
	if err := s.FinishRun(ctx, indexRun, RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}
	run, _, err := s.BeginOffloadRunIfClear(ctx, volumeID)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		s.AppendRunAudit(ctx, RunAuditEntry{RunID: run, Transition: TransitionOffloadRequire, Note: targets}),
		s.MarkOffloaded(ctx, volumeID, rel, row.ContentID, run),
		s.FinishRun(ctx, run, RunStatusSuccess, "", 1),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func freedOn(t *testing.T, s *Store, machine string) []FreedOnWord {
	t.Helper()
	files, err := s.ListFilesFreedOn(context.Background(), machine)
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestListFilesFreedOnMatchesTheWholeName: machine names may hold - and _.
func TestListFilesFreedOnMatchesTheWholeName(t *testing.T) {
	s := openTestStore(t)
	v := makeVolume(t, s, "/v")
	freeRequiring(t, s, v, "a.txt", "nas_2 archive", 1)
	freeRequiring(t, s, v, "b.txt", "archive nas-2", 2)
	freeRequiring(t, s, v, "sub/c.txt", "archive nas", 3)

	for machine, want := range map[string]string{"nas": "sub/c.txt", "nas_2": "a.txt", "nas-2": "b.txt", "nas2": "", "na": ""} {
		files := freedOn(t, s, machine)
		got := ""
		if len(files) == 1 {
			got = files[0].Path
		}
		if got != want || len(files) > 1 {
			t.Errorf("freed on %s = %+v, want %q", machine, files, want)
		}
	}
	if got := freedOn(t, s, "archive"); len(got) != 3 {
		t.Errorf("freed on archive = %+v, want all three", got)
	}
}

// loseFreed records, in a verify run of its own, that nas lost f, and ends the
// run as a pass does when finished.
func loseFreed(t *testing.T, s *Store, f FreedOnWord, finished bool) int64 {
	t.Helper()
	ctx := context.Background()
	run, err := s.BeginRemoteVerifyRun(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, recorded, err := s.RecordFreedLoss(ctx, "nas", f, run, "lost"); err != nil || !recorded {
		t.Fatalf("RecordFreedLoss: recorded=%v err=%v", recorded, err)
	}
	if finished {
		for _, err := range []error{
			s.AppendRunAudit(ctx, RunAuditEntry{RunID: run, Transition: TransitionVerifyDestination, Note: "destination=nas"}),
			s.FinishRun(ctx, run, RunStatusPartial, "", 1),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	return run
}

func freedLossRecords(t *testing.T, s *Store) (all, open int) {
	t.Helper()
	if err := s.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*), COUNT(*) - COUNT(loss_acknowledged_at_ns) FROM freed_losses`).Scan(&all, &open); err != nil {
		t.Fatal(err)
	}
	return all, open
}

// TestAcknowledgeFreedLossNeedsAFinishedPass: a loss no finished verify pass
// reported is one nobody has read, and an open loss keeps the alarm.
func TestAcknowledgeFreedLossNeedsAFinishedPass(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	v := makeVolume(t, s, "/v")
	freeRequiring(t, s, v, "a.txt", "nas", 1)
	f := freedOn(t, s, "nas")[0]
	loseFreed(t, s, f, false)

	if _, err := s.AcknowledgeDestinationAlarm(ctx, "nas", "op", 0); !errors.Is(err, ErrUnreportedLoss) {
		t.Fatalf("acknowledge an unreported loss: err = %v", err)
	}
	later, err := s.BeginRemoteVerifyRun(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cleared, err := s.ClearDestinationAlarm(ctx, "nas", later); err != nil || cleared {
		t.Fatalf("clear under an open loss: cleared=%v err=%v", cleared, err)
	}

	loseFreed(t, s, f, true)
	losses, err := s.AcknowledgeDestinationAlarm(ctx, "nas", "op", 0)
	if err != nil || len(losses) != 1 || *losses[0].Freed != (FreedName{Volume: filepath.Base("/v"), Path: "a.txt"}) {
		t.Fatalf("acknowledged %+v, err %v; want a.txt", losses, err)
	}
	if all, open := freedLossRecords(t, s); all != 1 || open != 0 {
		t.Errorf("records = %d, %d open; want one acknowledged", all, open)
	}
}

// TestEndedRunForgetsNoFreedLoss: a run ended from outside drops no record.
func TestEndedRunForgetsNoFreedLoss(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	v := makeVolume(t, s, "/v")
	freeRequiring(t, s, v, "a.txt", "nas", 1)
	f := freedOn(t, s, "nas")[0]
	ended := loseFreed(t, s, f, true)

	if err := s.ForgetFreedLoss(ctx, "nas", f, ended); err != nil {
		t.Fatal(err)
	}
	upsertPresent(t, s, v, makeRun(t, s, v), "a.txt", 1)
	if err := s.ForgetPastFreedLosses(ctx, "nas", ended); err != nil {
		t.Fatal(err)
	}
	if all, _ := freedLossRecords(t, s); all != 1 {
		t.Fatalf("records = %d after an ended run, want the one", all)
	}

	running, err := s.BeginRemoteVerifyRun(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ForgetPastFreedLosses(ctx, "nas", running); err != nil {
		t.Fatal(err)
	}
	if all, _ := freedLossRecords(t, s); all != 0 {
		t.Errorf("records = %d, want the record of a file that is back gone", all)
	}
}

// TestPrepareSnapshotInstallReopensFreedLosses: a file can have come back and
// been lost again after the snapshot.
func TestPrepareSnapshotInstallReopensFreedLosses(t *testing.T) {
	ctx := context.Background()
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	s, err := Open(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	v := makeVolume(t, s, "/v")
	freeRequiring(t, s, v, "a.txt", "nas", 1)
	loseFreed(t, s, freedOn(t, s, "nas")[0], true)
	if _, err := s.AcknowledgeDestinationAlarm(ctx, "nas", "op", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	installed := filepath.Join(t.TempDir(), "installed.db")
	runID, err := PrepareSnapshotInstall(ctx, snapshot, installed, "snapshot=snapshot.db")
	if err != nil {
		t.Fatal(err)
	}

	s = openCopy(t, installed)
	var lostRun int64
	if err := s.db.QueryRowContext(ctx, `SELECT lost_run_id FROM freed_losses WHERE loss_acknowledged_at_ns IS NULL`).Scan(&lostRun); err != nil || lostRun != runID {
		t.Errorf("open loss of run %d, %v; want the index restore's run %d", lostRun, err, runID)
	}
}

// TestFreedOnWordSinceIsTheOldestRunWithAFileStillFreed also once the files of
// an older offload are back, and counts the volume's own alone.
func TestFreedOnWordSinceIsTheOldestRunWithAFileStillFreed(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	v := makeVolume(t, s, "/v")
	freeRequiring(t, s, makeVolume(t, s, "/w"), "other.txt", "nas", 9)
	freeRequiring(t, s, v, "a.txt", "nas", 1)
	freeRequiring(t, s, v, "b.txt", "nas", 2)
	startOfFreeing := func(rel string) int64 {
		row, err := s.GetByPath(ctx, v, rel)
		if err != nil {
			t.Fatal(err)
		}
		run, err := s.GetRun(ctx, row.StatusChangedRunID.Int64)
		if err != nil {
			t.Fatal(err)
		}
		return run.StartedAtNs
	}
	requireSince := func(want int64) {
		t.Helper()
		if got, err := s.FreedOnWordSince(ctx, v, "nas"); err != nil || got != want {
			t.Errorf("FreedOnWordSince = (%d, %v), want %d", got, err, want)
		}
	}
	first, second := startOfFreeing("a.txt"), startOfFreeing("b.txt")
	requireSince(first)
	upsertPresent(t, s, v, makeRun(t, s, v), "a.txt", 1)
	requireSince(second)
	upsertPresent(t, s, v, makeRun(t, s, v), "b.txt", 2)
	if got, err := s.FreedOnWordSince(ctx, v, "nas"); !IsNotFound(err) {
		t.Errorf("FreedOnWordSince with both back = (%d, %v), want none", got, err)
	}
}

// A file that a machine is recorded to have lost relies on it no more.
func TestFreedOnWordSinceLeavesOutWhatTheMachineLost(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	v := makeVolume(t, s, "/v")
	freeRequiring(t, s, v, "a.txt", "nas", 1)
	freeRequiring(t, s, v, "b.txt", "nas", 2)
	lose := func(i int) {
		t.Helper()
		if _, _, err := s.RecordFreedLoss(ctx, "nas", freedOn(t, s, "nas")[i], beginVerifyPass(t, s), "detail"); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.FreedOnWordSince(ctx, v, "nas")
	if err != nil {
		t.Fatal(err)
	}
	lose(0)
	if second, err := s.FreedOnWordSince(ctx, v, "nas"); err != nil || second <= first {
		t.Errorf("FreedOnWordSince without a.txt = (%d, %v), want after %d", second, err, first)
	}
	lose(1)
	if got, err := s.FreedOnWordSince(ctx, v, "nas"); !IsNotFound(err) {
		t.Errorf("FreedOnWordSince with both lost = (%d, %v), want none", got, err)
	}
}
