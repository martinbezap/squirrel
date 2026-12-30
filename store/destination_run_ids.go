package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Verification methods recorded on a durability component's
// VerifyMethod. They name the comparison that last advanced the
// component, so the offload gate can require a genuinely content-checked
// method before it deletes the only local copy. sync re-exports the ones it
// records as its VerifyMethod* identifiers, keeping one source of truth.
const (
	// VerifyMethodChecksum is a backend's checksum comparison under a hash
	// other than the index's BLAKE3, found on components older versions
	// recorded. The offload gate refuses it: an object missing its hash on
	// either side passed on size alone.
	VerifyMethodChecksum = "checksum"
	// VerifyMethodSizeMtime is a size+mtime comparison, found on components
	// older versions recorded. The offload gate refuses it: it compares no
	// content.
	VerifyMethodSizeMtime = "size+mtime"
	// VerifyMethodPeer is the node-sync handshake's receiver-side BLAKE3
	// re-hash of every delivered path.
	VerifyMethodPeer = "peer-blake3"
	// VerifyMethodKopia is found on components recorded for a Kopia
	// repository, which older versions wrote. The offload gate refuses it: it
	// spoke for one snapshot, which Kopia expires by its own rules.
	VerifyMethodKopia = "kopia-verify"
	// VerifyMethodPresenceSize is a mirror or packed push's check: what it
	// landed is present at the expected size. Not a content check on its own
	// — a verified fingerprint must back the content before such a component
	// gates offload.
	VerifyMethodPresenceSize = "presence+size"
	// VerifyMethodFingerprint is the upgrade of a presence+size component
	// once every object and pack backing the (volume, destination) pair
	// carries a verified fingerprint (the hash computed for the stored bytes
	// as they landed). A push and `squirrel verify` both mint it (see
	// UpgradeDestinationVectorToFingerprintVerified). On the node that
	// advanced it, the offload gate still asks for each file's own
	// fingerprint — hence it is absent from ContentVerifiedMethod. A
	// durability pull carries it on only while the responder's verify cadence
	// re-confirms it.
	VerifyMethodFingerprint = "fingerprint-verified"
)

// ContentVerifiedMethod reports whether a durability component advanced
// by method vouches by itself for every file it covers, so the offload gate
// may delete a local copy on it.
// A presence-only, size+mtime, or checksum method is not content-verified;
// an empty method (a pre-v19 component, or one whose provenance is unknown)
// is treated as unverified so the gate refuses rather than over-claims.
//
// VerifyMethodFingerprint is excluded: the offload gate reads each file's own
// fingerprint for it.
func ContentVerifiedMethod(method string) bool {
	return method == VerifyMethodPeer
}

// KnownVerifyMethod reports whether method is one of the defined
// verification-method identifiers above. It exists for the wire
// boundary: a pulled durability component carries its origin's
// VerifyMethod verbatim, so an unrecognised non-empty method should be
// refused on receipt rather than stored and silently ignored. The empty
// method (a pre-v19 row, or one whose provenance is unknown) is a
// legitimate "unverified" state and is deliberately excluded here;
// callers that accept it test for "" explicitly.
func KnownVerifyMethod(method string) bool {
	switch method {
	case VerifyMethodChecksum, VerifyMethodSizeMtime, VerifyMethodPeer, VerifyMethodKopia, VerifyMethodPresenceSize, VerifyMethodFingerprint:
		return true
	default:
		return false
	}
}

