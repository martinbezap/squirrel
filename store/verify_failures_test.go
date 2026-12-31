package store

import (
	"context"
	"testing"
	"time"
)

type recordedPass struct {
	note, status string
}

const (
	fullPass    = "objects=1 verified=1 unchecked=0 paths=0"
	partialRead = "objects=1 verified=0 unchecked=1 paths=0"
	lostObject  = "objects=1 verified=0 missing=1 unchecked=0 paths=0"
	// resetStep and runningPass stand for history that is no finished pass.
	resetStep   = "reset"
	runningPass = "running"
)

func beginVerifyPass(t *testing.T, s *Store) int64 {
	t.Helper()
	runID, err := s.BeginRemoteVerifyRun(context.Background())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	return runID
}

func endVerifyPass(t *testing.T, s *Store, runID int64, destination string, p recordedPass) {
	t.Helper()
	ctx := context.Background()
	if err := s.AppendRunAudit(ctx, RunAuditEntry{
		RunID: runID, Transition: TransitionVerifyDestination,
		Note: "destination=" + destination + " " + p.note,
	}); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if p.status != runningPass {
		if err := s.FinishRun(ctx, runID, p.status, "reason "+p.status, 1); err != nil {
			t.Fatalf("finish: %v", err)
		}
	}
}

func recordVerifyPass(t *testing.T, s *Store, destination string, p recordedPass) {
	t.Helper()
	if p.status == resetStep {
		if _, _, err := s.ResetDestination(context.Background(), destination); err != nil {
			t.Fatalf("reset: %v", err)
		}
		return
	}
	endVerifyPass(t, s, beginVerifyPass(t, s), destination, p)
}

// wantStanding asserts what stands against "disk": the failure with reason,
// or nothing for an empty reason.
func wantStanding(t *testing.T, s *Store, reason string) VerifyFailure {
	t.Helper()
	history, err := s.VerifyHistory(context.Background())
	if err != nil {
		t.Fatalf("VerifyHistory: %v", err)
	}
	got := history.Standing
	f, ok := got["disk"]
	switch {
	case reason == "" && len(got) != 0:
		t.Fatalf("failures = %+v, want none", got)
	case reason != "" && (len(got) != 1 || !ok || f.Reason != reason || f.RecordedAtNs == 0):
		t.Fatalf("failures = %+v, want disk with %q", got, reason)
	}
	return f
}

func TestStandingVerifyFailures(t *testing.T) {
	outage := recordedPass{fullPass, RunStatusFailed}
	unread := recordedPass{partialRead, RunStatusFailed}
	findings := recordedPass{lostObject, RunStatusPartial}
	clean := recordedPass{fullPass, RunStatusSuccess}
	skipped := recordedPass{partialRead, RunStatusSuccess}
	running := recordedPass{fullPass, runningPass}
	reset := recordedPass{status: resetStep}
	cases := []struct {
		name    string
		history []recordedPass
		// standing is the status of the pass whose failure stands, "" for none.
		standing string
	}{
		{"never verified", nil, ""},
		{"clean", []recordedPass{clean}, ""},
		{"success with unchecked alone", []recordedPass{skipped}, ""},
		{"failed", []recordedPass{clean, outage}, RunStatusFailed},
		{"findings", []recordedPass{findings}, RunStatusPartial},
		{"the latest failure is the one reported", []recordedPass{outage, findings}, RunStatusPartial},
		{"full pass after a failure", []recordedPass{outage, unread, findings, clean}, ""},
		{"one outage where passes count unchecked", []recordedPass{outage, skipped}, ""},
		{"unread file where passes count unchecked", []recordedPass{unread, skipped, skipped}, RunStatusFailed},
		{"findings where passes count unchecked", []recordedPass{findings, skipped}, RunStatusPartial},
		{"outage on top of an unread file", []recordedPass{unread, outage, skipped}, RunStatusFailed},
		{"running pass after a failure", []recordedPass{outage, running}, RunStatusFailed},
		{"aborted pass alone", []recordedPass{{fullPass, RunStatusAborted}}, RunStatusAborted},
		{"aborted pass without a finding where passes count unchecked", []recordedPass{{fullPass, RunStatusAborted}, skipped}, ""},
		{"aborted pass with a finding where passes count unchecked", []recordedPass{{lostObject, RunStatusAborted}, skipped}, RunStatusAborted},
		{"outage after a finding in one pass", []recordedPass{{lostObject, RunStatusFailed}, skipped}, RunStatusFailed},
		{"reset after a failure", []recordedPass{findings, reset}, ""},
		{"failure after a reset", []recordedPass{reset, outage}, RunStatusFailed},
		{"a reset drops what it was about", []recordedPass{unread, reset, outage, skipped}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t)
			for _, p := range tc.history {
				recordVerifyPass(t, s, "disk", p)
			}
			want := ""
			if tc.standing != "" {
				want = "reason " + tc.standing
			}
			wantStanding(t, s, want)
		})
	}
}

