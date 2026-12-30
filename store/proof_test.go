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

// TestPrepareSnapshotInstallDropsAcknowledgements: in the copy each loss stays
// and none is acknowledged, since a copy may have come back and been lost again
// after the snapshot.
func TestPrepareSnapshotInstallDropsAcknowledgements(t *testing.T) {
	ctx := context.Background()
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	s, err := Open(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	seedProof(t, s, "/v", 0x10, "vault")
	for _, table := range []string{"remote_objects", "remote_packs"} {
		if _, err := s.db.ExecContext(ctx, `UPDATE `+table+` SET lost_run_id = uploaded_run_id, loss_acknowledged_at_ns = 1`); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	installed := filepath.Join(t.TempDir(), "installed.db")
	if _, err := PrepareSnapshotInstall(ctx, snapshot, installed, ""); err != nil {
		t.Fatal(err)
	}

	s = openCopy(t, installed)
	for _, table := range []string{"remote_objects", "remote_packs"} {
		var lost, acknowledged int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(lost_run_id), COUNT(loss_acknowledged_at_ns) FROM `+table).Scan(&lost, &acknowledged); err != nil {
			t.Fatal(err)
		}
		if lost != 1 || acknowledged != 0 {
			t.Errorf("%s: %d loss(es), %d acknowledged; want the loss alone", table, lost, acknowledged)
		}
	}
}

// TestPrepareSnapshotInstallTakesASnapshotFromBeforeLosses: a snapshot of
// version 35, whose records have no columns for a loss, installs and migrates.
func TestPrepareSnapshotInstallTakesASnapshotFromBeforeLosses(t *testing.T) {
	ctx := context.Background()
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	old := openAtSchemaVersion(t, snapshot, 35)
	for _, q := range []string{
		`INSERT INTO runs (kind, started_at_ns, status) VALUES ('audit', 1, 'success')`,
		`INSERT INTO contents (blake3, size_bytes) VALUES (zeroblob(32), 5)`,
		`INSERT INTO remote_objects (content_id, destination, uploaded_run_id, checksum_algo, checksum, verified_at_ns) SELECT id, 'vault', 1, 'sha256', 'aa', 2 FROM contents`,
	} {
		if _, err := old.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	if err := old.db.Close(); err != nil {
		t.Fatal(err)
	}

	installed := filepath.Join(t.TempDir(), "installed.db")
	if _, err := PrepareSnapshotInstall(ctx, snapshot, installed, ""); err != nil {
		t.Fatal(err)
	}

	s := openCopy(t, installed)
	var records, verified int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(verified_at_ns) FROM remote_objects`).Scan(&records, &verified); err != nil {
		t.Fatal(err)
	}
	if records != 1 || verified != 0 {
		t.Errorf("%d record(s), %d verified; want the record without its proof", records, verified)
	}
}

// TestPrepareSnapshotInstallForgetsWhatPeersAgreedOn: files were offloaded and put
// back since the snapshot.
func TestPrepareSnapshotInstallForgetsWhatPeersAgreedOn(t *testing.T) {
	f := newAgreedFixture(t)
	if err := f.Agree(t.Context(), f.other, []AgreedFile{{"a", digest(1)}}); err != nil {
		t.Fatal(err)
	}
	if err := f.RecordDeletion(t.Context(), f.run, f.peer, AgreedFile{"b", digest(2)}); err != nil {
		t.Fatal(err)
	}
	snapshot, installed := filepath.Join(t.TempDir(), "snapshot.db"), filepath.Join(t.TempDir(), "installed.db")
	if err := f.Backup(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}

	if _, err := PrepareSnapshotInstall(t.Context(), snapshot, installed, ""); err != nil {
		t.Fatal(err)
	}

	f.Store = openCopy(t, installed)
	f.requireAgreed(t, f.other, "a", 0)
	f.requireAgreed(t, f.peer, "b", 0)
	f.requireDeleted(t, "b", 0)
}