// DestinationRunID is one component of a destination's durability
// version vector: the highest origin-space run id of OriginNodeID's
// content known durable on Destination for VolumeID. Destination is the
// unified target name — a destination or a peer node name, the
// same namespace runs.destination uses. OriginRunID is in the origin
// node's run space, so like contents.origin_run_id it is not a local
// runs FK. Content with origin (N, r) is durable on a destination iff
// the vector's component for N is ≥ r. VerifyMethod names the comparison
// that last advanced the component (empty for a pre-v19 row).
//
// SourceNodeID is the provenance class: NULL when the component is this
// node's own record (a transfer or verify pass it observed itself, via
// AdvanceDestinationVectorTo), and the asserting peer's node id when it was
// taken from a durability pull. The offload gate reads own records alone; a
// pulled one is what status shows about a destination.
//
// Provenance is single-hop: the durability responder serves its whole
// vector, including components it itself pulled from a third node, so on a
// multi-hop relay SourceNodeID names the peer this node pulled from — the
// last relay — not the original asserter.
//
// UpdatedAtNs is the wall-clock of the last applied write — bumped even
// by an equal-value re-confirmation. VerifiedAtNs is the narrower
// freshness signal the time-based staleness policy reads:
// it advances only on a write that carries a recorded verify method or
// strictly advances the run, so a methodless no-op touch never makes
// evidence look freshly checked. The method need not be content-verified —
// a shallow size+mtime re-check refreshes the clock too — because the gate
// independently requires a content-verified method before offload; the
// freshness and the content-verification conditions are orthogonal. NULL
// means the verification time is unknown (a pre-v23 row, or a methodless
// advance that never carried verification) — that reads as infinitely stale
// when a max age is configured. For a pulled component it records the
// responder's own verification instant, capped at now, so the puller shows
// no fresher evidence than the peer holds.
type DestinationRunID struct {
	VolumeID     int64
	Destination  string
	OriginNodeID int64
	OriginRunID  int64
	UpdatedAtNs  int64
	VerifyMethod string
	SourceNodeID sql.NullInt64
	VerifiedAtNs sql.NullInt64
}

// DestinationRunIDHistory is one row of the insert-only
// destination_run_ids_history log: a single vector-component advance.
// AtNs is the insertion timestamp; rows written in the same tick still
// order by id. VerifyMethod records the method behind this advance.
// SourceNodeID records the advance's provenance (NULL locally-verified,
// else the asserting peer) so the audit log traces revocation, not just
// the live vector.
type DestinationRunIDHistory struct {
	ID           int64
	VolumeID     int64
	Destination  string
	OriginNodeID int64
	OriginRunID  int64
	AtNs         int64
	VerifyMethod string
	SourceNodeID sql.NullInt64
}

// DestinationRewindError carries the rejected and current vector
// components when UpsertDestinationRunID refuses a backwards move. It
// wraps ErrWatermarkRewind so errors.Is matches the shared sentinel.
type DestinationRewindError struct {
	VolumeID     int64
	Destination  string
	OriginNodeID int64
	Current      int64
	Attempted    int64
}

func (e *DestinationRewindError) Error() string {
	return fmt.Sprintf(
		"destination %q watermark for volume %d origin node %d would move backwards from %d to %d; pass allowRewind to override",
		e.Destination, e.VolumeID, e.OriginNodeID, e.Current, e.Attempted)
}

func (e *DestinationRewindError) Unwrap() error { return ErrWatermarkRewind }

