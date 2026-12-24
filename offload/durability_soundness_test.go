package offload

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// landedChecksum is the checksum pair and verification stamp an upload
// record carries when the artifact was confirmed as it landed, or all NULL
// when it landed without one.
func landedChecksum(fingerprinted bool) (algo, checksum sql.NullString, verifiedAtNs sql.NullInt64) {
	if !fingerprinted {
		return
	}
	return sql.NullString{String: "sftp-sha256", Valid: true},
		sql.NullString{String: "deadbeef", Valid: true},
		sql.NullInt64{Int64: store.NowNs(), Valid: true}
}

// insertObject records the content as an object uploaded to the destination.
func insertObject(t *testing.T, s *store.Store, contentID, runID int64, dest string, fingerprinted bool) {
	t.Helper()
	o := store.RemoteObject{ContentID: contentID, Destination: dest, UploadedRunID: runID}
	o.ChecksumAlgo, o.Checksum, o.VerifiedAtNs = landedChecksum(fingerprinted)
	if err := s.InsertRemoteObject(context.Background(), o); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
}

// packOneContent records a single-member pack for the content plus its
// remote_packs row on the destination.
func packOneContent(t *testing.T, s *store.Store, contentID, runID int64, dest string, fingerprinted bool) {
	t.Helper()
	ctx := context.Background()
	key := make([]byte, 32)
	key[0] = byte(contentID)
	key[1] = 0x5a
	rp := store.RemotePack{Destination: dest, UploadedRunID: runID}
	rp.ChecksumAlgo, rp.Checksum, rp.VerifiedAtNs = landedChecksum(fingerprinted)
	if err := s.RecordPack(ctx, store.PackWrite{
		Pack:    store.Pack{PackKey: key, SizeBytes: 1, CreatedRunID: runID},
		Members: []store.PackMember{{ContentID: contentID, ByteOffset: 512, ByteLength: 1}},
	}, rp); err != nil {
		t.Fatalf("RecordPack: %v", err)
	}
}

// TestOffloadPackedMemberGatesViaPack is the packed analogue of
// TestOffloadPresenceSizeHeldOutUntilFingerprint: a small file has no
// remote_objects row, only a pack membership. With the pack's fingerprint
// pending the presence+size component does not gate; with the pack
// fingerprint-verified as it landed, the member gates through it
// (two-source presence).
func TestOffloadPackedMemberGatesViaPack(t *testing.T) {
	t.Run("pending pack refuses", func(t *testing.T) {
		s, root := seedPresenceSize(t, func(s *store.Store, contentID, runID int64) {
			packOneContent(t, s, contentID, runID, "offsite", false)
		})
		assertNotVerified(t, s, root)
	})
	t.Run("fingerprinted pack gates", func(t *testing.T) {
		s, root := seedPresenceSize(t, func(s *store.Store, contentID, runID int64) {
			packOneContent(t, s, contentID, runID, "offsite", true)
		})
		assertOffloaded(t, s, root)
	})
}

// seedPresenceSize indexes one file and leaves its volume the way a push
// that could not fingerprint everything would: a presence+size component
// and the freshness watermark satisfied. upload records how the content
// reached the destination.
func seedPresenceSize(t *testing.T, upload func(s *store.Store, contentID, runID int64)) (*store.Store, string) {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "tiny")
	s := setupStore(t)
	idx := indexVolume(t, s, root)
	v := testVolume(t, s)
	self := selfNode(t, s)
	if err := s.UpsertDestinationRunIDVerified(context.Background(), v.ID, "offsite", self.ID, idx.RunID, store.VerifyMethodPresenceSize, false); err != nil {
		t.Fatalf("UpsertDestinationRunIDVerified: %v", err)
	}
	recordPush(t, s, v.ID, "offsite")
	upload(s, rowAt(t, s, v.ID, "a.txt").ContentID, idx.RunID)
	return s, root
}

func assertNotVerified(t *testing.T, s *store.Store, root string) {
	t.Helper()
	rep, err := Offload(context.Background(), s, root, Options{Name: volName, Paths: []string{"."}, Require: []string{"offsite"}})
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	res := oneResult(t, rep, "a.txt", OutcomeNotDurable)
	oneFailure(t, res, "offsite", FailureNotVerified)
	mustExist(t, filepath.Join(root, "a.txt"))
}