// Passes that run at the same time count in the order they are recorded, and a
// success answers only a failure recorded before it started.
func TestStandingVerifyFailuresOfOverlappingPasses(t *testing.T) {
	failed := recordedPass{fullPass, RunStatusFailed}
	findings := recordedPass{lostObject, RunStatusPartial}
	clean := recordedPass{fullPass, RunStatusSuccess}

	t.Run("an older pass ends after a failure", func(t *testing.T) {
		s := openTestStore(t)
		older, newer := beginVerifyPass(t, s), beginVerifyPass(t, s)
		endVerifyPass(t, s, newer, "disk", failed)
		endVerifyPass(t, s, older, "disk", clean)
		wantStanding(t, s, "reason failed")
	})
	t.Run("a newer pass began before the failure was recorded", func(t *testing.T) {
		s := openTestStore(t)
		older, newer := beginVerifyPass(t, s), beginVerifyPass(t, s)
		endVerifyPass(t, s, older, "disk", failed)
		endVerifyPass(t, s, newer, "disk", clean)
		wantStanding(t, s, "reason failed")
	})
	t.Run("the pass that began first fails last", func(t *testing.T) {
		s := openTestStore(t)
		first, second := beginVerifyPass(t, s), beginVerifyPass(t, s)
		endVerifyPass(t, s, second, "disk", failed)
		third := beginVerifyPass(t, s)
		endVerifyPass(t, s, first, "disk", findings)
		endVerifyPass(t, s, third, "disk", clean)
		wantStanding(t, s, "reason partial")
	})
}

// A failure that a clock ahead dated later than the good pass recorded after it
// is ended by that pass.
func TestStandingVerifyFailuresDatedAhead(t *testing.T) {
	s := openTestStore(t)
	runID := beginVerifyPass(t, s)
	endVerifyPass(t, s, runID, "disk", recordedPass{lostObject, RunStatusPartial})
	if _, err := s.db.ExecContext(context.Background(), `UPDATE runs_audit SET at_ns = at_ns + ?1 WHERE run_id = ?2`,
		int64(30*24*time.Hour), runID); err != nil {
		t.Fatalf("date the failure ahead: %v", err)
	}
	wantStanding(t, s, "reason partial")

	recordVerifyPass(t, s, "disk", recordedPass{partialRead, RunStatusSuccess})
	wantStanding(t, s, "reason partial")

	recordVerifyPass(t, s, "disk", recordedPass{fullPass, RunStatusSuccess})
	wantStanding(t, s, "")
}

// The agent's start marks every running pass aborted, also one that goes on to
// record a finding.
func TestStandingVerifyFailuresOfAnAbortedPassWithAFinding(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	runID := beginVerifyPass(t, s)
	if err := s.FinishRun(ctx, runID, RunStatusAborted, "ended from outside", 0); err != nil {
		t.Fatalf("abort: %v", err)
	}
	wantStanding(t, s, "")
	if err := s.AppendRunAudit(ctx, RunAuditEntry{
		RunID: runID, Transition: TransitionVerifyDestination, Note: "destination=disk " + lostObject,
	}); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if f := wantStanding(t, s, "ended from outside"); !f.FoundLoss {
		t.Errorf("failure = %+v, want the loss", f)
	}
}

