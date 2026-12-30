package sync

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// TestVerifyRemoteMatchStampsVerified: a clean pass stamps every
// recorded object verified and records an audit run whose
// 'verify-destination' note names the destination.
func TestVerifyRemoteMatchStampsVerified(t *testing.T) {
	f, _ := pushed(t, "1B", map[string]string{"a.txt": "alpha", "b.txt": "beta"})
	landed, _ := f.remoteObject(t, "alpha")

	ctx := context.Background()
	rep := f.verify(t)
	if rep.Objects != 2 || rep.Verified != 2 || !rep.Clean() {
		t.Fatalf("rep = %+v, want 2/2 verified and clean", rep)
	}
	for _, content := range []string{"alpha", "beta"} {
		if obj, _ := f.remoteObject(t, content); !obj.VerifiedAtNs.Valid {
			t.Fatalf("object for %s not stamped verified: %+v", content, obj)
		}
	}
	if obj, _ := f.remoteObject(t, "alpha"); obj.VerifiedAtNs.Int64 <= landed.VerifiedAtNs.Int64 {
		t.Fatalf("verified_at_ns = %d, want it newer than the landing's %d", obj.VerifiedAtNs.Int64, landed.VerifiedAtNs.Int64)
	}

	run, err := f.store.GetRun(ctx, rep.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if run.Kind != store.RunKindAudit || run.Status != store.RunStatusSuccess ||
		run.VolumeID.Valid || run.Destination.Valid || run.FileCount != 2 {
		t.Fatalf("run = %+v, want a successful destination-less audit run over 2 objects", run)
	}
	audits, err := f.store.ListRunAudit(ctx, rep.RunID)
	if err != nil {
		t.Fatalf("ListRunAudit: %v", err)
	}
	var note string
	for _, a := range audits {
		if a.Transition == store.TransitionVerifyDestination {
			note = a.Note.String
		}
	}
	if !strings.Contains(note, "destination=vault") || !strings.Contains(note, "verified=2") {
		t.Fatalf("verify-destination note = %q, want destination and counters", note)
	}
}

func (f *nativeContentFixture) overwriteObject(t *testing.T, content, with string) {
	t.Helper()
	if err := os.WriteFile(f.objectPath(content), []byte(with), 0o644); err != nil {
		t.Fatalf("overwrite object: %v", err)
	}
}

// TestVerifyRemoteMismatchLatchesAlarmThenClears: a mismatch latches a
// standing per-destination alarm (#157, F30), and a subsequent clean pass
// auto-clears it. Both transitions land in the runs_audit trail.
func TestVerifyRemoteMismatchLatchesAlarmThenClears(t *testing.T) {
	f, _ := pushed(t, "1B", map[string]string{"a.txt": "alpha"})
	ctx := context.Background()

	landed := readArtifact(t, f.objectPath("alpha"))
	f.overwriteObject(t, "alpha", "BRAVO")
	dirty := f.verify(t)
	if !dirty.AlarmRaised {
		t.Fatalf("tampered pass did not raise an alarm: %+v", dirty)
	}
	alarm, err := f.store.GetDestinationAlarm(ctx, "vault")
	if err != nil {
		t.Fatalf("GetDestinationAlarm: %v", err)
	}
	if alarm.Kind != store.AlarmKindVerifyMismatch || alarm.RaisedRunID != dirty.RunID {
		t.Fatalf("alarm = %+v, want verify-mismatch raised by run %d", alarm, dirty.RunID)
	}
	if n := countAuditTransition(t, f.store, dirty.RunID, store.TransitionAlarmRaise); n != 1 {
		t.Fatalf("alarm-raise audit count = %d, want 1", n)
	}

	f.overwriteObject(t, "alpha", string(landed))
	clean := f.verify(t)
	if !clean.Clean() || !clean.AlarmCleared {
		t.Fatalf("clean pass did not auto-clear the alarm: %+v", clean)
	}
	if _, err := f.store.GetDestinationAlarm(ctx, "vault"); !store.IsNotFound(err) {
		t.Fatalf("alarm still latched after clean pass: %v", err)
	}
	if n := countAuditTransition(t, f.store, clean.RunID, store.TransitionAlarmClear); n != 1 {
		t.Fatalf("alarm-clear audit count = %d, want 1", n)
	}
}

func countAuditTransition(t *testing.T, s *store.Store, runID int64, transition string) int {
	t.Helper()
	audits, err := s.ListRunAudit(context.Background(), runID)
	if err != nil {
		t.Fatalf("ListRunAudit(%d): %v", runID, err)
	}
	n := 0
	for _, a := range audits {
		if a.Transition == transition {
			n++
		}
	}
	return n
}

// TestVerifyRemoteMismatchIsLoudAndKeepsTheFingerprint: a changed artifact
// is reported per object and marks the run partial. The recorded
// fingerprint stays and the verification stamp is withdrawn.
func TestVerifyRemoteMismatchIsLoudAndKeepsTheFingerprint(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, b, "1B")
			f.write(t, "a.txt", "alpha")
			f.index(t)
			f.mustPush(t)
			recorded, _ := f.remoteObject(t, "alpha")

			f.overwriteObject(t, "alpha", "BRAVO")
			rep := f.verify(t)
			if rep.Clean() || len(rep.Mismatched) != 1 || rep.Verified != 0 {
				t.Fatalf("rep = %+v, want exactly one mismatch", rep)
			}
			algo, actual := wantFingerprint(b, "BRAVO")
			m := rep.Mismatched[0]
			if m.Hash != blake3Hex("alpha") || m.Algo != algo || m.Recorded != recorded.Checksum.String || m.Actual != actual {
				t.Fatalf("mismatch = %+v, want recorded vs %s %s", m, algo, actual)
			}

			after, _ := f.remoteObject(t, "alpha")
			if after.Checksum != recorded.Checksum || after.VerifiedAtNs.Valid {
				t.Fatalf("object = %+v after mismatch, want the fingerprint kept and the stamp withdrawn", after)
			}
			run, err := f.store.GetRun(context.Background(), rep.RunID)
			if err != nil {
				t.Fatalf("GetRun: %v", err)
			}
			if run.Status != store.RunStatusPartial || !run.Error.Valid {
				t.Fatalf("run = %+v, want partial with an error message", run)
			}
		})
	}
}