func assertOffloaded(t *testing.T, s *store.Store, root string) {
	t.Helper()
	rep, err := Offload(context.Background(), s, root, Options{Name: volName, Paths: []string{"."}, Require: []string{"offsite"}})
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	oneResult(t, rep, "a.txt", OutcomeOffloaded)
	mustBeGone(t, filepath.Join(root, "a.txt"))
}

// seedVerifiedComponent records only the vector component (content-
// verified, blake3) for a target, without the freshness push run —
// isolating the freshness condition.
func seedVerifiedComponent(t *testing.T, s *store.Store, volumeID int64, target string, nodeID, run int64) {
	t.Helper()
	if err := s.UpsertDestinationRunIDVerified(context.Background(), volumeID, target, nodeID, run, store.VerifyMethodPeer, false); err != nil {
		t.Fatalf("UpsertDestinationRunIDVerified(%s): %v", target, err)
	}
}

// TestOffloadFreshnessRefusesReacquiredFile is the headline #115 fix: a
// path deleted and re-acquired after the last whole-volume push is held
// on disk — the origin vector covers its content, but the freshness
// watermark (last successful push in local run space) is behind the run
// in which the path became present again. A fresh push then clears it.
func TestOffloadFreshnessRefusesReacquiredFile(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	s := setupStore(t)
	ctx := context.Background()
	idx := indexVolume(t, s, root)
	v := testVolume(t, s)
	self := selfNode(t, s)

	// A full verified push at index time: vector covers the content and
	// the freshness watermark sits at this push.
	seedVector(t, s, v.ID, "t1", self.ID, idx.RunID)

	// The user deletes the file on disk, an index run flips it missing,
	// then the file is restored and re-indexed — reviving the row with a
	// fresh status_changed_run_id past the last push. The origin vector
	// is unchanged (same content, same origin run), so only the freshness
	// condition can catch this.
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	indexVolume(t, s, root) // flips a.txt -> missing
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	reacquired := indexVolume(t, s, root) // revives a.txt -> present

	row := rowAt(t, s, v.ID, "a.txt")
	if !row.StatusChangedRunID.Valid || row.StatusChangedRunID.Int64 != reacquired.RunID {
		t.Fatalf("status_changed_run_id = %v, want revive run %d", row.StatusChangedRunID, reacquired.RunID)
	}

	rep, err := Offload(ctx, s, root, Options{
		Name: volName, Paths: []string{"."}, Require: []string{"t1"},
	})
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	res := oneResult(t, rep, "a.txt", OutcomeNotDurable)
	f := oneFailure(t, res, "t1", FailureNotPushed)
	if !strings.Contains(f.Detail, "below the became-present run") {
		t.Fatalf("detail = %q, want the local-push freshness coordinates", f.Detail)
	}
	mustExist(t, filepath.Join(root, "a.txt"))

	// A fresh whole-volume push now covers the re-acquired path.
	recordPush(t, s, v.ID, "t1")
	rep, err = Offload(ctx, s, root, Options{
		Name: volName, Paths: []string{"."}, Require: []string{"t1"},
	})
	if err != nil {
		t.Fatalf("Offload after fresh push: %v", err)
	}
	oneResult(t, rep, "a.txt", OutcomeOffloaded)
	mustBeGone(t, filepath.Join(root, "a.txt"))
}

// TestOffloadFreshnessRefusesUnpushedTarget: a target with a covering
// vector component but neither a local whole-volume push nor pulled
// push-freshness evidence never gates. With no local push the target is
// treated as relayed, and with no freshness evidence the relayed branch
// refuses — the safe direction. This also covers the #103 over-advance
// windows: a row indexed mid-push leaves a target whose freshness can't
// reach it.
func TestOffloadFreshnessRefusesUnpushedTarget(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	s := setupStore(t)
	idx := indexVolume(t, s, root)
	v := testVolume(t, s)
	self := selfNode(t, s)

	// Vector covers the content (e.g. a stale advance slipped through),
	// but no push run and no freshness evidence exist.
	seedVerifiedComponent(t, s, v.ID, "t1", self.ID, idx.RunID)

	rep, err := Offload(context.Background(), s, root, Options{
		Name: volName, Paths: []string{"."}, Require: []string{"t1"},
	})
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	res := oneResult(t, rep, "a.txt", OutcomeNotDurable)
	f := oneFailure(t, res, "t1", FailureNotPushed)
	if !strings.Contains(f.Detail, "no push-freshness coordinate") {
		t.Fatalf("detail = %q, want a no-freshness-evidence refusal", f.Detail)
	}
	mustExist(t, filepath.Join(root, "a.txt"))
}