func TestStandingVerifyFailuresReportsALoss(t *testing.T) {
	cases := map[string]bool{
		fullPass:                              false,
		partialRead:                           false,
		"missing=1 unchecked=0 paths=0":       true,
		"mismatched=2 unchecked=0 paths=0":    true,
		"packs_missing=10 unchecked=0 ":       true,
		"packs_mismatched=1 unchecked=0 ":     true,
		"unchecked=0 paths_changed=1":         true,
		"unchecked=0 paths=4 paths_missing=1": true,
	}
	for note, want := range cases {
		s := openTestStore(t)
		recordVerifyPass(t, s, "disk", recordedPass{note, RunStatusPartial})
		if f := wantStanding(t, s, "reason partial"); f.FoundLoss != want {
			t.Errorf("FoundLoss of %q = %v, want %v", note, f.FoundLoss, want)
		}
	}
}

// A pass in which every object and pack is an acknowledged loss confirms
// nothing: what stands stays, and it dates no check.
func TestVerifyHistoryOfAPassWithOnlyAcknowledgedLosses(t *testing.T) {
	s := openTestStore(t)
	recordVerifyPass(t, s, "disk", recordedPass{lostObject, RunStatusPartial})
	recordVerifyPass(t, s, "disk", recordedPass{
		"objects=1 verified=0 packs=1 unchecked=0 paths=0 still_lost=2", RunStatusSuccess})

	wantStanding(t, s, "reason partial")
	history, err := s.VerifyHistory(context.Background())
	if err != nil || len(history.Checked) != 0 {
		t.Fatalf("checked = %v, %v; want no successful check", history.Checked, err)
	}

	recordVerifyPass(t, s, "disk", recordedPass{
		"objects=2 verified=1 packs=1 unchecked=0 paths=0 still_lost=2", RunStatusSuccess})
	wantStanding(t, s, "")
}

// A pass over a machine that held none of the files it was asked about dates no
// check, and ends what stands as a pass that succeeds does.
func TestVerifyHistoryOfAMachinePassThatHeldNothing(t *testing.T) {
	s := openTestStore(t)
	const asked = "objects=0 packs=0 unchecked=0 paths=0 offloaded=2 offloaded_missing=0 still_lost="
	recordVerifyPass(t, s, "disk", recordedPass{lostObject, RunStatusPartial})
	recordVerifyPass(t, s, "disk", recordedPass{asked + "2", RunStatusSuccess})

	wantStanding(t, s, "")
	history, err := s.VerifyHistory(context.Background())
	if err != nil || len(history.Checked) != 0 {
		t.Fatalf("checked = %v, %v; want no successful check", history.Checked, err)
	}

	recordVerifyPass(t, s, "disk", recordedPass{asked + "1", RunStatusSuccess})
	history, err = s.VerifyHistory(context.Background())
	if err != nil || history.Checked["disk"] == 0 {
		t.Fatalf("checked = %v, %v; want the pass that found a file held", history.Checked, err)
	}
}

// Destinations whose names share a prefix answer only for themselves.
func TestStandingVerifyFailuresKeepsDestinationsApart(t *testing.T) {
	s := openTestStore(t)
	recordVerifyPass(t, s, "disk", recordedPass{fullPass, RunStatusFailed})
	recordVerifyPass(t, s, "disk2", recordedPass{fullPass, RunStatusFailed})
	recordVerifyPass(t, s, "disk2", recordedPass{fullPass, RunStatusSuccess})
	recordVerifyPass(t, s, "disk2", recordedPass{status: resetStep})
	wantStanding(t, s, "reason failed")
}

type historyStep func(t *testing.T, s *Store, volumeID int64)

func verified(p recordedPass) historyStep {
	return func(t *testing.T, s *Store, _ int64) { recordVerifyPass(t, s, "disk", p) }
}

