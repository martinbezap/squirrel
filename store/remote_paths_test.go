package store

import (
	"context"
	"testing"
)

// remotePathFixture indexes one path, "2024/cat.jpg", and returns its
// PathDelta (which carries the files row key) and the observing run.
func remotePathFixture(t *testing.T, s *Store) (PathDelta, int64, int64) {
	t.Helper()
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")
	runID := makeRun(t, s, vID)
	if err := s.Upsert(ctx, FileRow{
		VolumeID: vID, Path: "2024/cat.jpg", Blake3: digest(0xaa), SizeBytes: 3, MtimeNs: 1,
		Status: StatusPresent, FirstSeenRunID: runID, LastSeenRunID: runID, IndexedAtNs: 1,
	}, nil); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	delta, err := s.ListPathDeltaSince(ctx, vID, 0)
	if err != nil || len(delta) != 1 {
		t.Fatalf("ListPathDeltaSince = %v, %v; want one row", delta, err)
	}
	return delta[0], vID, runID
}

func commitWrite(d PathDelta, runID int64) RemotePathWrite {
	return RemotePathWrite{Destination: "usb", FolderID: d.FolderID, Name: "cat.jpg", ContentID: d.ContentID, RunID: runID, MtimeNs: 42}
}

// TestRemotePathLifecycle walks one version through every recorded move —
// committing, live, displacing, displaced — and checks that each read sees
// it where the move left it, with its path and size resolved.
func TestRemotePathLifecycle(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	d, vID, runID := remotePathFixture(t, s)

	id, err := s.BeginRemotePathCommit(ctx, commitWrite(d, runID))
	if err != nil {
		t.Fatalf("BeginRemotePathCommit: %v", err)
	}
	unsettled, err := s.ListUnsettledRemotePaths(ctx, "usb", vID)
	if err != nil || len(unsettled) != 1 || unsettled[0].State != RemotePathCommitting {
		t.Fatalf("unsettled after commit intent = %+v, %v", unsettled, err)
	}
	if got := unsettled[0]; got.Path != "2024/cat.jpg" || got.SizeBytes != 3 || got.MtimeNs != 42 {
		t.Fatalf("row = %+v, want path 2024/cat.jpg size 3 mtime 42", got)
	}

	if err := s.ConfirmRemotePathsLive(ctx, id); err != nil {
		t.Fatalf("ConfirmRemotePathsLive: %v", err)
	}
	live, err := s.ListLiveRemotePaths(ctx, "usb", vID)
	if err != nil || len(live) != 1 || live[0].ID != id {
		t.Fatalf("live = %+v, %v", live, err)
	}

	if err := s.BeginRemotePathsDisplace(ctx, runID, id); err != nil {
		t.Fatalf("BeginRemotePathsDisplace: %v", err)
	}
	if err := s.ConfirmRemotePathsDisplaced(ctx, id); err != nil {
		t.Fatalf("ConfirmRemotePathsDisplaced: %v", err)
	}
	rows, err := s.ListRemotePaths(ctx, "usb", vID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListRemotePaths = %+v, %v", rows, err)
	}
	if rows[0].State != RemotePathDisplaced || rows[0].DisplacedRunID.Int64 != runID {
		t.Fatalf("row = %+v, want displaced by run %d", rows[0], runID)
	}
	if live, _ := s.ListLiveRemotePaths(ctx, "usb", vID); len(live) != 0 {
		t.Fatalf("a displaced row still reads as live: %+v", live)
	}
}

// TestVolumeHasRemotePaths: a volume has mirror records on a destination
// once any row of it is there, in any state, and only on that destination.
func TestVolumeHasRemotePaths(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	d, vID, runID := remotePathFixture(t, s)
	if has, err := s.VolumeHasRemotePaths(ctx, "usb", vID); err != nil || has {
		t.Fatalf("before any write = %v, %v; want none", has, err)
	}
	loseRow(t, s, liveRemotePath(t, s, d, runID, ""), RemotePathLive, runID)
	if has, err := s.VolumeHasRemotePaths(ctx, "usb", vID); err != nil || !has {
		t.Fatalf("with a lost row = %v, %v; want records", has, err)
	}
	if has, err := s.VolumeHasRemotePaths(ctx, "other", vID); err != nil || has {
		t.Fatalf("on another destination = %v, %v; want none", has, err)
	}
}