// seedRelayedFreshness records pulled origin-space push-freshness for a
// relayed target (one the local node never pushes to): the coordinate the
// peer durability pull merges from the pushing node's most recent
// whole-volume push.
func seedRelayedFreshness(t *testing.T, s *store.Store, volumeID int64, target string, nodeID, run int64) {
	t.Helper()
	if err := s.MergeDestinationPushFreshness(context.Background(), volumeID, target, nodeID, run); err != nil {
		t.Fatalf("MergeDestinationPushFreshness(%s): %v", target, err)
	}
}

// TestOffloadPeerRelayedTargetGatesOnPulledFreshness is the anti-wedge
// proof. A peer-relayed target — named in offload_requires but never
// pushed to by this node, so its local whole-volume push watermark is
// always 0 — must NOT wedge into a permanent no-op. It offloads when the
// pulled origin-space push-freshness covers the content's origin run, and
// refuses when the freshness is below it or absent. Without the pulled
// freshness coordinate every file on the offsite tier would fail
// freshness forever — exactly the workflow the feature exists for.
func TestOffloadPeerRelayedTargetGatesOnPulledFreshness(t *testing.T) {
	const target = "remote-archive"

	t.Run("passes when freshness covers origin", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "a.txt"), "alpha")
		s := setupStore(t)
		idx := indexVolume(t, s, root)
		v := testVolume(t, s)
		self := selfNode(t, s)

		// Pulled vector + pulled freshness both cover the content's origin
		// run; there is no local push to this target (watermark 0).
		seedVerifiedComponent(t, s, v.ID, target, self.ID, idx.RunID)
		seedRelayedFreshness(t, s, v.ID, target, self.ID, idx.RunID)

		rep, err := Offload(context.Background(), s, root, Options{
			Name: volName, Paths: []string{"."}, Require: []string{target},
		})
		if err != nil {
			t.Fatalf("Offload: %v", err)
		}
		oneResult(t, rep, "a.txt", OutcomeOffloaded)
		mustBeGone(t, filepath.Join(root, "a.txt"))
	})

	t.Run("refuses when freshness is below origin", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "a.txt"), "alpha")
		s := setupStore(t)
		idx := indexVolume(t, s, root)
		v := testVolume(t, s)
		self := selfNode(t, s)

		seedVerifiedComponent(t, s, v.ID, target, self.ID, idx.RunID)
		// Freshness predates the content's origin run: the pushing node's
		// latest whole-volume push did not cover it.
		seedRelayedFreshness(t, s, v.ID, target, self.ID, idx.RunID-1)

		rep, err := Offload(context.Background(), s, root, Options{
			Name: volName, Paths: []string{"."}, Require: []string{target},
		})
		if err != nil {
			t.Fatalf("Offload: %v", err)
		}
		res := oneResult(t, rep, "a.txt", OutcomeNotDurable)
		f := oneFailure(t, res, target, FailureNotPushed)
		if !strings.Contains(f.Detail, "reported push freshness covers origin") {
			t.Fatalf("detail = %q, want a stale-freshness refusal", f.Detail)
		}
		mustExist(t, filepath.Join(root, "a.txt"))
	})

	t.Run("refuses when no freshness evidence", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "a.txt"), "alpha")
		s := setupStore(t)
		idx := indexVolume(t, s, root)
		v := testVolume(t, s)
		self := selfNode(t, s)

		// Vector covers the content but no freshness was ever pulled.
		seedVerifiedComponent(t, s, v.ID, target, self.ID, idx.RunID)

		rep, err := Offload(context.Background(), s, root, Options{
			Name: volName, Paths: []string{"."}, Require: []string{target},
		})
		if err != nil {
			t.Fatalf("Offload: %v", err)
		}
		res := oneResult(t, rep, "a.txt", OutcomeNotDurable)
		f := oneFailure(t, res, target, FailureNotPushed)
		if !strings.Contains(f.Detail, "no push-freshness coordinate") {
			t.Fatalf("detail = %q, want a no-freshness-evidence refusal", f.Detail)
		}
		mustExist(t, filepath.Join(root, "a.txt"))
	})
}

