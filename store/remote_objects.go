package store

import (
	"context"
	"database/sql"
	"fmt"
)

// RemoteObject is the per-(content, destination) upload record. The row is
// written once, as the object lands. ChecksumAlgo and Checksum carry the
// checksum the destination's server computed for the object then, compared
// verbatim ("value then" vs "value now") on later verification passes. The
// pair is NULL together, and stays so, when the server offered none (a
// CHECK in the schema keeps the two columns paired). UploadedRunID
// references the local run that performed the upload. VerifiedAtNs is
// stamped together with a fingerprint, and again by each later verify pass
// that finds the object matching it. A pass that finds the object gone or
// different withdraws the stamp and keeps the fingerprint. KeyFingerprints
// names the keys the stored file needs: the root's first key, which names it,
// and the one that opens it, once when both are the same. It is empty for a
// plain file.
type RemoteObject struct {
	ContentID     int64
	Destination   string
	UploadedRunID int64
	ChecksumAlgo  sql.NullString
	Checksum      sql.NullString
	VerifiedAtNs  sql.NullInt64

	KeyFingerprints []string
}

// InsertRemoteObject records one freshly uploaded object, with its
// fingerprint when the landing produced one and with the checksum pair NULL
// otherwise. Content is uploaded at most once per destination (objects are
// named by content and append-only), so a second insert for the same
// (content, destination) fails on the primary key and the record future
// verifications compare against stays.
func (s *Store) InsertRemoteObject(ctx context.Context, o RemoteObject) error {
	if o.Destination == "" {
		return fmt.Errorf("InsertRemoteObject: destination must be non-empty")
	}
	if o.ChecksumAlgo.Valid != o.Checksum.Valid {
		return fmt.Errorf("InsertRemoteObject: checksum_algo and checksum must be set together")
	}
	if o.ChecksumAlgo.Valid && (o.ChecksumAlgo.String == "" || o.Checksum.String == "") {
		return fmt.Errorf("InsertRemoteObject: checksum_algo and checksum must be non-empty when set")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO remote_objects (content_id, destination, uploaded_run_id, checksum_algo, checksum, verified_at_ns, key_fingerprints)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, o.ContentID, o.Destination, o.UploadedRunID, o.ChecksumAlgo, o.Checksum, o.VerifiedAtNs, encodeFingerprints(o.KeyFingerprints))
	if err != nil {
		return fmt.Errorf("insert remote object: %w", err)
	}
	return nil
}

// RemoteObjectRecord pairs an upload record with its content hash; the
// destination-side object key is the lowercase hex of Blake3.
type RemoteObjectRecord struct {
	RemoteObject
	Blake3 []byte
}

// ListRemoteObjects returns every upload record for the destination with
// the content hash joined in, ordered by hash so verification output is
// deterministic.
func (s *Store) ListRemoteObjects(ctx context.Context, destination string) ([]RemoteObjectRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.content_id, r.destination, r.uploaded_run_id,
		       r.checksum_algo, r.checksum, r.verified_at_ns, COALESCE(r.key_fingerprints, ''), c.blake3
		FROM remote_objects r
		JOIN contents c ON c.id = r.content_id
		WHERE r.destination = ?
		ORDER BY c.blake3
	`, destination)
	if err != nil {
		return nil, fmt.Errorf("list remote objects for %q: %w", destination, err)
	}
	defer rows.Close()
	var out []RemoteObjectRecord
	for rows.Next() {
		var r RemoteObjectRecord
		var fingerprints string
		if err := rows.Scan(&r.ContentID, &r.Destination, &r.UploadedRunID,
			&r.ChecksumAlgo, &r.Checksum, &r.VerifiedAtNs, &fingerprints, &r.Blake3); err != nil {
			return nil, fmt.Errorf("scan remote object row: %w", err)
		}
		r.KeyFingerprints = decodeFingerprints(fingerprints)
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRemoteObject returns the upload record for one (content,
// destination), or sql.ErrNoRows when the content was never recorded as
// uploaded there.
func (s *Store) GetRemoteObject(ctx context.Context, contentID int64, destination string) (RemoteObject, error) {
	var o RemoteObject
	var fingerprints string
	err := s.db.QueryRowContext(ctx, `
		SELECT content_id, destination, uploaded_run_id, checksum_algo, checksum, verified_at_ns, COALESCE(key_fingerprints, '')
		FROM remote_objects
		WHERE content_id = ? AND destination = ?
	`, contentID, destination).
		Scan(&o.ContentID, &o.Destination, &o.UploadedRunID, &o.ChecksumAlgo, &o.Checksum, &o.VerifiedAtNs, &fingerprints)
	o.KeyFingerprints = decodeFingerprints(fingerprints)
	return o, err
}

// MarkRemoteObjectVerified stamps verified_at_ns after a verification
// pass re-read the server checksum and found it equal to the recorded
// one. wasVerified is whether the record held a proof when the pass listed
// it: such a record is stamped only while it still holds one, so a proof
// withdrawn since stays withdrawn, and stamped reports whether it was.
// Returns an error when a record listed without a proof does not exist —
// verifying an unrecorded upload is a caller bug.
func (s *Store) MarkRemoteObjectVerified(ctx context.Context, contentID int64, destination string, atNs int64, wasVerified bool) (stamped bool, err error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE remote_objects SET verified_at_ns = ?
		WHERE content_id = ? AND destination = ? AND (NOT ? OR verified_at_ns IS NOT NULL)
	`, atNs, contentID, destination, wasVerified)
	if err != nil {
		return false, fmt.Errorf("mark remote object verified: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark remote object verified rows: %w", err)
	}
	if n == 0 && !wasVerified {
		return false, fmt.Errorf("mark remote object verified: no remote object for content %d on %q", contentID, destination)
	}
	return n > 0, nil
}

// WithdrawRemoteObjectVerification clears verified_at_ns after a
// verification pass found the object gone or different, so the record stops
// proving the content is at the destination. The recorded checksum stays for
// inspection and for the next comparison.
func (s *Store) WithdrawRemoteObjectVerification(ctx context.Context, contentID int64, destination string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE remote_objects SET verified_at_ns = NULL
		WHERE content_id = ? AND destination = ?
	`, contentID, destination)
	if err != nil {
		return fmt.Errorf("withdraw remote object verification: %w", err)
	}
	return nil
}