// TestVerifyRemotePendingStaysPendingWithoutChecksums: a server that runs no
// hash command keeps the object pending without failing the pass.
func TestVerifyRemotePendingStaysPendingWithoutChecksums(t *testing.T) {
	f := setupNativeContentFixture(t, sftpContentNoPrograms, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)

	rep := f.verify(t)
	if rep.Pending != 1 || rep.Verified != 0 || !rep.Clean() {
		t.Fatalf("rep = %+v, want one still-pending object on a clean pass", rep)
	}
}

// TestVerifyRemoteMissingObject: a recorded object absent from the
// destination is reported loudly and marks the run partial.
func TestVerifyRemoteMissingObject(t *testing.T) {
	f, _ := pushed(t, "1B", map[string]string{"a.txt": "alpha"})
	if err := os.Remove(f.objectPath("alpha")); err != nil {
		t.Fatalf("remove object: %v", err)
	}

	rep := f.verify(t)
	if len(rep.Missing) != 1 || rep.Missing[0] != blake3Hex("alpha") || rep.Clean() {
		t.Fatalf("rep = %+v, want the missing object reported", rep)
	}
	run, err := f.store.GetRun(context.Background(), rep.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if run.Status != store.RunStatusPartial {
		t.Fatalf("run status = %q, want partial", run.Status)
	}
}

// TestVerifyRemoteCountsUnrecordedObjects: orphan objects from runs that
// failed before recording are counted, not failed on — they are harmless
// without a manifest mapping them.
func TestVerifyRemoteCountsUnrecordedObjects(t *testing.T) {
	f, _ := pushed(t, "1B", map[string]string{"a.txt": "alpha"})
	orphan := f.atDestination(ObjectsDirName, strings.Repeat("ab", 32))
	if err := os.WriteFile(orphan, []byte("orphan"), 0o644); err != nil {
		t.Fatalf("write orphan: %v", err)
	}

	rep := f.verify(t)
	if rep.Unrecorded != 1 || rep.Verified != 1 || !rep.Clean() {
		t.Fatalf("rep = %+v, want one unrecorded orphan on a clean pass", rep)
	}
}

// TestVerifyRemoteNoRecordedObjects: a destination with no upload
// records reports zero objects and writes no run.
func TestVerifyRemoteNoRecordedObjects(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	rep := f.verify(t)
	if rep.Objects != 0 || rep.RunID != 0 {
		t.Fatalf("rep = %+v, want no objects and no run", rep)
	}
}

// TestVerifyRemoteRefusesKopia: squirrel keeps no records of what kopia
// stored, so a pass has nothing to re-check and records no run.
func TestVerifyRemoteRefusesKopia(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "8B")
	dest := &config.Destination{Name: "vault", Type: "kopia", Root: t.TempDir()}
	rep, err := VerifyRemote(context.Background(), f.store, dest)
	if err == nil || !strings.Contains(err.Error(), "kopia repository") || rep.RunID != 0 {
		t.Fatalf("VerifyRemote = run %d, %v; want a kopia refusal and no run", rep.RunID, err)
	}
}