// TestRemotePathTransitionsNeedTheirSourceState: a move applies only to a
// row in the state it starts from, and a batch with one wrong row changes
// nothing, so a record never claims a move it did not witness.
func TestRemotePathTransitionsNeedTheirSourceState(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	d, vID, runID := remotePathFixture(t, s)
	id, err := s.BeginRemotePathCommit(ctx, commitWrite(d, runID))
	if err != nil {
		t.Fatalf("BeginRemotePathCommit: %v", err)
	}

	if err := s.ConfirmRemotePathsDisplaced(ctx, id); err == nil {
		t.Fatal("a committing row was confirmed displaced")
	}
	if err := s.BeginRemotePathsDisplace(ctx, runID, id); err == nil {
		t.Fatal("a committing row began a displacement")
	}
	if err := s.RevertRemotePathsLive(ctx, id); err == nil {
		t.Fatal("a committing row was reverted to live")
	}
	if err := s.ConfirmRemotePathsLive(ctx, id, id+1); err == nil {
		t.Fatal("a batch naming a missing row succeeded")
	}
	rows, _ := s.ListRemotePaths(ctx, "usb", vID)
	if len(rows) != 1 || rows[0].State != RemotePathCommitting {
		t.Fatalf("a failed batch changed the row: %+v", rows)
	}

	if err := s.WithdrawRemotePathCommits(ctx, id); err != nil {
		t.Fatalf("WithdrawRemotePathCommits: %v", err)
	}
	if rows, err := s.ListRemotePaths(ctx, "usb", vID); err != nil || len(rows) != 0 {
		t.Fatalf("rows after the withdrawal = %+v, %v; want none", rows, err)
	}
	live := liveRemotePath(t, s, d, runID, "")
	if err := s.WithdrawRemotePathCommits(ctx, live); err == nil {
		t.Fatal("a live row was withdrawn")
	}
}

// TestRemotePathOneLiveVersionPerPath: while a version is live, no second
// commit may start at its path; once the live one is displacing, it may.
// A displacement that never happened reverts to live.
func TestRemotePathOneLiveVersionPerPath(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	d, vID, runID := remotePathFixture(t, s)
	first, err := s.BeginRemotePathCommit(ctx, commitWrite(d, runID))
	if err != nil {
		t.Fatalf("BeginRemotePathCommit: %v", err)
	}
	if err := s.ConfirmRemotePathsLive(ctx, first); err != nil {
		t.Fatalf("ConfirmRemotePathsLive: %v", err)
	}
	if _, err := s.BeginRemotePathCommit(ctx, commitWrite(d, runID)); err == nil {
		t.Fatal("a second commit started at a path with a live version")
	}
	// Another destination is independent.
	other := commitWrite(d, runID)
	other.Destination = "nas"
	if _, err := s.BeginRemotePathCommit(ctx, other); err != nil {
		t.Fatalf("commit on another destination: %v", err)
	}

	if err := s.BeginRemotePathsDisplace(ctx, runID, first); err != nil {
		t.Fatalf("BeginRemotePathsDisplace: %v", err)
	}
	if err := s.RevertRemotePathsLive(ctx, first); err != nil {
		t.Fatalf("RevertRemotePathsLive: %v", err)
	}
	rows, _ := s.ListLiveRemotePaths(ctx, "usb", vID)
	if len(rows) != 1 || rows[0].DisplacedRunID.Valid {
		t.Fatalf("reverted row = %+v, want live with no displacing run", rows)
	}
}

// TestMirrorCopyLeavesContentMissing: what a destination holds for the packed
// layout counts only bytes where that layout reads them. A live mirror copy
// sits at its path, so a destination whose mirror records outlived a switch
// to the packed layout still uploads the object.
func TestMirrorCopyLeavesContentMissing(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	d, vID, runID := remotePathFixture(t, s)
	id, err := s.BeginRemotePathCommit(ctx, commitWrite(d, runID))
	if err != nil {
		t.Fatalf("BeginRemotePathCommit: %v", err)
	}
	if err := s.ConfirmRemotePathsLive(ctx, id); err != nil {
		t.Fatal(err)
	}
	if missing, err := s.ListContentMissingOnDestination(ctx, vID, "usb"); err != nil || len(missing) != 1 {
		t.Fatalf("missing with only a mirror copy = %v, %v; want the one file", missing, err)
	}
	if err := s.InsertRemoteObject(ctx, RemoteObject{ContentID: d.ContentID, Destination: "usb", UploadedRunID: runID}); err != nil {
		t.Fatal(err)
	}
	if missing, err := s.ListContentMissingOnDestination(ctx, vID, "usb"); err != nil || len(missing) != 0 {
		t.Fatalf("missing with an object = %v, %v; want none", missing, err)
	}
}

