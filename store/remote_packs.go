package store

import (
	"context"
	"database/sql"
	"encoding/json"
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
// verify pass found it gone or different. KeyFingerprints is as in
// RemoteObject.
type RemotePack struct {
	PackID        int64
	Destination   string
	UploadedRunID int64
	ChecksumAlgo  sql.NullString
	Checksum      sql.NullString
	VerifiedAtNs  sql.NullInt64

	KeyFingerprints []string
}

// validate reports whether the record names a destination and carries its
// checksum pair whole.
func (p RemotePack) validate() error {
	if p.Destination == "" {
		return fmt.Errorf("destination must be non-empty")
	}
	if p.ChecksumAlgo.Valid != p.Checksum.Valid {
		return fmt.Errorf("checksum_algo and checksum must be set together")
	}
	if p.ChecksumAlgo.Valid && (p.ChecksumAlgo.String == "" || p.Checksum.String == "") {
		return fmt.Errorf("checksum_algo and checksum must be non-empty when set")
	}
	return nil
}

const insertRemotePack = `
	INSERT INTO remote_packs (pack_id, destination, uploaded_run_id, checksum_algo, checksum, verified_at_ns, key_fingerprints)
	VALUES (?, ?, ?, ?, ?, ?, ?)`

// values are the record's columns in insertRemotePack's order.
func (p RemotePack) values() []any {
	return []any{p.PackID, p.Destination, p.UploadedRunID, p.ChecksumAlgo, p.Checksum, p.VerifiedAtNs, encodeFingerprints(p.KeyFingerprints)}
}

// PackPlacement is where one content sits on a destination: the pack that
// holds it and the member's data span in the pack's uncompressed tar.
type PackPlacement struct {
	Blake3     []byte
	PackKey    []byte
	ByteOffset int64
	ByteLength int64
}

// ListMapPlacements returns the placements a run's map on destination lists,
// ordered by pack key and offset:
//
//   - every member of a pack recorded there by a run that no successful sync
//     of that run's volume has followed, the running one's own packs among
//     them, and
//   - every content of contentIDs that a pack recorded there holds.
func (s *Store) ListMapPlacements(ctx context.Context, destination string, contentIDs []int64) ([]PackPlacement, error) {
	ids, err := json.Marshal(contentIDs)
	if err != nil {
		return nil, fmt.Errorf("encode content ids: %w", err)
	}
	return queryRows(ctx, s.db, `
		WITH last_success AS (
			SELECT volume_id, MAX(id) AS run_id FROM runs
			WHERE destination = ?1 AND kind = 'sync' AND status = 'success' AND peer_node_id IS NULL
			GROUP BY volume_id
		)
		SELECT c.blake3, p.pack_key, pm.byte_offset, pm.byte_length
		FROM remote_packs rp
		JOIN runs u ON u.id = rp.uploaded_run_id
		LEFT JOIN last_success l ON l.volume_id = u.volume_id
		JOIN pack_members pm ON pm.pack_id = rp.pack_id
		JOIN packs p ON p.id = rp.pack_id
		JOIN contents c ON c.id = pm.content_id
		WHERE rp.destination = ?1 AND rp.uploaded_run_id > COALESCE(l.run_id, 0)
		UNION
		SELECT c.blake3, p.pack_key, pm.byte_offset, pm.byte_length
		FROM json_each(?2) named
		CROSS JOIN pack_members pm ON pm.content_id = named.value
		JOIN remote_packs rp ON rp.pack_id = pm.pack_id AND rp.destination = ?1
		JOIN packs p ON p.id = pm.pack_id
		JOIN contents c ON c.id = pm.content_id
		ORDER BY 2, 3
	`, scanPackPlacement, destination, string(ids))
}

func scanPackPlacement(s rowScanner) (PackPlacement, error) {
	var p PackPlacement
	err := s.Scan(&p.Blake3, &p.PackKey, &p.ByteOffset, &p.ByteLength)
	return p, err
}

// MarkRemotePackVerified stamps verified_at_ns after a verification pass
// re-read the server checksum and found it equal to the recorded one.
// wasVerified is whether the record held a proof when the pass listed it:
// such a record is stamped only while it still holds one, so a proof
// withdrawn since stays withdrawn, and stamped reports whether it was.
// Returns an error when a record listed without a proof does not exist —
// verifying an unrecorded upload is a caller bug.
func (s *Store) MarkRemotePackVerified(ctx context.Context, packID int64, destination string, atNs int64, wasVerified bool) (stamped bool, err error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE remote_packs SET verified_at_ns = ?
		WHERE pack_id = ? AND destination = ? AND (NOT ? OR verified_at_ns IS NOT NULL)
	`, atNs, packID, destination, wasVerified)
	if err != nil {
		return false, fmt.Errorf("mark remote pack verified: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark remote pack verified rows: %w", err)
	}
	if n == 0 && !wasVerified {
		return false, fmt.Errorf("mark remote pack verified: no remote pack for pack %d on %q", packID, destination)
	}
	return n > 0, nil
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
	var fingerprints string
	err := s.db.QueryRowContext(ctx, `
		SELECT pack_id, destination, uploaded_run_id, checksum_algo, checksum, verified_at_ns, COALESCE(key_fingerprints, '')
		FROM remote_packs
		WHERE pack_id = ? AND destination = ?
	`, packID, destination).
		Scan(&p.PackID, &p.Destination, &p.UploadedRunID, &p.ChecksumAlgo, &p.Checksum, &p.VerifiedAtNs, &fingerprints)
	p.KeyFingerprints = decodeFingerprints(fingerprints)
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
		       r.checksum_algo, r.checksum, r.verified_at_ns, COALESCE(r.key_fingerprints, ''), p.pack_key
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
		var fingerprints string
		if err := rows.Scan(&r.PackID, &r.Destination, &r.UploadedRunID,
			&r.ChecksumAlgo, &r.Checksum, &r.VerifiedAtNs, &fingerprints, &r.PackKey); err != nil {
			return nil, fmt.Errorf("scan remote pack row: %w", err)
		}
		r.KeyFingerprints = decodeFingerprints(fingerprints)
		out = append(out, r)
	}
	return out, rows.Err()
}
