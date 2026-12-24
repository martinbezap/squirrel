package store

import (
	"context"
	"database/sql"
	"fmt"
)

// RemotePack is the per-(pack, destination) upload record for the packed
// layout — the pack-level analog of RemoteObject. The row is written once,
// as the pack lands. ChecksumAlgo and Checksum carry the checksum the
// destination's server computed for the pack then, compared verbatim on
// later verification passes. The pair is NULL together, and stays so, when
// the server offered none (a CHECK in the schema keeps the two columns
// paired). One re-confirmed fingerprint per pack vouches for every content
// the pack holds, so a verified remote_packs row certifies all its members
// offsite. UploadedRunID references the local run that performed the
// upload; VerifiedAtNs is NULL when the pack carries no fingerprint, or a
// verify pass found it gone or different.
type RemotePack struct {
	PackID        int64
	Destination   string
	UploadedRunID int64
	ChecksumAlgo  sql.NullString
	Checksum      sql.NullString
	VerifiedAtNs  sql.NullInt64
}

// InsertRemotePack records one freshly uploaded pack, with the checksum
// pair NULL when the landing produced no fingerprint. A pack's bytes are
// content-global and uploaded at most once per destination, so a second
// insert for the same (pack, destination) fails on the primary key and the
// record future verifications compare against stays.
func (s *Store) InsertRemotePack(ctx context.Context, p RemotePack) error {
	if p.Destination == "" {
		return fmt.Errorf("InsertRemotePack: destination must be non-empty")
	}
	if p.ChecksumAlgo.Valid != p.Checksum.Valid {
		return fmt.Errorf("InsertRemotePack: checksum_algo and checksum must be set together")
	}
	if p.ChecksumAlgo.Valid && (p.ChecksumAlgo.String == "" || p.Checksum.String == "") {
		return fmt.Errorf("InsertRemotePack: checksum_algo and checksum must be non-empty when set")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO remote_packs (pack_id, destination, uploaded_run_id, checksum_algo, checksum, verified_at_ns)
		VALUES (?, ?, ?, ?, ?, ?)
	`, p.PackID, p.Destination, p.UploadedRunID, p.ChecksumAlgo, p.Checksum, p.VerifiedAtNs)
	if err != nil {
		return fmt.Errorf("insert remote pack: %w", err)
	}
	return nil
}

// MarkRemotePackVerified stamps verified_at_ns after a verification pass
// re-read the server checksum and found it equal to the recorded one.
// Returns an error when no record exists for the pair — verifying an
// unrecorded upload is a caller bug.
func (s *Store) MarkRemotePackVerified(ctx context.Context, packID int64, destination string, atNs int64) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE remote_packs SET verified_at_ns = ?
		WHERE pack_id = ? AND destination = ?
	`, atNs, packID, destination)
	if err != nil {
		return fmt.Errorf("mark remote pack verified: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("mark remote pack verified rows: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("mark remote pack verified: no remote pack for pack %d on %q", packID, destination)
	}
	return nil
}

// WithdrawRemotePackVerification is WithdrawRemoteObjectVerification for a
// pack: its record stops proving any of its members.
func (s *Store) WithdrawRemotePackVerification(ctx context.Context, packID int64, destination string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE remote_packs SET verified_at_ns = NULL
		WHERE pack_id = ? AND destination = ?
	`, packID, destination)
	if err != nil {
		return fmt.Errorf("withdraw remote pack verification: %w", err)
	}
	return nil
}

// GetRemotePack returns the upload record for one (pack, destination), or
// sql.ErrNoRows when the pack was never recorded as uploaded there.
func (s *Store) GetRemotePack(ctx context.Context, packID int64, destination string) (RemotePack, error) {
	var p RemotePack
	err := s.db.QueryRowContext(ctx, `
		SELECT pack_id, destination, uploaded_run_id, checksum_algo, checksum, verified_at_ns
		FROM remote_packs
		WHERE pack_id = ? AND destination = ?
	`, packID, destination).
		Scan(&p.PackID, &p.Destination, &p.UploadedRunID, &p.ChecksumAlgo, &p.Checksum, &p.VerifiedAtNs)
	return p, err
}

// RemotePackRecord pairs an upload record with its pack key; the
// destination-side pack file is named by the lowercase hex of PackKey.
type RemotePackRecord struct {
	RemotePack
	PackKey []byte
}

// ListRemotePacks returns every upload record for the destination with the
// pack key joined in, ordered by key so verification output is
// deterministic.
func (s *Store) ListRemotePacks(ctx context.Context, destination string) ([]RemotePackRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.pack_id, r.destination, r.uploaded_run_id,
		       r.checksum_algo, r.checksum, r.verified_at_ns, p.pack_key
		FROM remote_packs r
		JOIN packs p ON p.id = r.pack_id
		WHERE r.destination = ?
		ORDER BY p.pack_key
	`, destination)
	if err != nil {
		return nil, fmt.Errorf("list remote packs for %q: %w", destination, err)
	}
	defer rows.Close()
	var out []RemotePackRecord
	for rows.Next() {
		var r RemotePackRecord
		if err := rows.Scan(&r.PackID, &r.Destination, &r.UploadedRunID,
			&r.ChecksumAlgo, &r.Checksum, &r.VerifiedAtNs, &r.PackKey); err != nil {
			return nil, fmt.Errorf("scan remote pack row: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