// TestOffloadLocalPushTargetIgnoresRelayedFreshness: a target this node
// pushes to directly still gates on the local-run-space watermark, not on
// pulled push-freshness. A local push watermark behind the path's
// became-present run refuses even when relayed freshness would cover it —
// the local determination wins for a locally-pushed target.
func TestOffloadLocalPushTargetIgnoresRelayedFreshness(t *testing.T) {
	const target = "t1"
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	s := setupStore(t)
	idx := indexVolume(t, s, root)
	v := testVolume(t, s)
	self := selfNode(t, s)

	seedVerifiedComponent(t, s, v.ID, target, self.ID, idx.RunID)
	// Relayed freshness would cover the origin, but this node pushes to
	// the target directly, so the gate uses the local watermark instead.
	seedRelayedFreshness(t, s, v.ID, target, self.ID, idx.RunID)

	// A local push exists but it predates the re-acquisition of the path.
	recordPush(t, s, v.ID, target)
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	indexVolume(t, s, root)
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	indexVolume(t, s, root) // re-acquire past the local push

	rep, err := Offload(context.Background(), s, root, Options{
		Name: volName, Paths: []string{"."}, Require: []string{target},
	})
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	res := oneResult(t, rep, "a.txt", OutcomeNotDurable)
	f := oneFailure(t, res, "t1", FailureNotPushed)
	if !strings.Contains(f.Detail, "last whole-volume push run") {
		t.Fatalf("detail = %q, want a local-push freshness refusal", f.Detail)
	}
	mustExist(t, filepath.Join(root, "a.txt"))
}

// TestOffloadPresenceSizeHeldOutUntilFingerprint is the #109 fix: a
// component advanced with the presence+size method does not gate on its
// own; a fingerprint recorded as the object landed (remote_objects.checksum
// + verified_at_ns) is what makes it gate.
func TestOffloadPresenceSizeHeldOutUntilFingerprint(t *testing.T) {
	t.Run("pending object refuses", func(t *testing.T) {
		s, root := seedPresenceSize(t, func(s *store.Store, contentID, runID int64) {
			insertObject(t, s, contentID, runID, "offsite", false)
		})
		assertNotVerified(t, s, root)
	})
	t.Run("fingerprinted object gates", func(t *testing.T) {
		s, root := seedPresenceSize(t, func(s *store.Store, contentID, runID int64) {
			insertObject(t, s, contentID, runID, "offsite", true)
		})
		assertOffloaded(t, s, root)
	})
}

// TestOffloadPresenceSizeUnverifiedFingerprintHeldOut: a row with a
// checksum but a NULL verified_at_ns (constructed directly here — a
// landing writes both together, so this state only arises from an older row
// or a partial write) is not enough. The gate fails closed on a missing
// verification stamp regardless of how the row got there.
func TestOffloadPresenceSizeUnverifiedFingerprintHeldOut(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	s := setupStore(t)
	ctx := context.Background()
	idx := indexVolume(t, s, root)
	v := testVolume(t, s)
	self := selfNode(t, s)

	if err := s.UpsertDestinationRunIDVerified(ctx, v.ID, "offsite", self.ID, idx.RunID, store.VerifyMethodPresenceSize, false); err != nil {
		t.Fatalf("UpsertDestinationRunIDVerified: %v", err)
	}
	recordPush(t, s, v.ID, "offsite")
	row := rowAt(t, s, v.ID, "a.txt")
	// Recorded checksum but verified_at_ns left NULL.
	if err := s.InsertRemoteObject(ctx, store.RemoteObject{
		ContentID:     row.ContentID,
		Destination:   "offsite",
		UploadedRunID: idx.RunID,
		ChecksumAlgo:  sql.NullString{String: "sftp-sha256", Valid: true},
		Checksum:      sql.NullString{String: "deadbeef", Valid: true},
	}); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}

	rep, err := Offload(ctx, s, root, Options{
		Name: volName, Paths: []string{"."}, Require: []string{"offsite"},
	})
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	oneResult(t, rep, "a.txt", OutcomeNotDurable)
	mustExist(t, filepath.Join(root, "a.txt"))
}

