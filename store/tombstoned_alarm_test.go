package store

import (
	"context"
	"database/sql"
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

// acceptAtNas tombstones a.txt and reports whether that ended nas's alarm.
func acceptAtNas(t *testing.T, s *Store, volumeID int64) bool {
	t.Helper()
	ctx := context.Background()
	f := freedOn(t, s, "nas")[0]
	row := FileRow{Path: f.Path, ContentID: f.contentID, StatusChangedRunID: sql.NullInt64{Int64: f.runID, Valid: true}}
	runID, err := s.PlaceTombstones(ctx, Volume{ID: volumeID, Name: "v"}, []FileRow{row}, "op")
	if err != nil {
		t.Fatal(err)
	}
	ended, err := s.EndTombstonedAlarm(ctx, "nas", runID, "op")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.GetDestinationAlarm(ctx, "nas")
	if ended != IsNotFound(err) {
		t.Fatalf("ended = %v, alarm lookup = %v", ended, err)
	}
	return ended
}

func TestEndTombstonedAlarmNeedsACheckThatReportedTheLossAndCheckedEverything(t *testing.T) {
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

// A check that hung and was ended with `runs fail` before it wrote what it found
// reported nothing, and takes nothing back that an earlier one reported.
func TestEndTombstonedAlarmAfterAPassThatWasEndedFromOutside(t *testing.T) {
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

// Ending an alarm with tombstones drops the failed pass it answers and dates the
// last check by it. A later failure stands again, and an operator's clear of the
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
	volumeID, runID := lostAtNas(t, s, recordedPass{lostFreed, RunStatusPartial})
	pass, err := s.GetRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	acceptAtNas(t, s, volumeID)
	if h, standing := history(t, s); standing || h.Checked["nas"] != pass.StartedAtNs {
		t.Errorf("standing = %v, checked = %d, want none and %d", standing, h.Checked["nas"], pass.StartedAtNs)
	}
	recordVerifyPass(t, s, "nas", recordedPass{allHeld, RunStatusFailed})
	if _, standing := history(t, s); !standing {
		t.Error("a later failed pass put nothing up")
	}

	cleared := openTestStore(t)
	lostAtNas(t, cleared, recordedPass{lostFreed, RunStatusPartial})
	if _, err := cleared.AcknowledgeDestinationAlarm(ctx, "nas", "op"); err != nil {
		t.Fatal(err)
	}
	if h, standing := history(t, cleared); !standing || len(h.Checked) != 0 {
		t.Errorf("after clear-alarm: standing = %v, checked = %v", standing, h.Checked)
	}
}
