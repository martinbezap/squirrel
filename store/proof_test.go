package store

import (
	"bytes"
	"context"
	"database/sql"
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

// openCopy copies the database file alone, as installing it moves it, and opens
// the copy.
func openCopy(t *testing.T, path string) *Store {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(t.TempDir(), "installed.db")
	if err := os.WriteFile(installed, body, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Open(installed)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestPrepareSnapshotInstall: in the copy, every target loses the times that make
// its records count, in all volumes, while the records stay, and the install is
// a run. The snapshot stays byte for byte, also when a statement is refused on
// the way.
func TestPrepareSnapshotInstall(t *testing.T) {
	ctx := context.Background()
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	s, err := Open(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	targets := []string{"configured", "no-longer-configured"}
	seedProof(t, s, "/v", 0x10, targets...)
	seedProof(t, s, "/w", 0x20, targets...)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	passed, err := os.ReadFile(snapshot)
	if err != nil {
		t.Fatal(err)
	}

	installed := filepath.Join(t.TempDir(), "withdrawn.db")
	runID, err := PrepareSnapshotInstall(ctx, snapshot, installed, "snapshot=snapshot.db")
	if err != nil {
		t.Fatal(err)
	}

	s = openCopy(t, installed)
	run, err := s.GetRun(ctx, runID)
	if err != nil || run.Kind != RunKindAudit || run.Status != RunStatusSuccess || run.VolumeID.Valid {
		t.Errorf("run of the install = %+v, %v", run, err)
	}
	audit, err := s.ListRunAudit(ctx, runID)
	if err != nil || len(audit) == 0 || audit[0].Transition != TransitionRecoverIndex || audit[0].Note.String != "snapshot=snapshot.db" {
		t.Errorf("audit of the install = %+v, %v", audit, err)
	}
	for _, target := range targets {
		if verified, all := verifiedRows(t, s, target); verified != 0 || all != 6 {
			t.Errorf("%d of %d rows of %s are verified, want 0 of 6", verified, all, target)
		}
	}
	if now, err := os.ReadFile(snapshot); err != nil || !bytes.Equal(now, passed) {
		t.Errorf("the snapshot changed (%v)", err)
	}
	if _, err := PrepareSnapshotInstall(ctx, snapshot, installed, ""); err == nil {
		t.Error("no error although the file to write is there already")
	}
	s = openCopy(t, snapshot)
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER refuse BEFORE UPDATE ON remote_packs BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareSnapshotInstall(ctx, s.Path(), filepath.Join(t.TempDir(), "refused.db"), ""); err == nil {
		t.Error("no error although a statement was refused")
	}
}
