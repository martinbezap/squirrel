package store

import (
	"context"
	"database/sql"
	"testing"
)

// TestAStampLeavesALossRecordedSinceItsRecordWasListed: a verify pass reads a
// copy, a push finds it gone, and only then does the pass stamp what it read.
// The loss stays, also for a record that held no proof, as after an index restore.
func TestAStampLeavesALossRecordedSinceItsRecordWasListed(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	contentID, runID := remoteObjectFixture(t, s)
	fingerprint := sql.NullString{String: "aa", Valid: true}
	if err := s.InsertRemoteObject(ctx, RemoteObject{ContentID: contentID, Destination: "offsite", UploadedRunID: runID,
		ChecksumAlgo: fingerprint, Checksum: fingerprint}); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
	listed, err := s.GetRemoteObject(ctx, contentID, "offsite")
	if err != nil {
		t.Fatal(err)
	}
	alarm := DestinationAlarm{Destination: "offsite", Kind: AlarmKindVerifyMismatch, Detail: "gone", RaisedRunID: runID}
	if loss, err := s.LoseUpload(ctx, ObjectUpload, contentID, alarm, false); err != nil || !loss.Raised {
		t.Fatalf("LoseUpload = %+v, %v; want a new loss that raises", loss, err)
	}

	stamped, err := s.MarkUploadVerified(ctx, ListedUpload{Kind: ObjectUpload, ID: contentID, Destination: "offsite",
		VerifiedAtNs: listed.VerifiedAtNs, LostRunID: listed.LostRunID}, NowNs(), 0)

	got, getErr := s.GetRemoteObject(ctx, contentID, "offsite")
	if err != nil || getErr != nil || stamped || got.VerifiedAtNs.Valid || got.LostRunID.Int64 != runID {
		t.Errorf("stamp = %t, %v; record %+v, %v; want the loss left", stamped, err, got, getErr)
	}
}
