package status

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// verifyRun returns a verify pass that has reported nothing yet, and what
// reports it.
func (p presence) verifyRun(destination string) (run int64, report func()) {
	p.t.Helper()
	ctx := context.Background()
	run, err := p.s.BeginRemoteVerifyRun(ctx)
	if err != nil {
		p.t.Fatalf("BeginRemoteVerifyRun: %v", err)
	}
	return run, func() {
		p.t.Helper()
		if err := p.s.AppendRunAudit(ctx, store.RunAuditEntry{
			RunID: run, Transition: store.TransitionVerifyDestination, Note: "destination=" + destination,
		}); err != nil {
			p.t.Fatalf("AppendRunAudit: %v", err)
		}
		if err := p.s.FinishRun(ctx, run, store.RunStatusPartial, "", 1); err != nil {
			p.t.Fatalf("FinishRun: %v", err)
		}
	}
}

// loseObject has a verify pass find the packed destination's object of the file
// gone.
func (p presence) loseObject(name string) {
	p.t.Helper()
	run, report := p.verifyRun("packed")
	alarm := store.DestinationAlarm{Destination: "packed", Kind: store.AlarmKindVerifyMismatch, Detail: "gone", RaisedRunID: run}
	if _, err := p.s.LoseUpload(context.Background(), store.ObjectUpload, p.row(name).ContentID, alarm, true); err != nil {
		p.t.Fatalf("LoseUpload: %v", err)
	}
	report()
}

// loseCopy has a verify pass find the mirror copy gone.
func (p presence) loseCopy(destination string, id int64) {
	p.t.Helper()
	run, report := p.verifyRun(destination)
	alarm := store.DestinationAlarm{Destination: destination, Kind: store.AlarmKindVerifyMismatch, Detail: "gone", RaisedRunID: run}
	if _, _, err := p.s.LoseStoredRemotePath(context.Background(), id, store.RemotePathLive, alarm); err != nil {
		p.t.Fatalf("LoseStoredRemotePath: %v", err)
	}
	report()
}

// accept is `verify ack` of the destination.
func (p presence) accept(destination string) {
	p.t.Helper()
	if _, err := p.s.AcknowledgeDestinationAlarm(context.Background(), destination, "operator"); err != nil {
		p.t.Fatalf("AcknowledgeDestinationAlarm: %v", err)
	}
}

// wantFreed checks both lines for the freed files without a proven copy: the one
// that holds the volume at amber and the one for accepted losses.
func (p presence) wantFreed(unheld int, unheldFirst string, accepted int, acceptedFirst string) {
	p.t.Helper()
	rep, err := Build(context.Background(), p.s, p.cfg)
	if err != nil {
		p.t.Fatalf("Build: %v", err)
	}
	vs := rep.Volumes[0]
	if vs.Unheld != unheld || vs.UnheldFirst != unheldFirst || (UnheldLabel(vs) == "") != (unheld == 0) {
		p.t.Errorf("unheld = %d first %q, line %q; want %d first %q", vs.Unheld, vs.UnheldFirst, UnheldLabel(vs), unheld, unheldFirst)
	}
	if vs.Accepted != accepted || vs.AcceptedFirst != acceptedFirst || (AcceptedLabel(vs) == "") != (accepted == 0) {
		p.t.Errorf("accepted = %d first %q, line %q; want %d first %q", vs.Accepted, vs.AcceptedFirst, AcceptedLabel(vs), accepted, acceptedFirst)
	}
}

func TestAcceptedLossKeepsItsLine(t *testing.T) {
	p := freedOnPacked(t)
	p.loseObject("a.txt")
	p.wantFreed(1, "a.txt", 0, "")
	p.accept("packed")
	p.wantFreed(0, "", 1, "a.txt")

	delete(p.cfg.Destinations, "packed")
	p.cfg.Volumes["photos"].SyncTo = nil
	p.wantFreed(1, "b.txt", 1, "a.txt")
}

func TestAcceptedLossAndAnotherFileBothHaveALine(t *testing.T) {
	p := freedOnPacked(t)
	p.loseObject("b.txt")
	p.accept("packed")
	p.loseObject("a.txt")
	p.wantFreed(1, "a.txt", 1, "b.txt")
}

func TestAcceptedLossWithASecondLossStaysAmber(t *testing.T) {
	p := freedOnPacked(t)
	copied := p.copyTo("a.txt")
	p.loseObject("a.txt")
	p.accept("packed")
	p.wantFreed(1, "a.txt", 0, "")

	p.loseCopy("mirror", copied)
	p.wantFreed(1, "a.txt", 0, "")
	p.accept("mirror")
	p.wantFreed(0, "", 1, "a.txt")
}