// TestResetDestinationClearsRemotePaths: a reset clears the mirror ledger
// with the others, counts it, and leaves the destination without upload
// records.
func TestResetDestinationClearsRemotePaths(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	d, vID, runID := remotePathFixture(t, s)
	if _, err := s.BeginRemotePathCommit(ctx, commitWrite(d, runID)); err != nil {
		t.Fatalf("BeginRemotePathCommit: %v", err)
	}
	if has, err := s.DestinationHasUploadRecords(ctx, "usb"); err != nil || !has {
		t.Fatalf("DestinationHasUploadRecords = %t, %v; want true", has, err)
	}

	_, counts, err := s.ResetDestination(ctx, "usb")
	if err != nil {
		t.Fatalf("ResetDestination: %v", err)
	}
	if counts.RemotePaths != 1 {
		t.Fatalf("counts = %+v, want one remote path", counts)
	}
	if rows, _ := s.ListRemotePaths(ctx, "usb", vID); len(rows) != 0 {
		t.Fatalf("rows after reset = %+v", rows)
	}
	if has, err := s.DestinationHasUploadRecords(ctx, "usb"); err != nil || has {
		t.Fatalf("DestinationHasUploadRecords after reset = %t, %v; want false", has, err)
	}
}

// liveRemotePath commits d at runID on "usb" with checksum (empty for
// none) and confirms it live.
func liveRemotePath(t *testing.T, s *Store, d PathDelta, runID int64, checksum string) int64 {
	t.Helper()
	ctx := context.Background()
	w := commitWrite(d, runID)
	w.ChecksumAlgo, w.Checksum, w.VerifiedAtNs = ChecksumAlgoBlake3, checksum, 7
	id, err := s.BeginRemotePathCommit(ctx, w)
	if err != nil {
		t.Fatalf("BeginRemotePathCommit: %v", err)
	}
	if err := s.ConfirmRemotePathsLive(ctx, id); err != nil {
		t.Fatalf("ConfirmRemotePathsLive: %v", err)
	}
	return id
}

// loseRow marks a row in state lost, as a verify pass does.
func loseRow(t *testing.T, s *Store, id int64, state string, runID int64) {
	t.Helper()
	moved, _, err := s.LoseStoredRemotePath(context.Background(), id, state,
		DestinationAlarm{Destination: "usb", Kind: AlarmKindVerifyMismatch, Detail: "lost", RaisedRunID: runID})
	if err != nil || !moved {
		t.Fatalf("LoseStoredRemotePath = %v, %v; want the row moved", moved, err)
	}
}

// TestMirrorFingerprintsGateOnlyWhileStored: a live or displaced mirror copy
// whose read-back recorded its BLAKE3 counts as fingerprint-verified; one
// without a checksum, or a lost one, does not.
func TestMirrorFingerprintsGateOnlyWhileStored(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	d, vID, runID := remotePathFixture(t, s)
	verified := func() bool {
		t.Helper()
		proofs, err := s.ContentProofKeys(ctx, d.ContentID, "usb")
		ok := len(proofs) > 0
		if err != nil {
			t.Fatal(err)
		}
		pending, err := s.CountVolumeContentsPendingFingerprint(ctx, vID, "usb")
		if err != nil {
			t.Fatal(err)
		}
		if ok != (pending == 0) {
			t.Fatalf("ContentFingerprintVerified = %t but %d content(s) pending", ok, pending)
		}
		return ok
	}

	unhashed := liveRemotePath(t, s, d, runID, "")
	if verified() {
		t.Fatal("a mirror copy without a checksum counts as verified")
	}
	loseRow(t, s, unhashed, RemotePathLive, runID)
	id := liveRemotePath(t, s, d, runID, "abc")
	if !verified() {
		t.Fatal("a live mirror copy with a read-back checksum does not count as verified")
	}
	if err := s.BeginRemotePathsDisplace(ctx, runID, id); err != nil {
		t.Fatal(err)
	}
	if verified() {
		t.Fatal("a copy on its way into history counts as verified")
	}
	if err := s.ConfirmRemotePathsDisplaced(ctx, id); err != nil {
		t.Fatal(err)
	}
	if !verified() {
		t.Fatal("a displaced copy with a read-back checksum does not count as verified")
	}
	loseRow(t, s, id, RemotePathDisplaced, runID)
	if verified() {
		t.Fatal("a lost copy counts as verified")
	}
}

