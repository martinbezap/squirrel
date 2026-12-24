package store

import (
	"context"
	"fmt"
)

// ContentPresentOnDestination reports whether the content is recorded as
// uploaded to the destination: a remote_objects row (a per-hash object) or a remote_packs row for a
// pack this content belongs to (the packed layout bundles it). Fingerprint
// state is ignored — this is the upload-once dedup gate, the two-source
// generalisation of HasRemoteObject, so a push never re-uploads bytes
// already offsite in either form. Both branches are per-destination: a pack
// this content sits in counts only when that pack was uploaded to *this*
// destination, so a pack landed elsewhere never suppresses a needed upload.
// A mirror copy is at its path rather than where these layouts read their
// bytes, so remote_paths is left to the mirror's own records.
func (s *Store) ContentPresentOnDestination(ctx context.Context, contentID int64, destination string) (bool, error) {
	var present int
	err := s.db.QueryRowContext(ctx, `
		SELECT
			EXISTS (SELECT 1 FROM remote_objects WHERE content_id = ? AND destination = ?)
			OR EXISTS (
				SELECT 1 FROM pack_members pm
				JOIN remote_packs rp ON rp.pack_id = pm.pack_id
				WHERE pm.content_id = ? AND rp.destination = ?
			)
	`, contentID, destination, contentID, destination).Scan(&present)
	if err != nil {
		return false, fmt.Errorf("lookup content presence on %q: %w", destination, err)
	}
	return present != 0, nil
}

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
		SELECT COUNT(DISTINCT f.content_id)
		FROM files f
		JOIN folders fo ON fo.id = f.folder_id
		WHERE fo.volume_id = ?
		  AND `+reservedSubtreeFilter+`
		  AND (
			f.status = 'present'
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

// ContentFingerprintVerified reports whether a verified fingerprint backs
// the content on the destination in any layout: a remote_objects row
// carrying a checksum and a verified_at_ns, a remote_packs row (for a pack
// this content belongs to) likewise re-confirmed, or a live or displaced
// mirror copy whose remote_paths row records the BLAKE3 a read of the
// stored bytes confirmed. The offload gate uses it to certify a
// presence+size component — a coarse vector that only claims bytes-present
// — so packed content gates exactly when its pack has a re-confirmed
// fingerprint, the packed analogue of a per-object fingerprint. One verified pack vouches for every
// member.
func (s *Store) ContentFingerprintVerified(ctx context.Context, contentID int64, destination string) (bool, error) {
	var verified int
	err := s.db.QueryRowContext(ctx, `
		SELECT
			EXISTS (
				SELECT 1 FROM remote_objects
				WHERE content_id = ? AND destination = ?
				  AND checksum IS NOT NULL AND verified_at_ns IS NOT NULL
			)
			OR EXISTS (
				SELECT 1 FROM pack_members pm
				JOIN remote_packs rp ON rp.pack_id = pm.pack_id
				WHERE pm.content_id = ? AND rp.destination = ?
				  AND rp.checksum IS NOT NULL AND rp.verified_at_ns IS NOT NULL
			)
			OR EXISTS (
				SELECT 1 FROM remote_paths
				WHERE content_id = ? AND destination = ? AND state IN ('live', 'displaced')
				  AND checksum IS NOT NULL AND verified_at_ns IS NOT NULL
			)
	`, contentID, destination, contentID, destination, contentID, destination).Scan(&verified)
	if err != nil {
		return false, fmt.Errorf("lookup content fingerprint on %q: %w", destination, err)
	}
	return verified != 0, nil
}

// ContentArtifacts reports whether destination records an object or a pack
// holding the content, and whether any of those carries a fingerprint.
func (s *Store) ContentArtifacts(ctx context.Context, contentID int64, destination string) (recorded, fingerprinted bool, err error) {
	var records, fingerprints int
	err = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COUNT(checksum) FROM (
			SELECT checksum FROM remote_objects WHERE content_id = ? AND destination = ?
			UNION ALL
			SELECT rp.checksum FROM pack_members pm
			JOIN remote_packs rp ON rp.pack_id = pm.pack_id
			WHERE pm.content_id = ? AND rp.destination = ?
		)
	`, contentID, destination, contentID, destination).Scan(&records, &fingerprints)
	if err != nil {
		return false, false, fmt.Errorf("lookup content artifacts on %q: %w", destination, err)
	}
	return records > 0, fingerprints > 0, nil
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