func TestAcceptedLossBesideARecordThatCanComeBackStaysAmber(t *testing.T) {
	for name, second := range map[string]func(p presence){
		"unproven object": func(p presence) { p.record("mirror", "a.txt") },
		"unproven copy":   func(p presence) { p.copyTo("a.txt") },
		"missing key": func(p presence) {
			p.cfg.Destinations["mirror"].Encrypted = true
			row := p.row("a.txt")
			if err := p.s.InsertRemoteObject(context.Background(), store.RemoteObject{
				ContentID: row.ContentID, Destination: "mirror", UploadedRunID: row.FirstSeenRunID, KeyFingerprints: []string{"gone"},
				ChecksumAlgo: sql.NullString{String: "blake3", Valid: true}, Checksum: sql.NullString{String: "sum", Valid: true},
				VerifiedAtNs: sql.NullInt64{Int64: store.NowNs(), Valid: true},
			}); err != nil {
				p.t.Fatalf("InsertRemoteObject: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := freedOnPacked(t)
			p.loseObject("a.txt")
			p.accept("packed")
			second(p)
			p.wantFreed(1, "a.txt", 0, "")
		})
	}
}

func TestAcceptedCopyThatCameBackAndWasLostAgainStaysAmber(t *testing.T) {
	ctx := context.Background()
	p := newPresence(t, "mirror")
	p.push("mirror")
	copied := p.copyTo("a.txt")
	p.free("a.txt")
	p.loseCopy("mirror", copied)
	p.accept("mirror")
	p.wantFreed(0, "", 1, "a.txt")

	run, finish := p.verifyRun("mirror")
	if taken, err := p.s.TakeBackRemotePath(ctx, copied, "", run); err != nil || !taken {
		t.Fatalf("TakeBackRemotePath = %v, %v", taken, err)
	}
	finish()
	push, err := p.s.BeginRun(ctx, store.RunKindSync, p.vol.ID, "mirror")
	if err != nil {
		t.Fatal(err)
	}
	alarm := store.DestinationAlarm{Destination: "mirror", Kind: store.AlarmKindVerifyMismatch, Detail: "gone", RaisedRunID: push}
	if _, _, err := p.s.LoseStoredRemotePath(ctx, copied, store.RemotePathLive, alarm); err != nil {
		t.Fatalf("LoseStoredRemotePath: %v", err)
	}
	p.wantFreed(1, "a.txt", 0, "")

	p.loseCopy("mirror", p.copyTo("a.txt"))
	p.wantFreed(1, "a.txt", 0, "")
}

func TestAcceptedObjectThatCameBackAndWasLostAgainStaysAmber(t *testing.T) {
	p := freedOnPacked(t)
	p.loseObject("a.txt")
	p.accept("packed")
	p.verifyAgain("packed", "a.txt")
	p.loseObject("a.txt")
	p.wantFreed(1, "a.txt", 0, "")
}

// verifyAgain has a verify pass confirm the lost object.
func (p presence) verifyAgain(destination, name string) {
	p.t.Helper()
	ctx := context.Background()
	run, finish := p.verifyRun(destination)
	object, err := p.s.GetRemoteObject(ctx, p.row(name).ContentID, destination)
	if err != nil {
		p.t.Fatalf("GetRemoteObject: %v", err)
	}
	stamped, err := p.s.MarkUploadVerified(ctx, store.ListedUpload{
		Kind: store.ObjectUpload, ID: object.ContentID, Destination: destination, LostRunID: object.LostRunID,
	}, store.NowNs(), run)
	if err != nil || !stamped {
		p.t.Fatalf("MarkUploadVerified = %v, %v", stamped, err)
	}
	finish()
}

func TestAcceptedLabel(t *testing.T) {
	for count, want := range map[int]string{
		1: "1 freed file is lost, which you accepted with `squirrel verify ack` (a.jpg)",
		3: "3 freed files are lost, which you accepted with `squirrel verify ack` (first a.jpg)",
	} {
		v := VolumeStatus{Indexed: true, Accepted: count, AcceptedFirst: "a.jpg"}
		if got := AcceptedLabel(v); got != want {
			t.Errorf("AcceptedLabel of %d = %q, want %q", count, got, want)
		}
		if v.Level() >= LevelWarn {
			t.Errorf("level with %d accepted = %v, want below amber", count, v.Level())
		}
	}
	if got := AcceptedLabel(VolumeStatus{Accepted: 1, AcceptedFirst: "a\x1bb"}); strings.ContainsRune(got, '\x1b') {
		t.Errorf("line carries an escape: %q", got)
	}
}