func pushed(status string) historyStep {
	return func(t *testing.T, s *Store, volumeID int64) {
		runID, err := s.BeginRun(context.Background(), RunKindSync, volumeID, "disk")
		if err != nil {
			t.Fatalf("begin push: %v", err)
		}
		if err := s.FinishRun(context.Background(), runID, status, "", 1); err != nil {
			t.Fatalf("finish push: %v", err)
		}
	}
}

func storedObject(t *testing.T, s *Store, volumeID int64) {
	runID := makeRun(t, s, volumeID)
	if err := s.InsertRemoteObject(context.Background(), RemoteObject{
		ContentID: packContentFixture(t, s, volumeID, runID, "object", 0x10), Destination: "disk", UploadedRunID: runID,
	}); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
}

func mirrorCopy(lost bool) historyStep {
	return func(t *testing.T, s *Store, _ int64) {
		ctx := context.Background()
		delta, _, runID := remotePathFixture(t, s)
		write := commitWrite(delta, runID)
		write.Destination = "disk"
		id, err := s.BeginRemotePathCommit(ctx, write)
		if err != nil {
			t.Fatalf("BeginRemotePathCommit: %v", err)
		}
		if err := s.ConfirmRemotePathsLive(ctx, id); err != nil {
			t.Fatalf("ConfirmRemotePathsLive: %v", err)
		}
		if lost {
			if moved, _, err := s.LoseStoredRemotePath(ctx, id, RemotePathLive, DestinationAlarm{Destination: "disk", RaisedRunID: runID}); err != nil || !moved {
				t.Fatalf("LoseStoredRemotePath: moved=%v err=%v", moved, err)
			}
		}
	}
}

func pushedToAPeer(t *testing.T, s *Store, volumeID int64) {
	ctx := context.Background()
	peer, err := s.CreateNode(ctx, "disk", "https://disk.example")
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	runID, err := s.BeginPeerSyncRun(ctx, volumeID, peer.ID, 1, "disk")
	if err != nil {
		t.Fatalf("begin peer push: %v", err)
	}
	if err := s.FinishRun(ctx, runID, RunStatusSuccess, "", 1); err != nil {
		t.Fatalf("finish peer push: %v", err)
	}
}

func indexRestored(t *testing.T, s *Store, _ int64) {
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatalf("begin index restore: %v", err)
	}
	if _, err := recordAuditRunTx(context.Background(), tx, TransitionRecoverIndex, "", "snapshot=x.db"); err != nil {
		t.Fatalf("record index restore: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit index restore: %v", err)
	}
}

// The run an installed snapshot records stands against every destination this
// node had pushed to and records a copy on, until a later pass succeeds.
func TestStandingVerifyFailuresAfterAnIndexRestore(t *testing.T) {
	clean := verified(recordedPass{fullPass, RunStatusSuccess})
	skipped := verified(recordedPass{partialRead, RunStatusSuccess})
	outage := verified(recordedPass{fullPass, RunStatusFailed})
	findings := verified(recordedPass{lostObject, RunStatusPartial})
	success := pushed(RunStatusSuccess)
	const notChecked = "not checked"
	cases := []struct {
		name string
		// record is what the index holds of disk before the history.
		record  historyStep
		history []historyStep
		// standing is notChecked, the reason of the failure that stands, or "".
		standing string
	}{
		{"pushed", storedObject, []historyStep{success, indexRestored}, notChecked},
		{"a mirror copy", mirrorCopy(false), []historyStep{success, indexRestored}, notChecked},
		{"a mirror copy already lost", mirrorCopy(true), []historyStep{success, indexRestored}, ""},
		{"a push that left no record", nil, []historyStep{success, indexRestored}, ""},
		{"a clean pass before the index restore", storedObject, []historyStep{success, clean, indexRestored}, notChecked},
		{"nothing pushed", storedObject, []historyStep{indexRestored}, ""},
		{"first pushed after the index restore", storedObject, []historyStep{indexRestored, success}, ""},
		{"a push that failed", storedObject, []historyStep{pushed(RunStatusFailed), indexRestored}, ""},
		{"a push to a machine of that name", storedObject, []historyStep{pushedToAPeer, indexRestored}, ""},
		{"pushed again", storedObject, []historyStep{success, indexRestored, success}, notChecked},
		{"a pass that leaves files unchecked", storedObject, []historyStep{success, indexRestored, skipped}, ""},
		{"a pass that fails", storedObject, []historyStep{success, indexRestored, outage}, "reason failed"},
		{"a loss found before stays", storedObject, []historyStep{success, findings, indexRestored}, "reason partial"},
		{"and needs a full pass", storedObject, []historyStep{success, findings, indexRestored, skipped}, "reason partial"},
		{"reset after the index restore", storedObject, []historyStep{success, indexRestored, verified(recordedPass{status: resetStep})}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t)
			volume, err := s.CreateVolume(context.Background(), "docs", "/docs")
			if err != nil {
				t.Fatalf("CreateVolume: %v", err)
			}
			if tc.record != nil {
				tc.record(t, s, volume.ID)
			}
			for _, step := range tc.history {
				step(t, s, volume.ID)
			}
			if tc.standing != notChecked {
				if f := wantStanding(t, s, tc.standing); f.IndexRestored {
					t.Errorf("failure = %+v, want the pass's own", f)
				}
				return
			}
			history, err := s.VerifyHistory(context.Background())
			if err != nil {
				t.Fatalf("VerifyHistory: %v", err)
			}
			got := history.Standing
			if f := got["disk"]; len(got) != 1 || !f.IndexRestored || f.Reason != "" || f.RecordedAtNs == 0 {
				t.Errorf("failures = %+v, want disk not checked", got)
			}
		})
	}
}