// GetDestinationRunID returns one vector component, or sql.ErrNoRows
// when the destination has never recorded durability for content
// originating at originNodeID. "No row" imposes no floor: any origin
// run id advances from it.
func (s *Store) GetDestinationRunID(ctx context.Context, volumeID int64, destination string, originNodeID int64) (DestinationRunID, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT volume_id, destination, origin_node_id, origin_run_id, updated_at_ns, verify_method, source_node_id, verified_at_ns
		 FROM destination_run_ids
		 WHERE volume_id = ? AND destination = ? AND origin_node_id = ?`,
		volumeID, destination, originNodeID)
	return scanDestinationRunID(row)
}

// ListDestinationRunIDs returns the full durability vector for one
// (volume, destination), ordered by origin node id. An empty slice
// means the destination has no recorded durability yet.
func (s *Store) ListDestinationRunIDs(ctx context.Context, volumeID int64, destination string) ([]DestinationRunID, error) {
	return queryRows(ctx, s.db,
		`SELECT volume_id, destination, origin_node_id, origin_run_id, updated_at_ns, verify_method, source_node_id, verified_at_ns
		 FROM destination_run_ids
		 WHERE volume_id = ? AND destination = ?
		 ORDER BY origin_node_id`,
		scanDestinationRunID, volumeID, destination)
}

// ListVolumeDestinationRunIDs returns every recorded vector component
// for the volume across all destinations, ordered by destination then
// origin node id. The peer durability endpoint serves this listing so
// a peer can hold offline evidence about destinations only this node
// can see.
func (s *Store) ListVolumeDestinationRunIDs(ctx context.Context, volumeID int64) ([]DestinationRunID, error) {
	return queryRows(ctx, s.db,
		`SELECT volume_id, destination, origin_node_id, origin_run_id, updated_at_ns, verify_method, source_node_id, verified_at_ns
		 FROM destination_run_ids
		 WHERE volume_id = ?
		 ORDER BY destination, origin_node_id`,
		scanDestinationRunID, volumeID)
}

func scanDestinationRunID(s rowScanner) (DestinationRunID, error) {
	var d DestinationRunID
	var method sql.NullString
	err := s.Scan(&d.VolumeID, &d.Destination, &d.OriginNodeID, &d.OriginRunID, &d.UpdatedAtNs, &method, &d.SourceNodeID, &d.VerifiedAtNs)
	d.VerifyMethod = method.String
	return d, err
}

// AdvanceDestinationVectorTo advances the destination's durability
// vector to exactly the supplied components, tagging each with
// verifyMethod. Callers compute the components once from the push's own
// enumeration snapshot (a manifest delta, a peer plan, a
// pre-transfer listing) so the advance reflects only what was actually
// transferred — never a wider live set re-read after the transfer, which
// would claim durability for rows committed mid-push. Each component
// routes through the monotonic upsert; an attempted rewind is skipped
// (the recorded floor already covers it). This is the single
// advancement path the destination handlers and the peer-sync initiator
// use rather than writing components directly.
func (s *Store) AdvanceDestinationVectorTo(ctx context.Context, volumeID int64, destination, verifyMethod string, components []OriginComponent) error {
	if err := s.advanceVector(ctx, volumeID, destination, verifyMethod, components); err != nil {
		return err
	}
	return s.recordPushFreshness(ctx, volumeID, destination, components)
}

func (s *Store) advanceVector(ctx context.Context, volumeID int64, destination, verifyMethod string, components []OriginComponent) error {
	for _, c := range components {
		err := s.upsertDestinationRunID(ctx, volumeID, destination, c.OriginNodeID, c.OriginRunID, verifyMethod, sql.NullInt64{}, nil, false)
		if errors.Is(err, ErrWatermarkRewind) {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// UpgradeDestinationVectorToFingerprintVerified re-stamps the destination's
// whole durability vector for the volume as VerifyMethodFingerprint when —
// and only when — CountVolumeContentsPendingFingerprint is zero. A clean
// `squirrel verify` pass calls it, which renews the age of the evidence.
// The advance covers the whole present set, so one pending content holds
// all of it.
//
// selfNodeID is the coordinate NULL-origin content counts under, the same
// PresentOriginMaxima the push captured. It returns whether the vector was
// upgraded; a pending artifact, an empty present set, or a destination this
// volume has never successfully pushed to all return (false, nil) without
// touching the vector — the last guard keeps content that is durable on the
// destination only through *another* volume's push (objects are
// destination-global) from minting a vector component for a volume whose
// path→hash manifest never landed there.
func (s *Store) UpgradeDestinationVectorToFingerprintVerified(ctx context.Context, volumeID int64, destination string, selfNodeID int64) (bool, error) {
	if _, err := s.LatestSuccessfulSyncRun(ctx, volumeID, destination, PushToDestination); err != nil {
		if IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("lookup last successful sync of %q: %w", destination, err)
	}
	// The maxima are read first, so the count judges every file they cover.
	components, err := s.PresentOriginMaxima(ctx, volumeID, selfNodeID)
	if err != nil {
		return false, err
	}
	if len(components) == 0 {
		return false, nil
	}
	pending, err := s.CountVolumeContentsPendingFingerprint(ctx, volumeID, destination)
	if err != nil {
		return false, err
	}
	if pending != 0 {
		return false, nil
	}
	if err := s.advanceVector(ctx, volumeID, destination, VerifyMethodFingerprint, components); err != nil {
		return false, fmt.Errorf("upgrade destination vector for %q: %w", destination, err)
	}
	return true, nil
}

// DemoteFingerprintVerifiedVector re-stamps every locally advanced
// fingerprint-verified component of the (volume, destination) vector as
// presence+size, at the run and verification instant it already records:
// a verify pass found content the destination held gone or changed, or a
// push left content without a fingerprint, so the vector no longer vouches
// for the volume as a whole. The offload gate then
// checks each content's own fingerprint, and a peer pulling the vector sees
// presence+size. A push or a clean verify pass that leaves nothing pending
// upgrades it again. Each demotion is logged in destination_run_ids_history.
func (s *Store) DemoteFingerprintVerifiedVector(ctx context.Context, volumeID int64, destination string) error {
	components, err := s.ListDestinationRunIDs(ctx, volumeID, destination)
	if err != nil {
		return err
	}
	for _, c := range components {
		if c.VerifyMethod != VerifyMethodFingerprint || c.SourceNodeID.Valid {
			continue
		}
		verifiedAt := c.VerifiedAtNs
		if err := s.upsertDestinationRunID(ctx, volumeID, destination, c.OriginNodeID, c.OriginRunID, VerifyMethodPresenceSize, sql.NullInt64{}, &verifiedAt, false); err != nil {
			return fmt.Errorf("demote vector of %q: %w", destination, err)
		}
	}
	return nil
}

// recordPushFreshness overwrites the destination's push-freshness maxima
// to exactly the supplied snapshot — the per-origin-node maxima of the
// present set this push enumerated. Distinct from the monotonic vector
// advance above: freshness reflects only the latest push, so a push that
// dropped content from the present set lowers the maxima. A durability
// pull carries it to peers.
//
// A node absent from the snapshot keeps its prior freshness row: the push
// enumerated no present content for that origin, which says nothing about
// whether that node's earlier content stopped being fresh, so leaving the
// row is the conservative choice (the monotonic vector still governs
// durability).
func (s *Store) recordPushFreshness(ctx context.Context, volumeID int64, destination string, components []OriginComponent) error {
	for _, c := range components {
		if err := s.UpsertDestinationPushFreshness(ctx, volumeID, destination, c.OriginNodeID, c.OriginRunID); err != nil {
			return err
		}
	}
	return nil
}

// OriginComponent is one (origin node, max origin run) pair computed
// over a volume's present rows by PresentOriginMaxima.
type OriginComponent struct {
	OriginNodeID int64
	OriginRunID  int64
}

// PresentOriginMaxima computes the per-origin-node maximum origin run
// over the volume's present files, deduplicated to one coordinate per
// content. Content whose origin is NULL (or partially NULL — degraded
// the same way the conflict pre-stage treats partial provenance) maps
// to selfNodeID at its introduction run, mirroring
// ContentIntroductionRunID (the introduction MIN spans every
// observation of the content, any status). The reserved sync subtrees
// are excluded from the present set — they never travel to a
// destination, so they must not advance its evidence.
//
// A claim reaches up to an origin run, so where a sync from another machine has
// not finished `success` and brought content new to the volume, the claim of
// that content's origin ends before its run, until a later sync of the sender
// succeeds: other files of the run may still be missing.
//
// Handlers capture this snapshot before the transfer and feed it to
// AdvanceDestinationVectorTo, so a row committed between the snapshot and
// the advance is never claimed durable.
func (s *Store) PresentOriginMaxima(ctx context.Context, volumeID, selfNodeID int64) ([]OriginComponent, error) {
	return queryRows(ctx, s.db, `
		WITH unfinished AS (
			SELECT r.id FROM runs r
			LEFT JOIN peer_sync_state p ON p.volume_id = r.volume_id AND p.peer_node_id = r.peer_node_id
			WHERE r.volume_id = ? AND r.status IN ('running', 'partial', 'failed', 'aborted')
			  AND r.correlated_run_id > COALESCE(p.last_shared_run_id, 0)
		), open_origins AS MATERIALIZED (
			SELECT c.origin_node_id AS node, MIN(c.origin_run_id) AS run
			FROM (SELECT 1 FROM unfinished LIMIT 1) CROSS JOIN folders fo
			CROSS JOIN files f ON f.folder_id = fo.id JOIN contents c ON c.id = f.content_id
			WHERE fo.volume_id = ? AND f.first_seen_run_id IN (SELECT id FROM unfinished)
			  AND NOT EXISTS (SELECT 1 FROM files e JOIN folders eo ON eo.id = e.folder_id WHERE eo.volume_id = fo.volume_id
			                  AND e.content_id = f.content_id AND e.first_seen_run_id < f.first_seen_run_id)
			GROUP BY c.origin_node_id
		), present_contents AS (
			SELECT DISTINCT f.content_id, c.origin_node_id, c.origin_run_id
			FROM files f
			JOIN folders fo ON fo.id = f.folder_id
			JOIN contents c ON c.id = f.content_id
			WHERE fo.volume_id = ? AND f.status = 'present'
			  AND NOT EXISTS (SELECT 1 FROM open_origins o WHERE o.node = c.origin_node_id AND c.origin_run_id >= o.run)
			  AND `+reservedSubtreeFilter+`
		)
		SELECT
			CASE WHEN pc.origin_node_id IS NULL OR pc.origin_run_id IS NULL
			     THEN ? ELSE pc.origin_node_id END AS origin_node,
			MAX(CASE WHEN pc.origin_node_id IS NULL OR pc.origin_run_id IS NULL
			     THEN (SELECT MIN(f2.first_seen_run_id)
			           FROM files f2
			           JOIN folders fo2 ON fo2.id = f2.folder_id
			           WHERE fo2.volume_id = ? AND f2.content_id = pc.content_id)
			     ELSE pc.origin_run_id END) AS origin_run
		FROM present_contents pc
		GROUP BY origin_node
		ORDER BY origin_node
	`, scanOriginComponent, volumeID, volumeID, volumeID, selfNodeID, volumeID)
}

func scanOriginComponent(s rowScanner) (OriginComponent, error) {
	var c OriginComponent
	err := s.Scan(&c.OriginNodeID, &c.OriginRunID)
	return c, err
}

// CountsAsProof reports whether the component is one offload and status rely
// on: this node's own record, with the time it was verified, earned by what the
// target is now. A record from an upgraded index has no such time until this
// node's next push or verify pass writes it, and until then may be one a pull
// brought in.
func (c DestinationRunID) CountsAsProof(isDestination bool) bool {
	return !c.SourceNodeID.Valid && c.VerifiedAtNs.Valid && c.FitsTarget(isDestination)
}

// FitsTarget reports whether a target configured this way can have earned the
// component's method: a peer sync records peer-blake3, and a destination's
// pushes and verify passes record the others.
func (c DestinationRunID) FitsTarget(isDestination bool) bool {
	return (c.VerifyMethod == VerifyMethodPeer) != isDestination
}

// UpsertDestinationRunID advances one component of a destination's
// durability vector to originRunID, recording no verification method
// (the component reads as unverified to the offload gate until a typed
// advance re-stamps it). Callers invoke it only once the destination has
// verifiably landed every piece of content up to that origin run — a
// failed or partial push leaves the prior value in place.
//
// The component is meant to advance monotonically: the upsert statement
// itself only applies when originRunID is at or above the recorded value
// (or allowRewind is set — the opt-in for genuine recovery, mirroring
// UpsertPeerSyncState), so a racing writer cannot regress the vector. A
// refused rewind surfaces as a *DestinationRewindError (wrapping
// ErrWatermarkRewind).
//
// The upsert and an insert-only destination_run_ids_history row are
// written in one transaction so the append-only advance log can never
// diverge from the live vector.
//
// verify_method follows the component: a non-empty method always wins
// (an advance or a re-confirmation that upgrades the recorded method); an
// empty method clears it when the run strictly advances (a new,
// unverified coordinate) but preserves the existing method when the run
// is unchanged, so a methodless re-confirmation (e.g. a pull from a
// pre-v19 peer) never degrades a content-verified component to unknown.
func (s *Store) UpsertDestinationRunID(ctx context.Context, volumeID int64, destination string, originNodeID, originRunID int64, allowRewind bool) error {
	return s.upsertDestinationRunID(ctx, volumeID, destination, originNodeID, originRunID, "", sql.NullInt64{}, nil, allowRewind)
}

// UpsertDestinationRunIDVerified advances a component this node verified
// itself, recording verifyMethod and leaving source_node_id NULL (this
// node's own record). A durability pull goes through
// UpsertDestinationRunIDPulled, so the two classes stay apart.
func (s *Store) UpsertDestinationRunIDVerified(ctx context.Context, volumeID int64, destination string, originNodeID, originRunID int64, verifyMethod string, allowRewind bool) error {
	return s.upsertDestinationRunID(ctx, volumeID, destination, originNodeID, originRunID, verifyMethod, sql.NullInt64{}, nil, allowRewind)
}

// UpsertDestinationRunIDPulled records a peer-pulled advance: it carries
// the reported verify method and tags the component with sourceNodeID, the
// asserting peer. This is the only entry point that stamps a source; every
// other path leaves source_node_id NULL. A component this node recorded
// itself stays as it is, without an error.
//
// relayedVerifiedAtNs is the responder's own verified_at_ns for the
// component (zero when unknown). The pulled component's recorded
// verified_at_ns is bounded by it — capped at now for clock skew — so the
// puller's freshness is never greater than the evidence the responder
// actually holds: a destination gone dead behind a still-answering peer
// ages on the puller too, not only when the peer itself falls silent. A
// zero relay records NULL, which reads as never verified.
func (s *Store) UpsertDestinationRunIDPulled(ctx context.Context, volumeID int64, destination string, originNodeID, originRunID int64, verifyMethod string, sourceNodeID int64, relayedVerifiedAtNs int64, allowRewind bool) error {
	verifiedAt := sql.NullInt64{} // NULL: responder's verification time unknown
	if relayedVerifiedAtNs > 0 {
		verifiedAt = sql.NullInt64{Int64: min(NowNs(), relayedVerifiedAtNs), Valid: true}
	}
	return s.upsertDestinationRunID(ctx, volumeID, destination, originNodeID, originRunID, verifyMethod, sql.NullInt64{Int64: sourceNodeID, Valid: true}, &verifiedAt, allowRewind)
}

// upsertDestinationRunID is the shared advance. sourceNodeID carries
// provenance: an invalid (NULL) value is this node's own record, a valid one
// the peer a durability pull took it from. This node's own record outranks a
// pulled one:
//
//   - an own write carrying a method takes over, at any run, a record that does
//     not count as proof: a pulled one, one without a verification time, or one
//     from when the name was the other kind of target;
//   - a pull leaves an own record as it is, whatever run it reports.
//
// Between writes of one kind the run is monotonic unless allowRewind is set,
// and a methodless write leaves a pulled record pulled unless it advances it.
//
// updated_at_ns is set to now on every applied write. verified_at_ns —
// the offload gate's time-based freshness signal — takes this write's
// verified-at value (now for a locally-observed write; the responder's
// relayed instant capped at now for a pull, see UpsertDestinationRunIDPulled)
// only when the write carries a verify method or changes the run. A
// methodless re-confirmation at the recorded run preserves the prior
// verified_at_ns, so a stale component cannot be made to look freshly checked
// without a fresh write behind it.
func (s *Store) upsertDestinationRunID(ctx context.Context, volumeID int64, destination string, originNodeID, originRunID int64, verifyMethod string, sourceNodeID sql.NullInt64, verifiedAtOverride *sql.NullInt64, allowRewind bool) error {
	if destination == "" {
		return fmt.Errorf("UpsertDestinationRunID: destination must be non-empty")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin upsert destination_run_ids: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	atNs := NowNs()
	method := nullableString(verifyMethod)
	// verified_at_ns offered to the CASE below is this write's own instant
	// for a locally-observed advance (verifiedAtOverride nil). A durability
	// pull passes an override: the responder's relayed verification instant
	// capped at now, or NULL when the responder's own time is unknown, so a
	// pulled component is never fresher than the evidence behind it.
	verifiedAt := sql.NullInt64{Int64: atNs, Valid: true}
	if verifiedAtOverride != nil {
		verifiedAt = *verifiedAtOverride
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO destination_run_ids (volume_id, destination, origin_node_id, origin_run_id, updated_at_ns, verify_method, source_node_id, verified_at_ns)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(volume_id, destination, origin_node_id) DO UPDATE SET
			origin_run_id = excluded.origin_run_id,
			updated_at_ns = excluded.updated_at_ns,
			verify_method = CASE
				WHEN excluded.verify_method IS NOT NULL THEN excluded.verify_method
				WHEN excluded.origin_run_id > destination_run_ids.origin_run_id THEN NULL
				ELSE destination_run_ids.verify_method
			END,
			source_node_id = CASE
				WHEN excluded.verify_method IS NOT NULL THEN excluded.source_node_id
				WHEN excluded.origin_run_id > destination_run_ids.origin_run_id THEN excluded.source_node_id
				ELSE destination_run_ids.source_node_id
			END,
			verified_at_ns = CASE
				WHEN excluded.verify_method IS NOT NULL THEN excluded.verified_at_ns
				WHEN excluded.origin_run_id > destination_run_ids.origin_run_id THEN excluded.verified_at_ns
				ELSE destination_run_ids.verified_at_ns
			END
		WHERE (excluded.source_node_id IS NULL OR destination_run_ids.source_node_id IS NOT NULL)
		  AND (excluded.origin_run_id >= destination_run_ids.origin_run_id OR ?
		       OR (excluded.source_node_id IS NULL AND excluded.verify_method IS NOT NULL
		           AND (destination_run_ids.source_node_id IS NOT NULL OR destination_run_ids.verified_at_ns IS NULL
		                OR (destination_run_ids.verify_method = 'peer-blake3') <> (excluded.verify_method = 'peer-blake3'))))
	`, volumeID, destination, originNodeID, originRunID, atNs, method, sourceNodeID, verifiedAt, allowRewind)
	if err != nil {
		return fmt.Errorf("upsert destination_run_ids: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("upsert destination_run_ids rows: %w", err)
	}
	if n == 0 {
		return refusedAdvanceTx(ctx, tx, volumeID, destination, originNodeID, originRunID, sourceNodeID.Valid)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO destination_run_ids_history
			(volume_id, destination, origin_node_id, origin_run_id, at_ns, verify_method, source_node_id)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, volumeID, destination, originNodeID, originRunID, atNs, method, sourceNodeID); err != nil {
		return fmt.Errorf("append destination_run_ids_history: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit upsert destination_run_ids: %w", err)
	}
	return nil
}

