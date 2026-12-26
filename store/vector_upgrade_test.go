package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"

	"modernc.org/sqlite"
)

// betweenReads runs once from inside the count of the contents still to
// confirm, which reads remote_objects through a view that calls it.
var betweenReads func()

func init() {
	sqlite.MustRegisterScalarFunction("test_between_reads", 0,
		func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
			if run := betweenReads; run != nil {
				betweenReads = nil
				run()
			}
			return int64(1), nil
		})
}

func TestVectorUpgradeClaimsNoFileIndexedBesideIt(t *testing.T) {
	s, vID, self := confirmedOnDisk(t)
	before := ownRun(t, s, vID, self)

	upgradeWithWriteBetweenReads(t, s, vID, func(other *Store) {
		indexAnotherFile(t, other, vID)
	})

	if got := ownRun(t, s, vID, self); got != before {
		t.Errorf("vector covers run %d, want %d: the file indexed beside the upgrade is not on the destination", got, before)
	}
}

func TestVectorUpgradeKeepsWhatAPushRecordedBesideIt(t *testing.T) {
	s, vID, self := confirmedOnDisk(t)
	ctx := context.Background()
	var pushed int64

	upgradeWithWriteBetweenReads(t, s, vID, func(other *Store) {
		pushed = indexAnotherFile(t, other, vID)
		if err := other.AdvanceDestinationVectorTo(ctx, vID, "disk", VerifyMethodPresenceSize,
			[]OriginComponent{{OriginNodeID: self, OriginRunID: pushed}}); err != nil {
			t.Error(err)
		}
	})

	if got := ownRun(t, s, vID, self); got != pushed {
		t.Errorf("vector covers run %d, want %d as the push left it", got, pushed)
	}
	fresh, err := s.ListVolumeDestinationPushFreshness(ctx, vID)
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh) != 1 || fresh[0].OriginRunID != pushed {
		t.Errorf("push freshness = %+v, want run %d as the push left it", fresh, pushed)
	}
}

// confirmedOnDisk is a volume pushed to "disk" whose one file is confirmed
// there, with the vector an upgrade gives it.
func confirmedOnDisk(t *testing.T) (s *Store, vID, self int64) {
	t.Helper()
	ctx := context.Background()
	s = openTestStore(t)
	contentID, indexRun := remoteObjectFixture(t, s)
	vID = makeVolume(t, s, "/v")
	node, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, indexRun, RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertRemoteObject(ctx, RemoteObject{
		ContentID: contentID, Destination: "disk", UploadedRunID: indexRun,
		ChecksumAlgo: nullStr(ChecksumAlgoBlake3), Checksum: nullStr("x"),
		VerifiedAtNs: sql.NullInt64{Int64: 1, Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	push, _, err := s.BeginSyncRunIfClear(ctx, SyncRunSpec{VolumeID: vID, Destination: "disk"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, push, RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.UpgradeDestinationVectorToFingerprintVerified(ctx, vID, "disk", node.ID); err != nil || !ok {
		t.Fatalf("first upgrade = %v, %v, want an upgrade", ok, err)
	}
	return s, vID, node.ID
}

// upgradeWithWriteBetweenReads upgrades the vector while write, on a second
// handle, commits in the middle of it.
func upgradeWithWriteBetweenReads(t *testing.T, s *Store, vID int64, write func(other *Store)) {
	t.Helper()
	ctx := context.Background()
	other, err := Open(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx,
		`CREATE TEMP VIEW remote_objects AS SELECT * FROM main.remote_objects WHERE test_between_reads()`); err != nil {
		t.Fatal(err)
	}
	betweenReads = func() { write(other) }
	if _, err := s.UpgradeDestinationVectorToFingerprintVerified(ctx, vID, "disk", self.ID); err != nil {
		t.Fatal(err)
	}
	if betweenReads != nil {
		t.Fatal("the upgrade never read remote_objects, so nothing was written beside it")
	}
}

func indexAnotherFile(t *testing.T, s *Store, vID int64) (runID int64) {
	t.Helper()
	runID = makeRun(t, s, vID)
	if err := s.Upsert(context.Background(), FileRow{
		VolumeID: vID, Path: "b.txt", Blake3: digest(0xbb), SizeBytes: 1, MtimeNs: 1,
		Status: StatusPresent, FirstSeenRunID: runID, LastSeenRunID: runID, IndexedAtNs: 1,
	}, nil); err != nil {
		t.Errorf("Upsert: %v", err)
	}
	return runID
}

func ownRun(t *testing.T, s *Store, vID, self int64) int64 {
	t.Helper()
	component, err := s.GetDestinationRunID(context.Background(), vID, "disk", self)
	if err != nil {
		t.Fatal(err)
	}
	return component.OriginRunID
}
