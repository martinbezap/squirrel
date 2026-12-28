package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// CountVolumeContentsPendingFingerprint counts the volume's distinct
// contents that hold back the fingerprint-verified upgrade on the
// destination. A content counts while no remote_objects row, member pack's
// remote_packs row, or live or displaced mirror copy's remote_paths row on
// the destination carries a checksum and verified_at_ns, and either
//
//   - a present file of the volume holds it, so it still has to be proven,
//     whether or not it was uploaded yet; or
//   - any other file row of the volume observed it and the destination
//     records an upload of it. The file can return at a run the vector
//     already covers, and a peer that pulls the vector has no way to check
//     the content on its own.
//
// Zero means the vector may advance to VerifyMethodFingerprint. The
// reserved sync subtrees are excluded, matching PresentOriginMaxima — they
// never travel to a destination.
func (s *Store) CountVolumeContentsPendingFingerprint(ctx context.Context, volumeID int64, destination string) (int, error) {
	var pending int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM (
			SELECT f.content_id, MAX(f.status = 'present') AS present
			FROM files f
			JOIN folders fo ON fo.id = f.folder_id
			WHERE fo.volume_id = ? AND `+reservedSubtreeFilter+`
			GROUP BY f.content_id
		) f
		WHERE (
			f.present
			OR EXISTS (
				SELECT 1 FROM remote_objects ro
				WHERE ro.content_id = f.content_id AND ro.destination = ?
			)
			OR EXISTS (
				SELECT 1 FROM pack_members pm
				JOIN remote_packs rp ON rp.pack_id = pm.pack_id
				WHERE pm.content_id = f.content_id AND rp.destination = ?
			)
			OR EXISTS (
				SELECT 1 FROM remote_paths rpa
				WHERE rpa.content_id = f.content_id AND rpa.destination = ?
			)
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM remote_objects ro
			WHERE ro.content_id = f.content_id AND ro.destination = ?
			  AND ro.checksum IS NOT NULL AND ro.verified_at_ns IS NOT NULL
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM pack_members pm
			JOIN remote_packs rp ON rp.pack_id = pm.pack_id
			WHERE pm.content_id = f.content_id AND rp.destination = ?
			  AND rp.checksum IS NOT NULL AND rp.verified_at_ns IS NOT NULL
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM remote_paths rpa
			WHERE rpa.content_id = f.content_id AND rpa.destination = ?
			  AND rpa.state IN ('live', 'displaced')
			  AND rpa.checksum IS NOT NULL AND rpa.verified_at_ns IS NOT NULL
		  )
	`, volumeID, destination, destination, destination, destination, destination, destination).Scan(&pending)
	if err != nil {
		return 0, fmt.Errorf("count pending fingerprints for volume %d on %q: %w", volumeID, destination, err)
	}
	return pending, nil
}

// volumeHoldsContent reports whether a present file of the volume holds the
// content at a path a push sends, outside the reserved sync subtrees.
func volumeHoldsContent(ctx context.Context, q rowQuerier, volumeID, contentID int64) (bool, error) {
	var holds bool
	err := q.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM files f
			JOIN folders fo ON fo.id = f.folder_id
			WHERE f.content_id = ? AND f.status = 'present' AND fo.volume_id = ?
			  AND `+reservedSubtreeFilter+`
		)
	`, contentID, volumeID).Scan(&holds)
	if err != nil {
		return false, fmt.Errorf("look up content %d in volume %d: %w", contentID, volumeID, err)
	}
	return holds, nil
}

// ContentProofKeys returns, for each verified fingerprint that backs the
// content on the destination in any layout, the keys its stored file needs,
// none for a plain one. A verified fingerprint is a remote_objects row
// carrying a checksum and a verified_at_ns, a remote_packs row (for a pack
// this content belongs to) likewise re-confirmed, or a live or displaced
// mirror copy whose remote_paths row records the BLAKE3 a read of the stored
// bytes confirmed. The offload gate uses it to certify a presence+size
// component — a coarse vector that only claims bytes-present — so packed
// content gates exactly when its pack has a re-confirmed fingerprint. One
// verified pack vouches for every member.
func (s *Store) ContentProofKeys(ctx context.Context, contentID int64, destination string) ([][]string, error) {
	proofs, err := queryRows(ctx, s.db, `
		SELECT COALESCE(key_fingerprints, '') FROM remote_objects
		WHERE content_id = ?1 AND destination = ?2
		  AND checksum IS NOT NULL AND verified_at_ns IS NOT NULL
		UNION ALL
		SELECT COALESCE(rp.key_fingerprints, '') FROM pack_members pm
		JOIN remote_packs rp ON rp.pack_id = pm.pack_id
		WHERE pm.content_id = ?1 AND rp.destination = ?2
		  AND rp.checksum IS NOT NULL AND rp.verified_at_ns IS NOT NULL
		UNION ALL
		SELECT '' WHERE EXISTS (
			SELECT 1 FROM remote_paths
			WHERE content_id = ?1 AND destination = ?2 AND state IN ('live', 'displaced')
			  AND checksum IS NOT NULL AND verified_at_ns IS NOT NULL
		)
	`, scanFingerprints, contentID, destination)
	if err != nil {
		return nil, fmt.Errorf("lookup content fingerprint on %q: %w", destination, err)
	}
	return proofs, nil
}