// nullableString maps "" to a SQL NULL so an unset verify method stays
// NULL rather than an empty string the gate would have to special-case.
func nullableString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

// refusedAdvanceTx explains, inside tx, why the conditional upsert applied
// nothing: a pull onto this node's own record is no error, and a run below
// the recorded one is a *DestinationRewindError.
func refusedAdvanceTx(ctx context.Context, tx *sql.Tx, volumeID int64, destination string, originNodeID, attempted int64, pulled bool) error {
	var current int64
	var source sql.NullInt64
	err := tx.QueryRowContext(ctx,
		`SELECT origin_run_id, source_node_id FROM destination_run_ids
		 WHERE volume_id = ? AND destination = ? AND origin_node_id = ?`,
		volumeID, destination, originNodeID).Scan(&current, &source)
	if err != nil {
		return fmt.Errorf("read current destination run id: %w", err)
	}
	if pulled && !source.Valid {
		return nil
	}
	if attempted < current {
		return &DestinationRewindError{
			VolumeID:     volumeID,
			Destination:  destination,
			OriginNodeID: originNodeID,
			Current:      current,
			Attempted:    attempted,
		}
	}
	return fmt.Errorf("upsert destination_run_ids: conditional update applied no row for (%d, %q, %d)", volumeID, destination, originNodeID)
}

// ListDestinationRunIDHistory returns every advance recorded for the
// (volume, destination) pair across all origin nodes, oldest first
// (ascending id, which is insertion order). An empty slice means no
// recorded advances.
func (s *Store) ListDestinationRunIDHistory(ctx context.Context, volumeID int64, destination string) ([]DestinationRunIDHistory, error) {
	return queryRows(ctx, s.db, `
		SELECT id, volume_id, destination, origin_node_id, origin_run_id, at_ns, verify_method, source_node_id
		FROM destination_run_ids_history
		WHERE volume_id = ? AND destination = ?
		ORDER BY id
	`, scanDestinationRunIDHistory, volumeID, destination)
}

func scanDestinationRunIDHistory(s rowScanner) (DestinationRunIDHistory, error) {
	var h DestinationRunIDHistory
	var method sql.NullString
	err := s.Scan(&h.ID, &h.VolumeID, &h.Destination, &h.OriginNodeID, &h.OriginRunID, &h.AtNs, &method, &h.SourceNodeID)
	h.VerifyMethod = method.String
	return h, err
}
