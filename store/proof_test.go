package store

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// seedProof records one verified object, pack and vector component of each
// destination in a new volume.
func seedProof(t *testing.T, s *Store, volumePath string, first byte, destinations ...string) {
	t.Helper()
	ctx := context.Background()
	volumeID := makeVolume(t, s, volumePath)
	runID := makeRun(t, s, volumeID)
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	verified := sql.NullInt64{Int64: NowNs(), Valid: true}
	checksum := sql.NullString{String: "abc", Valid: true}
	algo := sql.NullString{String: ChecksumAlgoBlake3, Valid: true}
	object := packContentFixture(t, s, volumeID, runID, "object", first)
	member := packContentFixture(t, s, volumeID, runID, "member", first+1)
	for _, destination := range destinations {
		if err := s.InsertRemoteObject(ctx, RemoteObject{ContentID: object, Destination: destination, UploadedRunID: runID,
			ChecksumAlgo: algo, Checksum: checksum, VerifiedAtNs: verified}); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordPack(ctx, PackWrite{
			Pack:    Pack{PackKey: packKey(first), SizeBytes: 1, CreatedRunID: runID},
			Members: []PackMember{{ContentID: member, ByteLength: 1}},
		}, RemotePack{Destination: destination, UploadedRunID: runID, ChecksumAlgo: algo, Checksum: checksum, VerifiedAtNs: verified}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertDestinationRunIDVerified(ctx, volumeID, destination, self.ID, runID, VerifyMethodFingerprint, false); err != nil {
			t.Fatal(err)
		}
	}
}

// verifiedRows counts the rows of each destination that carry a verification
// time, and all of its rows, over the three tables seedProof writes.
func verifiedRows(t *testing.T, s *Store, destination string) (verified, all int) {
	t.Helper()
	err := s.db.QueryRowContext(context.Background(), `
		SELECT COUNT(verified_at_ns), COUNT(*) FROM (
			SELECT destination, verified_at_ns FROM destination_run_ids
			UNION ALL SELECT destination, verified_at_ns FROM remote_objects WHERE checksum IS NOT NULL
			UNION ALL SELECT destination, verified_at_ns FROM remote_packs WHERE checksum IS NOT NULL
		) WHERE destination = ?`, destination).Scan(&verified, &all)
	if err != nil {
		t.Fatal(err)
	}
	return verified, all
}

// copyMainFile copies the database file alone, as installing a snapshot moves
// it.
func copyMainFile(t *testing.T, path string) *Store {
	t.Helper()
	from, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	installed := filepath.Join(t.TempDir(), "installed.db")
	to, err := os.Create(installed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(to, from); err != nil {
		t.Fatal(err)
	}
	if err := to.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(installed)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestWithdrawSnapshotProof: every target loses the times that make its records
// count, in all volumes, while the records stay. A failure on the way changes
// nothing.
func TestWithdrawSnapshotProof(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "snapshot.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	targets := []string{"configured", "no-longer-configured"}
	seedProof(t, s, "/v", 0x10, targets...)
	seedProof(t, s, "/w", 0x20, targets...)
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER refuse BEFORE UPDATE ON remote_packs BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	if err := WithdrawSnapshotProof(ctx, path); err == nil {
		t.Fatal("no error although a statement was refused")
	}
	s = copyMainFile(t, path)
	for _, target := range targets {
		if verified, all := verifiedRows(t, s, target); verified != 6 || all != 6 {
			t.Errorf("after a refused withdrawal %d of %d rows of %s are verified, want 6 of 6", verified, all, target)
		}
	}
	if _, err := s.db.ExecContext(ctx, `DROP TRIGGER refuse`); err != nil {
		t.Fatal(err)
	}

	if err := WithdrawSnapshotProof(ctx, s.Path()); err == nil {
		t.Error("no error although the database is open elsewhere")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := WithdrawSnapshotProof(ctx, s.Path()); err != nil {
		t.Fatal(err)
	}
	s = copyMainFile(t, s.Path())
	for _, target := range targets {
		if verified, all := verifiedRows(t, s, target); verified != 0 || all != 6 {
			t.Errorf("%d of %d rows of %s are verified, want 0 of 6", verified, all, target)
		}
	}
}