// TestOffloadGateNamesPeerProvenance: a stale component a durability pull
// asserted names the asserting peer in the gate's refusal — the audit
// trail answers "which evidence (and from which peer) gated this offload"
// (the residual of #104). A locally-verified component reads "locally
// verified" instead.
func TestOffloadGateNamesPeerProvenance(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	s := setupStore(t)
	ctx := context.Background()
	idx := indexVolume(t, s, root)
	v := testVolume(t, s)
	self := selfNode(t, s)

	peer, err := s.GetOrCreateOriginNode(ctx, "nas")
	if err != nil {
		t.Fatalf("GetOrCreateOriginNode(nas): %v", err)
	}
	if err := s.UpsertDestinationRunIDPulled(ctx, v.ID, "t1", self.ID, idx.RunID-1, store.VerifyMethodKopia, peer.ID, store.NowNs(), false); err != nil {
		t.Fatalf("UpsertDestinationRunIDPulled: %v", err)
	}
	recordPush(t, s, v.ID, "t1")

	rep, err := Offload(ctx, s, root, Options{
		Name: volName, Paths: []string{"."}, Require: []string{"t1"},
	})
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	res := oneResult(t, rep, "a.txt", OutcomeNotDurable)
	f := oneFailure(t, res, "t1", FailureEvidenceBehind)
	if !strings.Contains(f.Detail, "asserted by peer nas") {
		t.Fatalf("detail = %q, want the behind refusal naming the asserting peer nas", f.Detail)
	}
	mustExist(t, filepath.Join(root, "a.txt"))
}

// TestOffloadPeerComponentGates: a peer-blake3 component gates on its own (no
// fingerprint needed) once the vector and freshness conditions hold.
func TestOffloadPeerComponentGates(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	s := setupStore(t)
	idx := indexVolume(t, s, root)
	v := testVolume(t, s)
	seedVector(t, s, v.ID, "t1", selfNode(t, s).ID, idx.RunID)

	rep, err := Offload(context.Background(), s, root, Options{
		Name: volName, Paths: []string{"."}, Require: []string{"t1"},
	})
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	oneResult(t, rep, "a.txt", OutcomeOffloaded)
	mustBeGone(t, filepath.Join(root, "a.txt"))
}

// TestOffloadKopiaComponentKeepsFile: a kopia-verify component an index
// already holds frees nothing, whether this node recorded it for a name that
// is now a packed destination or a peer relayed it for a name outside the
// config, and with no capability reported by anyone.
func TestOffloadKopiaComponentKeepsFile(t *testing.T) {
	ctx := context.Background()
	cases := map[string]struct {
		dests map[string]*config.Destination
		seed  func(t *testing.T, s *store.Store, volumeID, nodeID, run int64)
	}{
		"recorded here": {
			dests: map[string]*config.Destination{"t1": {Type: "local", Layout: config.LayoutPacked}},
			seed: func(t *testing.T, s *store.Store, volumeID, nodeID, run int64) {
				if err := s.UpsertDestinationRunIDVerified(ctx, volumeID, "t1", nodeID, run, store.VerifyMethodKopia, false); err != nil {
					t.Fatalf("UpsertDestinationRunIDVerified: %v", err)
				}
				recordPush(t, s, volumeID, "t1")
			},
		},
		"relayed by a peer": {
			seed: func(t *testing.T, s *store.Store, volumeID, nodeID, run int64) {
				peer, err := s.GetOrCreateOriginNode(ctx, "nas")
				if err != nil {
					t.Fatalf("GetOrCreateOriginNode: %v", err)
				}
				if err := s.UpsertDestinationRunIDPulled(ctx, volumeID, "t1", nodeID, run, store.VerifyMethodKopia, peer.ID, store.NowNs(), false); err != nil {
					t.Fatalf("UpsertDestinationRunIDPulled: %v", err)
				}
				if err := s.MergeDestinationPushFreshness(ctx, volumeID, "t1", nodeID, run); err != nil {
					t.Fatalf("MergeDestinationPushFreshness: %v", err)
				}
			},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "a.txt"), "alpha")
			s := setupStore(t)
			idx := indexVolume(t, s, root)
			c.seed(t, s, testVolume(t, s).ID, selfNode(t, s).ID, idx.RunID)

			rep, err := Offload(ctx, s, root, Options{
				Name: volName, Paths: []string{"."}, Require: []string{"t1"}, RequireDests: c.dests,
			})
			if err != nil {
				t.Fatalf("Offload: %v", err)
			}
			oneFailure(t, oneResult(t, rep, "a.txt", OutcomeNotDurable), "t1", FailureNotVerified)
			mustExist(t, filepath.Join(root, "a.txt"))
		})
	}
}