// TestListStoredRemotePathsRotatesByVerification: the verify listing holds
// every live and displaced row, never-verified first, then oldest verified,
// and a re-read moves a row to the back.
func TestListStoredRemotePathsRotatesByVerification(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	d, _, runID := remotePathFixture(t, s)
	first := liveRemotePath(t, s, d, runID, "abc")
	if err := s.BeginRemotePathsDisplace(ctx, runID, first); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmRemotePathsDisplaced(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := liveRemotePath(t, s, d, runID, "")
	ids := func() []int64 {
		t.Helper()
		rows, err := s.ListStoredRemotePaths(ctx, "usb")
		if err != nil {
			t.Fatal(err)
		}
		var out []int64
		for _, r := range rows {
			if r.Volume != "v" || r.Path != "2024/cat.jpg" {
				t.Fatalf("row = %+v, want volume v at 2024/cat.jpg", r)
			}
			out = append(out, r.ID)
		}
		return out
	}
	if got := ids(); len(got) != 2 || got[0] != second || got[1] != first {
		t.Fatalf("order = %v, want the never-verified %d before %d", got, second, first)
	}
	if stamped, err := s.RecordRemotePathVerified(ctx, second, ChecksumAlgoBlake3, "abc", 9, false, 0); err != nil || !stamped {
		t.Fatalf("RecordRemotePathVerified = %t, %v", stamped, err)
	}
	if got := ids(); got[0] != first || got[1] != second {
		t.Fatalf("order after re-reading %d = %v", second, got)
	}
	if stamped, err := s.RecordRemotePathVerified(ctx, second, ChecksumAlgoBlake3, "def", 10, false, 0); err != nil || stamped {
		t.Fatalf("a read replaced the checksum it should re-confirm: %t, %v", stamped, err)
	}
	if stamped, err := s.RecordRemotePathVerified(ctx, second, ChecksumAlgoSHA256, "abc", 11, false, 0); err != nil || stamped {
		t.Fatalf("a check under another algorithm replaced the fingerprint: %t, %v", stamped, err)
	}
}

// TestListRemotePathRepairs: a present path whose current content the
// destination lost is a repair until a new live row holds it again.
func TestListRemotePathRepairs(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	d, vID, runID := remotePathFixture(t, s)
	repairs := func() []PathDelta {
		t.Helper()
		out, err := s.ListRemotePathRepairs(ctx, "usb", vID)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	id := liveRemotePath(t, s, d, runID, "")
	if got := repairs(); len(got) != 0 {
		t.Fatalf("repairs with a live copy = %+v", got)
	}
	loseRow(t, s, id, RemotePathLive, runID)
	got := repairs()
	if len(got) != 1 || got[0].Path != d.Path || got[0].ContentID != d.ContentID || got[0].Status != StatusPresent {
		t.Fatalf("repairs after the copy was lost = %+v, want %s", got, d.Path)
	}
	liveRemotePath(t, s, d, runID, "")
	if got := repairs(); len(got) != 0 {
		t.Fatalf("repairs once a new copy is live = %+v", got)
	}
}

// TestLoseStoredRemotePathOnlyFromTheStateRead: a verify finding marks a
// row lost only while it is still in the state the pass read, so a push
// that moved the row in between keeps its record, and latches the alarm
// with the mark.
func TestLoseStoredRemotePathOnlyFromTheStateRead(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	d, _, runID := remotePathFixture(t, s)
	id := liveRemotePath(t, s, d, runID, "")
	if err := s.BeginRemotePathsDisplace(ctx, runID, id); err != nil {
		t.Fatal(err)
	}
	alarm := DestinationAlarm{Destination: "usb", Kind: AlarmKindVerifyMismatch, Detail: "gone", RaisedRunID: runID}
	if moved, raised, err := s.LoseStoredRemotePath(ctx, id, RemotePathLive, alarm); err != nil || moved || raised {
		t.Fatalf("lose a row read live that is now displacing = %t, %t, %v; want untouched", moved, raised, err)
	}
	if _, err := s.GetDestinationAlarm(ctx, "usb"); !IsNotFound(err) {
		t.Fatalf("alarm without a lost row = %v, want none", err)
	}
	if err := s.ConfirmRemotePathsDisplaced(ctx, id); err != nil {
		t.Fatal(err)
	}
	if moved, raised, err := s.LoseStoredRemotePath(ctx, id, RemotePathDisplaced, alarm); err != nil || !moved || !raised {
		t.Fatalf("lose a displaced row = %t, %t, %v; want moved and raised", moved, raised, err)
	}
	if got, err := s.GetDestinationAlarm(ctx, "usb"); err != nil || got.RaisedRunID != runID {
		t.Fatalf("alarm = %+v, %v; want the one of run %d", got, err, runID)
	}
}

// TestDemoteFingerprintVerifiedVector: a demotion re-stamps only the
// locally advanced fingerprint-verified components, keeping their runs, and
// a later advance upgrades them again.
func TestDemoteFingerprintVerifiedVector(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	_, vID, runID := remotePathFixture(t, s)
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDestinationRunIDVerified(ctx, vID, "usb", self.ID, runID, VerifyMethodFingerprint, false); err != nil {
		t.Fatal(err)
	}
	nas, err := s.GetOrCreateOriginNode(ctx, "nas")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDestinationRunIDPulled(ctx, vID, "usb", nas.ID, runID, VerifyMethodFingerprint, nas.ID, NowNs(), false); err != nil {
		t.Fatal(err)
	}
	if err := s.DemoteFingerprintVerifiedVector(ctx, vID, "usb"); err != nil {
		t.Fatalf("DemoteFingerprintVerifiedVector: %v", err)
	}
	comps, err := s.ListDestinationRunIDs(ctx, vID, "usb")
	if err != nil || len(comps) != 2 || comps[0].VerifyMethod != VerifyMethodPresenceSize || comps[0].OriginRunID != runID {
		t.Fatalf("vector = %+v, %v; want this node's component presence+size at run %d", comps, err, runID)
	}
	if comps[1].VerifyMethod != VerifyMethodFingerprint || !comps[1].SourceNodeID.Valid {
		t.Fatalf("pulled component = %+v, want it left as the pull recorded it", comps[1])
	}
	if err := s.UpsertDestinationRunIDVerified(ctx, vID, "usb", self.ID, runID, VerifyMethodFingerprint, false); err != nil {
		t.Fatal(err)
	}
	if comps, _ := s.ListDestinationRunIDs(ctx, vID, "usb"); comps[0].VerifyMethod != VerifyMethodFingerprint {
		t.Fatalf("vector after a later advance = %+v, want fingerprint-verified again", comps)
	}
}

// TestAbsentFilesStillCountAsPending: a missing or offloaded file whose
// recorded upload has no fingerprint holds the upgrade back.
func TestAbsentFilesStillCountAsPending(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")
	r1 := makeRun(t, s, vID)
	cold := packContentFixture(t, s, vID, r1, "cold.txt", 0xc1)
	gone := packContentFixture(t, s, vID, r1, "gone.txt", 0xc2)
	for _, id := range []int64{cold, gone} {
		if err := s.InsertRemoteObject(ctx, RemoteObject{ContentID: id, Destination: "offsite", UploadedRunID: r1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.MarkOffloaded(ctx, vID, "cold.txt", cold, r1); err != nil {
		t.Fatal(err)
	}
	if n, err := s.MarkMissing(ctx, vID, makeRun(t, s, vID)); err != nil || n != 1 {
		t.Fatalf("MarkMissing = %d, %v; want gone.txt", n, err)
	}

	if n, err := s.CountVolumeContentsPendingFingerprint(ctx, vID, "offsite"); err != nil || n != 2 {
		t.Fatalf("pending = %d, %v; want both absent files", n, err)
	}
}