// ContentProofKeysOn is ContentProofKeys for each of contentIDs, keyed by
// content id.
func (s *Store) ContentProofKeysOn(ctx context.Context, destination string, contentIDs []int64) (map[int64][][]string, error) {
	ids, err := json.Marshal(contentIDs)
	if err != nil {
		return nil, fmt.Errorf("encode content ids: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `
		WITH named AS MATERIALIZED (SELECT DISTINCT value AS content_id FROM json_each(?2))
		SELECT o.content_id, COALESCE(o.key_fingerprints, '') FROM named
		CROSS JOIN remote_objects o ON o.content_id = named.content_id
		WHERE o.destination = ?1 AND o.checksum IS NOT NULL AND o.verified_at_ns IS NOT NULL
		UNION ALL
		SELECT pm.content_id, COALESCE(rp.key_fingerprints, '') FROM named
		CROSS JOIN pack_members pm ON pm.content_id = named.content_id
		JOIN remote_packs rp ON rp.pack_id = pm.pack_id
		WHERE rp.destination = ?1 AND rp.checksum IS NOT NULL AND rp.verified_at_ns IS NOT NULL
		UNION ALL
		SELECT DISTINCT p.content_id, '' FROM named
		CROSS JOIN remote_paths p ON p.content_id = named.content_id
		WHERE p.destination = ?1 AND p.state IN ('live', 'displaced')
		  AND p.checksum IS NOT NULL AND p.verified_at_ns IS NOT NULL
	`, destination, string(ids))
	if err != nil {
		return nil, fmt.Errorf("lookup content fingerprints on %q: %w", destination, err)
	}
	defer rows.Close()
	out := make(map[int64][][]string)
	for rows.Next() {
		var contentID int64
		var encoded string
		if err := rows.Scan(&contentID, &encoded); err != nil {
			return nil, fmt.Errorf("scan content fingerprint on %q: %w", destination, err)
		}
		out[contentID] = append(out[contentID], decodeFingerprints(encoded))
	}
	return out, rows.Err()
}

// ErrNotAsRecorded marks a place on a destination that does not hold what the
// record of it says.
var ErrNotAsRecorded = errors.New("not there as recorded")

// ErrInsideSource marks a destination that keeps files inside the folder they
// are a copy of.
var ErrInsideSource = errors.New("is the folder itself or lies inside it, so it is no second copy")

// Proof is one of the records ContentProofKeys returns the keys of, with what it
// says the destination holds: a mirror copy, or an object or a pack.
type Proof struct {
	Keys []string
	// Copy is the mirror copy, nil for an object or a pack.
	Copy *StoredRemotePath
	// Pack tells a pack from an object. Key is its content hash or pack key,
	// and Size its size before any encryption.
	Pack bool
	Key  []byte
	Size int64
}

// ContentProofs returns each verified record of the content on the
// destination, every mirror copy of it included.
func (s *Store) ContentProofs(ctx context.Context, contentID int64, destination string) ([]Proof, error) {
	proofs, err := queryRows(ctx, s.db, `
		SELECT 0, c.blake3, c.size_bytes, COALESCE(ro.key_fingerprints, '') FROM remote_objects ro
		JOIN contents c ON c.id = ro.content_id
		WHERE ro.content_id = ?1 AND ro.destination = ?2
		  AND ro.checksum IS NOT NULL AND ro.verified_at_ns IS NOT NULL
		UNION ALL
		SELECT 1, p.pack_key, p.size_bytes, COALESCE(rp.key_fingerprints, '') FROM pack_members pm
		JOIN remote_packs rp ON rp.pack_id = pm.pack_id
		JOIN packs p ON p.id = pm.pack_id
		WHERE pm.content_id = ?1 AND rp.destination = ?2
		  AND rp.checksum IS NOT NULL AND rp.verified_at_ns IS NOT NULL
	`, scanUploadProof, contentID, destination)
	if err != nil {
		return nil, fmt.Errorf("lookup the records of content %d on %q: %w", contentID, destination, err)
	}
	copies, err := s.storedRemotePaths(ctx, `rp.destination = ? AND rp.content_id = ? AND rp.state IN ('live', 'displaced')
		AND rp.checksum IS NOT NULL AND rp.verified_at_ns IS NOT NULL`, destination, contentID)
	if err != nil {
		return nil, fmt.Errorf("lookup the copies of content %d on %q: %w", contentID, destination, err)
	}
	for _, c := range copies {
		proofs = append(proofs, Proof{Copy: &c})
	}
	return proofs, nil
}

func scanUploadProof(s rowScanner) (Proof, error) {
	var p Proof
	var keys string
	err := s.Scan(&p.Pack, &p.Key, &p.Size, &keys)
	p.Keys = decodeFingerprints(keys)
	return p, err
}

func scanFingerprints(s rowScanner) ([]string, error) {
	var encoded string
	err := s.Scan(&encoded)
	return decodeFingerprints(encoded), err
}

// ListVolumesHoldingContent returns the ids of the volumes with a file row
// of any status holding the content.
func (s *Store) ListVolumesHoldingContent(ctx context.Context, contentID int64) ([]int64, error) {
	return queryRows(ctx, s.db, `
		SELECT DISTINCT fo.volume_id
		FROM files f
		JOIN folders fo ON fo.id = f.folder_id
		WHERE f.content_id = ?
		ORDER BY fo.volume_id
	`, scanVolumeID, contentID)
}

// ListVolumesHoldingPack is ListVolumesHoldingContent over every member of
// the pack.
func (s *Store) ListVolumesHoldingPack(ctx context.Context, packID int64) ([]int64, error) {
	return queryRows(ctx, s.db, `
		SELECT DISTINCT fo.volume_id
		FROM pack_members pm
		JOIN files f ON f.content_id = pm.content_id
		JOIN folders fo ON fo.id = f.folder_id
		WHERE pm.pack_id = ?
		ORDER BY fo.volume_id
	`, scanVolumeID, packID)
}

func scanVolumeID(s rowScanner) (int64, error) {
	var id int64
	err := s.Scan(&id)
	return id, err
}

// DestinationHasUploadRecords reports whether the index records any upload
// to the destination, in any volume: a per-hash object, a pack, or a
// mirror path in any state. The push
// watermark rule reads an empty root as a fresh start only when this is
// false; otherwise the root was wiped behind squirrel's back, and a push
// would skip content these records still claim is there.
func (s *Store) DestinationHasUploadRecords(ctx context.Context, destination string) (bool, error) {
	var has int
	err := s.db.QueryRowContext(ctx, `
		SELECT
			EXISTS (SELECT 1 FROM remote_objects WHERE destination = ?)
			OR EXISTS (SELECT 1 FROM remote_packs WHERE destination = ?)
			OR EXISTS (SELECT 1 FROM remote_paths WHERE destination = ?)
	`, destination, destination, destination).Scan(&has)
	if err != nil {
		return false, fmt.Errorf("lookup upload records on %q: %w", destination, err)
	}
	return has != 0, nil
}

// WithdrawDestinationProof clears verified_at_ns on every object, pack and
// mirror copy recorded on the destination and demotes every volume's vector
// there, so none proves its content until a verify pass confirms it again.
// The checksums stay for that comparison.
func (s *Store) WithdrawDestinationProof(ctx context.Context, destination string) error {
	for _, table := range []string{"remote_paths", "remote_objects", "remote_packs"} {
		if _, err := s.db.ExecContext(ctx, `UPDATE `+table+` SET verified_at_ns = NULL WHERE destination = ?`, destination); err != nil {
			return fmt.Errorf("withdraw verifications of %s on %q: %w", table, destination, err)
		}
	}
	volumes, err := s.ListVolumes(ctx)
	if err != nil {
		return err
	}
	for _, v := range volumes {
		if err := s.DemoteFingerprintVerifiedVector(ctx, v.ID, destination); err != nil {
			return err
		}
	}
	return nil
}

// RecordedUpload is a content the index records on a destination, as an
// object of its own or as a member of a pack.
type RecordedUpload struct {
	ContentID int64
	PackID    int64  // zero for an object
	Files     int64  // the volume's present files with the content
	Key       []byte // the object's content hash, or the pack's key
	Size      int64  // the object's or pack's size on the destination
	Blake3    []byte // the content's hash
}

// ListRecordedUploads returns every object and pack member recorded on
// destination, counting the files of the volume that rely on each: what a
// push of it leaves out.
func (s *Store) ListRecordedUploads(ctx context.Context, volumeID int64, destination string) ([]RecordedUpload, error) {
	return queryRows(ctx, s.db, `
		WITH wanted AS (
			SELECT f.content_id, COUNT(*) AS files
			FROM files f
			JOIN folders fo ON fo.id = f.folder_id
			WHERE fo.volume_id = ?1 AND f.status = 'present' AND `+reservedSubtreeFilter+`
			GROUP BY f.content_id
		)
		SELECT c.id, 0 AS pack_id, COALESCE(w.files, 0), c.blake3 AS key, c.size_bytes,
		       c.blake3
		FROM remote_objects ro
		JOIN contents c ON c.id = ro.content_id
		LEFT JOIN wanted w ON w.content_id = ro.content_id
		WHERE ro.destination = ?2
		UNION ALL
		SELECT pm.content_id, p.id, COALESCE(w.files, 0), p.pack_key, p.size_bytes,
		       c.blake3
		FROM remote_packs rp
		JOIN packs p ON p.id = rp.pack_id
		JOIN pack_members pm ON pm.pack_id = rp.pack_id
		JOIN contents c ON c.id = pm.content_id
		LEFT JOIN wanted w ON w.content_id = pm.content_id
		WHERE rp.destination = ?2
		ORDER BY pack_id, key
	`, scanRecordedUpload, volumeID, destination)
}

func scanRecordedUpload(s rowScanner) (RecordedUpload, error) {
	var r RecordedUpload
	err := s.Scan(&r.ContentID, &r.PackID, &r.Files, &r.Key, &r.Size, &r.Blake3)
	return r, err
}

// ContentsLostOn returns the contents destination has a lost upload record of,
// each true where no other upload record of it is left there.
func (s *Store) ContentsLostOn(ctx context.Context, destination string) (map[int64]bool, error) {
	lost, err := queryRows(ctx, s.db, `
		SELECT content_id FROM remote_objects WHERE destination = ?1 AND lost_run_id IS NOT NULL
		UNION SELECT content_id FROM pack_members WHERE pack_id IN (
			SELECT pack_id FROM remote_packs WHERE destination = ?1 AND lost_run_id IS NOT NULL)
		UNION SELECT content_id FROM remote_paths WHERE destination = ?1 AND state = 'lost'
	`, scanID, destination)
	if err != nil {
		return nil, fmt.Errorf("list the contents lost on %q: %w", destination, err)
	}
	recorded, err := s.ContentsRecordedOn(ctx, destination, lost)
	only := make(map[int64]bool, len(lost))
	for _, id := range lost {
		only[id] = !recorded[id]
	}
	return only, err
}

// ContentsRecordedOn returns which of contentIDs destination has an upload
// record of that no verify pass found lost: a per-hash object, a pack the
// content is a member of, or a mirror copy, live or in history.
func (s *Store) ContentsRecordedOn(ctx context.Context, destination string, contentIDs []int64) (map[int64]bool, error) {
	ids, err := json.Marshal(contentIDs)
	if err != nil {
		return nil, fmt.Errorf("encode content ids: %w", err)
	}
	recorded, err := queryRows(ctx, s.db, `
		WITH named AS MATERIALIZED (SELECT DISTINCT value AS content_id FROM json_each(?2))
		SELECT o.content_id FROM named
		CROSS JOIN remote_objects o ON o.content_id = named.content_id
		WHERE o.destination = ?1 AND o.lost_run_id IS NULL
		UNION
		SELECT pm.content_id FROM named
		CROSS JOIN pack_members pm ON pm.content_id = named.content_id
		JOIN remote_packs rp ON rp.pack_id = pm.pack_id
		WHERE rp.destination = ?1 AND rp.lost_run_id IS NULL
		UNION
		SELECT p.content_id FROM named
		CROSS JOIN remote_paths p ON p.content_id = named.content_id
		WHERE p.destination = ?1 AND p.state IN ('live', 'displacing', 'displaced')
	`, scanID, destination, string(ids))
	if err != nil {
		return nil, fmt.Errorf("look up the records on %q: %w", destination, err)
	}
	out := make(map[int64]bool, len(recorded))
	for _, id := range recorded {
		out[id] = true
	}
	return out, nil
}