// TestOffloadOldEvidenceRefused: a checksum or size+mtime component, as older
// versions recorded it, does not gate even when it covers the file, is fresh
// and locally recorded — neither compared the index's BLAKE3 (#211).
func TestOffloadOldEvidenceRefused(t *testing.T) {
	for _, method := range []string{store.VerifyMethodChecksum, store.VerifyMethodSizeMtime} {
		t.Run(method, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "a.txt"), "alpha")
			s := setupStore(t)
			ctx := context.Background()
			idx := indexVolume(t, s, root)
			v := testVolume(t, s)
			self := selfNode(t, s)

			if err := s.UpsertDestinationRunIDVerified(ctx, v.ID, "usb", self.ID, idx.RunID, method, false); err != nil {
				t.Fatalf("UpsertDestinationRunIDVerified: %v", err)
			}
			recordPush(t, s, v.ID, "usb")

			rep, err := Offload(ctx, s, root, Options{Name: volName, Paths: []string{"."}, Require: []string{"usb"}})
			if err != nil {
				t.Fatalf("Offload: %v", err)
			}
			res := oneResult(t, rep, "a.txt", OutcomeNotDurable)
			oneFailure(t, res, "usb", FailureNotVerified)
			mustExist(t, filepath.Join(root, "a.txt"))
		})
	}
}

// TestOffloadDurableFileStillPasses is the anti-wedge guard: a file with
// a fresh whole-volume push, a content-verified method, and a vector
// that covers its origin still offloads — the stricter gate refuses more
// only where durability is actually in question.
func TestOffloadDurableFileStillPasses(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	writeFile(t, filepath.Join(root, "sub", "b.txt"), "bravo")
	s := setupStore(t)
	ctx := context.Background()
	idx := indexVolume(t, s, root)
	v := testVolume(t, s)
	self := selfNode(t, s)
	seedVector(t, s, v.ID, "t1", self.ID, idx.RunID)
	seedVector(t, s, v.ID, "t2", self.ID, idx.RunID)

	rep, err := Offload(ctx, s, root, Options{
		Name: volName, Paths: []string{"."}, Require: []string{"t1", "t2"},
	})
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	if rep.Offloaded != 2 || rep.NotDurable != 0 {
		t.Fatalf("report = %+v, want 2 offloaded 0 not-durable", rep)
	}
	oneResult(t, rep, "a.txt", OutcomeOffloaded)
	oneResult(t, rep, "sub/b.txt", OutcomeOffloaded)
}

// TestOffloadFingerprintVerifiedRelayedGates is the crown-jewel relayed
// path (issue #155): a peer-asserted fingerprint-verified component gates.
// It exists only because the responder relayed a positive verify cadence
// (the pull bakes it to presence+size otherwise), so the puller — which
// holds no local fingerprint of the object — may treat the relayed
// evidence as content-verified.
func TestOffloadFingerprintVerifiedRelayedGates(t *testing.T) {
	const target = "s3archive"
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	s := setupStore(t)
	ctx := context.Background()
	idx := indexVolume(t, s, root)
	v := testVolume(t, s)
	self := selfNode(t, s)

	peer, err := s.GetOrCreateOriginNode(ctx, "nas")
	if err != nil {
		t.Fatalf("GetOrCreateOriginNode: %v", err)
	}
	if err := s.UpsertDestinationRunIDPulled(ctx, v.ID, target, self.ID, idx.RunID, store.VerifyMethodFingerprint, peer.ID, store.NowNs(), false); err != nil {
		t.Fatalf("UpsertDestinationRunIDPulled: %v", err)
	}
	seedRelayedFreshness(t, s, v.ID, target, self.ID, idx.RunID)

	rep, err := Offload(ctx, s, root, Options{Name: volName, Paths: []string{"."}, Require: []string{target}})
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	oneResult(t, rep, "a.txt", OutcomeOffloaded)
	mustBeGone(t, filepath.Join(root, "a.txt"))
}

