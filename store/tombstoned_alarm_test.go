package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

const (
	lostFreed = "unchecked=0 lacking_key=0 paths=0 offloaded=1 offloaded_missing=1"
	allHeld   = "unchecked=0 lacking_key=0 paths=0 offloaded=1 offloaded_missing=0"
)

// lostAtNas frees a.txt of a new volume on nas's word and has a verify pass find
// it gone there, which pass describes. It returns the volume and the pass's run.
func lostAtNas(t *testing.T, s *Store, pass recordedPass) (volumeID, runID int64) {
	t.Helper()
	volumeID = makeVolume(t, s, "/v")
	freeRequiring(t, s, volumeID, "a.txt", "nas", 1)
	runID = beginVerifyPass(t, s)
	if _, _, err := s.RecordFreedLoss(context.Background(), "nas", freedOn(t, s, "nas")[0], runID, "detail"); err != nil {
		t.Fatal(err)
	}
	endVerifyPass(t, s, runID, "nas", pass)
	return volumeID, runID
}

// countCleared counts the losses on record as acknowledged and the audit entries
// of ended alarms.
func countCleared(t *testing.T, s *Store) (n int) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM remote_objects WHERE loss_acknowledged_at_ns IS NOT NULL) +
		(SELECT COUNT(*) FROM remote_packs WHERE loss_acknowledged_at_ns IS NOT NULL) +
		(SELECT COUNT(*) FROM freed_losses WHERE loss_acknowledged_at_ns IS NOT NULL) +
		(SELECT COUNT(*) FROM runs_audit WHERE transition = ?)`, TransitionAlarmClear).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// acceptAtNas tombstones a.txt and reports whether that ended nas's alarm.
func acceptAtNas(t *testing.T, s *Store, volumeID int64) bool {
	t.Helper()
	f := freedOn(t, s, "nas")[0]
	row := FileRow{Path: f.Path, ContentID: f.contentID, StatusChangedRunID: sql.NullInt64{Int64: f.runID, Valid: true}}
	return accept(t, s, volumeID, row, "nas")
}

// accept tombstones row and reports whether that ended the alarm of place.
func accept(t *testing.T, s *Store, volumeID int64, row FileRow, place string) bool {
	t.Helper()
	ctx := context.Background()
	runID, err := s.PlaceTombstones(ctx, Volume{ID: volumeID, Name: "v"}, []FileRow{row}, "op")
	if err != nil {
		t.Fatal(err)
	}
	before := countCleared(t, s)
	_, err = s.AcknowledgeDestinationAlarm(ctx, place, "op", runID)
	if errors.Is(err, ErrAlarmStands) || errors.Is(err, ErrUnreportedLoss) {
		if _, err := s.GetDestinationAlarm(ctx, place); err != nil {
			t.Fatalf("the refusal left no alarm: %v", err)
		}
		if after := countCleared(t, s); after != before {
			t.Fatalf("the refusal left %d acknowledged losses and clear entries, want %d", after, before)
		}
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetDestinationAlarm(ctx, place); !IsNotFound(err) {
		t.Fatalf("alarm after it ended: %v", err)
	}
	return true
}

func TestTombstonesEndAnAlarmOnlyAfterACheckThatReportedAndCheckedEverything(t *testing.T) {
	partial := func(note string) recordedPass { return recordedPass{note, RunStatusPartial} }
	for name, tc := range map[string]struct {
		loss  recordedPass
		later []recordedPass
		ends  bool
	}{
		"reported":               {loss: partial(lostFreed), ends: true},
		"and a later clean pass": {loss: partial(lostFreed), later: []recordedPass{{allHeld, RunStatusSuccess}}, ends: true},
		"files left unchecked":   {loss: partial("unchecked=1 lacking_key=0 offloaded_missing=1")},
		"a key lacking":          {loss: partial("unchecked=0 lacking_key=1 offloaded_missing=1")},
		"the pass failed":        {loss: recordedPass{lostFreed, RunStatusFailed}},
		"the pass still runs":    {loss: recordedPass{lostFreed, runningPass}},
		"a later pass failed":    {loss: partial(lostFreed), later: []recordedPass{{allHeld, RunStatusFailed}}},
	} {
		t.Run(name, func(t *testing.T) {
			s := openTestStore(t)
			volumeID, _ := lostAtNas(t, s, tc.loss)
			for _, p := range tc.later {
				recordVerifyPass(t, s, "nas", p)
			}
			if got := acceptAtNas(t, s, volumeID); got != tc.ends {
				t.Errorf("ended = %v, want %v", got, tc.ends)
			}
		})
	}
}

// An alarm raised anew after its losses were acknowledged is about something
// else, which no tombstone answers.
func TestTombstonesKeepAnAlarmWithoutAnOpenLoss(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	volumeID, runID := lostAtNas(t, s, recordedPass{lostFreed, RunStatusPartial})
	if _, err := s.AcknowledgeDestinationAlarm(ctx, "nas", "op", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RaiseDestinationAlarm(ctx, "nas", AlarmKindVerifyMismatch, "something else", runID); err != nil {
		t.Fatal(err)
	}
	if acceptAtNas(t, s, volumeID) {
		t.Error("ended an alarm that had no open loss")
	}
}

// A reset forgot what an alarm that stood then was about, so only an operator
// ends it, also when a later loss is accepted.
func TestTombstonesKeepAnAlarmFromBeforeAReset(t *testing.T) {
	s := openTestStore(t)
	volumeID, _ := lostAtNas(t, s, recordedPass{lostFreed, RunStatusPartial})
	if _, _, err := s.ResetDestination(context.Background(), "nas"); err != nil {
		t.Fatal(err)
	}
	if acceptAtNas(t, s, volumeID) {
		t.Error("ended an alarm from before a reset")
	}
}

// An upload beside the lost one that has a fingerprint and no standing
// verification, without being lost, keeps the alarm, and so do uploads left of
// which none is proven.
func TestTombstonesKeepTheAlarmWhileAnUploadIsUnproven(t *testing.T) {
	const pack = `INSERT INTO packs (id, pack_key, size_bytes, member_count, created_run_id) VALUES (1, zeroblob(32), 1, 1, 1)`
	const packUpload = `INSERT INTO remote_packs (pack_id, destination, uploaded_run_id, checksum_algo, checksum) VALUES (1, 'disk', 1, 'sha256', 'sum')`
	for name, tc := range map[string]struct {
		unproven []string
		ends     bool
	}{
		"nothing else":       {ends: true},
		"an unproven object": {unproven: []string{`UPDATE remote_objects SET verified_at_ns = NULL WHERE lost_run_id IS NULL AND content_id = (SELECT MAX(content_id) FROM remote_objects)`}},
		"an unproven pack":   {unproven: []string{pack, packUpload}},
		"none left is proven": {unproven: []string{`UPDATE remote_objects SET checksum_algo = NULL, checksum = NULL, verified_at_ns = NULL
			WHERE lost_run_id IS NULL`}},
		"nothing is left": {unproven: []string{`DELETE FROM remote_objects WHERE lost_run_id IS NULL`}, ends: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := openTestStore(t)
			volumeID, row := lostOnDisk(t, s)
			for _, statement := range tc.unproven {
				if _, err := s.db.Exec(statement); err != nil {
					t.Fatal(err)
				}
			}
			if got := accept(t, s, volumeID, row, "disk"); got != tc.ends {
				t.Errorf("ended = %v, want %v", got, tc.ends)
			}
		})
	}
}

// lostOnDisk frees a.txt of a new volume, whose object on disk a verify pass
// then finds gone beside two that it holds. It returns the volume and the file.
func lostOnDisk(t *testing.T, s *Store) (int64, FileRow) {
	t.Helper()
	ctx := context.Background()
	volumeID := makeVolume(t, s, "/v")
	freeRequiring(t, s, volumeID, "a.txt", "disk", 1)
	lost, err := s.GetByPath(ctx, volumeID, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	indexRun := makeRun(t, s, volumeID)
	rows := []FileRow{lost, upsertPresent(t, s, volumeID, indexRun, "b.txt", 2), upsertPresent(t, s, volumeID, indexRun, "c.txt", 3)}
	for _, row := range rows {
		if err := s.InsertRemoteObject(ctx, RemoteObject{ContentID: row.ContentID, Destination: "disk", UploadedRunID: indexRun,
			ChecksumAlgo: sql.NullString{String: "sha256", Valid: true}, Checksum: sql.NullString{String: "sum", Valid: true},
			VerifiedAtNs: sql.NullInt64{Int64: 1, Valid: true}}); err != nil {
			t.Fatal(err)
		}
	}
	loseOnDisk(t, s, lost)
	return volumeID, lost
}

// loseOnDisk has a verify pass find the object of row gone from disk.
func loseOnDisk(t *testing.T, s *Store, row FileRow) {
	t.Helper()
	pass := beginVerifyPass(t, s)
	alarm := DestinationAlarm{Destination: "disk", Kind: AlarmKindVerifyMismatch, RaisedRunID: pass}
	if _, err := s.LoseUpload(context.Background(), ObjectUpload, row.ContentID, alarm, true); err != nil {
		t.Fatal(err)
	}
	endVerifyPass(t, s, pass, "disk", recordedPass{"missing=1 unchecked=0 lacking_key=0 paths=0", RunStatusPartial})
}

// A lost content keeps the alarm while a file of it is on disk, though another
// one is tombstoned, and so does one without any file left to accept, as the
// earlier version of a changed file is.
func TestTombstonesKeepTheAlarmOfALossThatNoTombstoneCovers(t *testing.T) {
	ctx := context.Background()
	for name, arrange := range map[string]func(t *testing.T, s *Store, volumeID int64){
		"also on disk": func(t *testing.T, s *Store, volumeID int64) {
			upsertPresent(t, s, volumeID, makeRun(t, s, volumeID), "found.txt", 1)
		},
		"an earlier version": func(t *testing.T, s *Store, volumeID int64) {
			old, err := s.GetByPath(ctx, volumeID, "b.txt")
			if err != nil {
				t.Fatal(err)
			}
			loseOnDisk(t, s, old)
			upsertPresent(t, s, volumeID, makeRun(t, s, volumeID), "b.txt", 9)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := openTestStore(t)
			volumeID, row := lostOnDisk(t, s)
			arrange(t, s, volumeID)
			if accept(t, s, volumeID, row, "disk") {
				t.Error("ended the alarm")
			}
		})
	}
}

// A check that hung and was ended with `runs fail` before it wrote what it found
// reported nothing, and takes nothing back that an earlier one reported.
func TestTombstonesAfterAPassThatWasEndedFromOutside(t *testing.T) {
	endFromOutside := func(t *testing.T, s *Store, runID int64) {
		t.Helper()
		if err := s.FinishRun(context.Background(), runID, RunStatusFailed, "ended from outside", 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("the only pass", func(t *testing.T) {
		s := openTestStore(t)
		volumeID, runID := lostAtNas(t, s, recordedPass{lostFreed, runningPass})
		if _, err := s.db.Exec(`DELETE FROM runs_audit WHERE run_id = ? AND transition = ?`, runID, TransitionVerifyDestination); err != nil {
			t.Fatal(err)
		}
		endFromOutside(t, s, runID)
		if acceptAtNas(t, s, volumeID) {
			t.Error("ended the alarm of a loss that no pass reported")
		}
	})
	t.Run("a later pass", func(t *testing.T) {
		s := openTestStore(t)
		volumeID, _ := lostAtNas(t, s, recordedPass{lostFreed, RunStatusPartial})
		endFromOutside(t, s, beginVerifyPass(t, s))
		if !acceptAtNas(t, s, volumeID) {
			t.Error("kept the alarm of a reported loss")
		}
	})
}

// Ending an alarm with tombstones drops the failed pass it answers and dates no
// check by it. A later failure stands again, and an operator's clear of the
// alarm changes nothing in the history.
func TestVerifyHistoryOfAnAlarmEndedByTombstones(t *testing.T) {
	ctx := context.Background()
	history := func(t *testing.T, s *Store) (VerifyHistory, bool) {
		t.Helper()
		h, err := s.VerifyHistory(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, standing := h.Standing["nas"]
		return h, standing
	}

	s := openTestStore(t)
	volumeID, _ := lostAtNas(t, s, recordedPass{lostFreed, RunStatusPartial})
	acceptAtNas(t, s, volumeID)
	if h, standing := history(t, s); standing || len(h.Checked) != 0 {
		t.Errorf("standing = %v, checked = %v, want neither", standing, h.Checked)
	}
	recordVerifyPass(t, s, "nas", recordedPass{allHeld, RunStatusFailed})
	if _, standing := history(t, s); !standing {
		t.Error("a later failed pass put nothing up")
	}

	cleared := openTestStore(t)
	lostAtNas(t, cleared, recordedPass{lostFreed, RunStatusPartial})
	if _, err := cleared.AcknowledgeDestinationAlarm(ctx, "nas", "op", 0); err != nil {
		t.Fatal(err)
	}
	if h, standing := history(t, cleared); !standing || len(h.Checked) != 0 {
		t.Errorf("after clear-alarm: standing = %v, checked = %v", standing, h.Checked)
	}
}

// An older version counts as accepted only where the file at every path that
// held it is tombstoned.
func TestTombstonesKeepTheAlarmOfAnOlderVersionThatAnotherPathHeld(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	volumeID := makeVolume(t, s, "/v")
	before := makeRun(t, s, volumeID)
	upsertPresent(t, s, volumeID, before, "a.txt", 2)
	if err := s.FinishRun(ctx, before, RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}
	_, row := lostOnDisk(t, s)
	old, err := s.GetByPath(ctx, volumeID, "b.txt")
	if err != nil {
		t.Fatal(err)
	}
	loseOnDisk(t, s, old)
	upsertPresent(t, s, volumeID, makeRun(t, s, volumeID), "b.txt", 9)
	if accept(t, s, volumeID, row, "disk") {
		t.Error("ended the alarm")
	}
}

// olderVersionOnDisk records a copy of the first version of a.txt on disk,
// offloads a second one, and returns what a verify pass calls that finds the
// copy gone.
func olderVersionOnDisk(t *testing.T, s *Store, volumeID int64, mirror bool) (lose func(alarm DestinationAlarm) error) {
	t.Helper()
	ctx := context.Background()
	run := makeRun(t, s, volumeID)
	older := upsertPresent(t, s, volumeID, run, "a.txt", 5)
	if err := s.FinishRun(ctx, run, RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}
	defer freeRequiring(t, s, volumeID, "a.txt", "disk", 1)
	if !mirror {
		if err := s.InsertRemoteObject(ctx, RemoteObject{ContentID: older.ContentID, Destination: "disk", UploadedRunID: run}); err != nil {
			t.Fatal(err)
		}
		return func(alarm DestinationAlarm) error {
			_, err := s.LoseUpload(ctx, ObjectUpload, older.ContentID, alarm, true)
			return err
		}
	}
	delta, err := s.ListPathDeltaSince(ctx, volumeID, 0)
	if err != nil || len(delta) != 1 {
		t.Fatalf("ListPathDeltaSince = %v, %v; want one row", delta, err)
	}
	id, err := s.BeginRemotePathCommit(ctx, RemotePathWrite{Destination: "disk", FolderID: delta[0].FolderID, Name: "a.txt", ContentID: older.ContentID, RunID: run})
	if err == nil {
		err = s.ConfirmRemotePathsLive(ctx, id)
	}
	if err != nil {
		t.Fatal(err)
	}
	return func(alarm DestinationAlarm) error {
		_, _, err := s.LoseStoredRemotePath(ctx, id, RemotePathLive, alarm)
		return err
	}
}

// A tombstone answers for an older version only where a verify pass had reported
// its loss before. A pass that began earlier and still ran had not.
func TestATombstoneAcceptsNoOlderVersionThatARunningPassReportsAfterIt(t *testing.T) {
	ctx := context.Background()
	for kind, mirror := range map[string]bool{"mirror": true, "packed": false} {
		for name, during := range map[string]bool{"after the pass": false, "during the pass": true} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				s := openTestStore(t)
				volumeID := makeVolume(t, s, "/v")
				lose := olderVersionOnDisk(t, s, volumeID, mirror)
				row, err := s.GetByPath(ctx, volumeID, "a.txt")
				if err != nil {
					t.Fatal(err)
				}
				var tombstoneRun int64
				place := func() {
					if tombstoneRun, err = s.PlaceTombstones(ctx, Volume{ID: volumeID, Name: "v"}, []FileRow{row}, "op"); err != nil {
						t.Fatal(err)
					}
				}

				pass := beginVerifyPass(t, s)
				if err := lose(DestinationAlarm{Destination: "disk", Kind: AlarmKindVerifyMismatch, RaisedRunID: pass}); err != nil {
					t.Fatal(err)
				}
				if during {
					place()
				}
				endVerifyPass(t, s, pass, "disk", recordedPass{"missing=1 unchecked=0 lacking_key=0 paths=0", RunStatusPartial})
				if !during {
					place()
				}

				_, err = s.AcknowledgeDestinationAlarm(ctx, "disk", "op", tombstoneRun)
				if during && !errors.Is(err, ErrAlarmStands) || !during && err != nil {
					t.Errorf("err = %v; want the alarm to stand: %v", err, during)
				}
			})
		}
	}
}