// A failed check has nothing left to be about where every copy on record is an
// accepted loss, no alarm stands and no lost content is a file on disk.
func TestVerifyHistoryDropsAFailureWithoutACopyLeft(t *testing.T) {
	const (
		lost     = `UPDATE remote_objects SET verified_at_ns = NULL, lost_run_id = uploaded_run_id`
		accepted = lost + `, loss_acknowledged_at_ns = 1`
		deleted  = `UPDATE files SET status = 'missing'`
		noAlarm  = `DELETE FROM destination_alarms`
		reported = `INSERT INTO runs_audit (run_id, transition, note, at_ns) SELECT lost_run_id, 'verify-destination', 'destination=other ', 1 FROM remote_paths`
	)
	for name, tc := range map[string]struct {
		record     historyStep
		statements []string
		stands     string
	}{
		"nothing on record":                  {stands: "reason partial"},
		"a copy is left":                     {record: storedObject, statements: []string{deleted}, stands: "reason partial"},
		"an accepted loss":                   {record: storedObject, statements: []string{accepted, deleted}},
		"a loss nobody accepted":             {record: storedObject, statements: []string{lost, deleted}, stands: "reason partial"},
		"of a file on disk":                  {record: storedObject, statements: []string{accepted}, stands: "reason partial"},
		"a lost mirror copy":                 {record: mirrorCopy(true), statements: []string{reported, noAlarm, deleted}},
		"a lost mirror copy not yet named":   {record: mirrorCopy(true), statements: []string{noAlarm, deleted}, stands: "reason partial"},
		"a lost mirror copy still in alarm":  {record: mirrorCopy(true), statements: []string{reported, deleted}, stands: "reason partial"},
		"a lost mirror copy of a file there": {record: mirrorCopy(true), statements: []string{reported, noAlarm}, stands: "reason partial"},
		"a mirror copy":                      {record: mirrorCopy(false), statements: []string{deleted}, stands: "reason partial"},
	} {
		t.Run(name, func(t *testing.T) {
			s := openTestStore(t)
			volume, err := s.CreateVolume(context.Background(), "docs", "/docs")
			if err != nil {
				t.Fatalf("CreateVolume: %v", err)
			}
			if tc.record != nil {
				tc.record(t, s, volume.ID)
			}
			for _, statement := range tc.statements {
				if _, err := s.db.Exec(statement); err != nil {
					t.Fatal(err)
				}
			}
			recordVerifyPass(t, s, "disk", recordedPass{lostObject, RunStatusPartial})
			wantStanding(t, s, tc.stands)
		})
	}
}