// TestOffloadFingerprintVerifiedRelayedBakedDownRefused is the fail-closed
// direction: when the responder relays no verify cadence the pull stores
// the component as presence+size (see relayedMethod), and the puller has no
// local fingerprint to back it — so the gate refuses (issue #155).
func TestOffloadFingerprintVerifiedRelayedBakedDownRefused(t *testing.T) {
	const target = "s3archive"
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	s := setupStore(t)
	ctx := context.Background()
	idx := indexVolume(t, s, root)
	v := testVolume(t, s)
	self := selfNode(t, s)

	peer, err := s.GetOrCreateOriginNode(ctx, "nas")
	if err != nil {
		t.Fatalf("GetOrCreateOriginNode: %v", err)
	}
	if err := s.UpsertDestinationRunIDPulled(ctx, v.ID, target, self.ID, idx.RunID, store.VerifyMethodPresenceSize, peer.ID, store.NowNs(), false); err != nil {
		t.Fatalf("UpsertDestinationRunIDPulled: %v", err)
	}
	seedRelayedFreshness(t, s, v.ID, target, self.ID, idx.RunID)

	rep, err := Offload(ctx, s, root, Options{Name: volName, Paths: []string{"."}, Require: []string{target}})
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	res := oneResult(t, rep, "a.txt", OutcomeNotDurable)
	oneFailure(t, res, target, FailureNotVerified)
	mustExist(t, filepath.Join(root, "a.txt"))
}

// TestOffloadFingerprintVerifiedLocalNeedsItsOwnFingerprint: a component
// this node advanced as fingerprint-verified gates a file only while a
// verified fingerprint backs that file's own content on the target.
func TestOffloadFingerprintVerifiedLocalNeedsItsOwnFingerprint(t *testing.T) {
	const target = "arch"
	seed := func(t *testing.T) (*store.Store, string, store.FileRow, int64) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "a.txt"), "alpha")
		s := setupStore(t)
		ctx := context.Background()
		idx := indexVolume(t, s, root)
		v := testVolume(t, s)
		self := selfNode(t, s)
		if err := s.UpsertDestinationRunIDVerified(ctx, v.ID, target, self.ID, idx.RunID, store.VerifyMethodFingerprint, false); err != nil {
			t.Fatalf("UpsertDestinationRunIDVerified: %v", err)
		}
		pushRun := recordPush(t, s, v.ID, target)
		return s, root, rowAt(t, s, v.ID, "a.txt"), pushRun
	}

	t.Run("no fingerprint refuses", func(t *testing.T) {
		s, root, _, _ := seed(t)
		rep, err := Offload(context.Background(), s, root, Options{
			Name: volName, Paths: []string{"."}, Require: []string{target},
		})
		if err != nil {
			t.Fatalf("Offload: %v", err)
		}
		res := oneResult(t, rep, "a.txt", OutcomeNotDurable)
		oneFailure(t, res, target, FailureNotVerified)
		mustExist(t, filepath.Join(root, "a.txt"))
	})

	t.Run("its own fingerprint passes", func(t *testing.T) {
		s, root, row, pushRun := seed(t)
		ctx := context.Background()
		insertObject(t, s, row.ContentID, pushRun, target, true)
		rep, err := Offload(ctx, s, root, Options{
			Name: volName, Paths: []string{"."}, Require: []string{target},
		})
		if err != nil {
			t.Fatalf("Offload: %v", err)
		}
		oneResult(t, rep, "a.txt", OutcomeOffloaded)
		mustBeGone(t, filepath.Join(root, "a.txt"))
	})
}
