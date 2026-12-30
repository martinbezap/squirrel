package agent

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/zeebo/blake3"
)

// blakeHex returns the lowercase hex BLAKE3 digest of b, matching the
// wire encoding /plan entries carry.
func blakeHex(b []byte) string {
	sum := blake3.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// preStageFixture is a minimal receiver: an on-disk volume plus a store
// with that volume's row, ready to drive planSession against. Tests
// seed the index and the volume tree, then call plan with one initiator
// entry per path.
type preStageFixture struct {
	srv      *Server
	router   *peerSyncRouter
	store    *store.Store
	vol      *config.Volume
	volID    int64
	peerID   int64
	peerRun  int64
	localRun int64
	recvRun  int64
}

// newPreStageFixture builds the fixture: a fresh volume directory, a
// migrated store carrying its volume row, a peer node, a finished peer-sync run
// and a finished index run.
func newPreStageFixture(t *testing.T) *preStageFixture {
	t.Helper()
	ctx := context.Background()
	volRoot := t.TempDir()
	vol := &config.Volume{Name: "pics", Path: volRoot}
	srv := newTestServer(t, Config{Live: config.NewLive(&config.Config{Volumes: map[string]*config.Volume{vol.Name: vol}})})

	v, err := srv.store.CreateVolume(ctx, vol.Name, vol.Path)
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	peer, err := srv.store.CreateNode(ctx, "peerA", "peer://peerA")
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	const correlated = int64(5)
	peerRun, err := srv.store.BeginPeerSyncRun(ctx, v.ID, peer.ID, correlated, "peerA")
	if err != nil {
		t.Fatalf("BeginPeerSyncRun: %v", err)
	}
	if err := srv.store.FinishRun(ctx, peerRun, store.RunStatusSuccess, "", 0); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	if err := srv.store.UpsertPeerSyncState(ctx, v.ID, peer.ID, correlated); err != nil {
		t.Fatalf("UpsertPeerSyncState: %v", err)
	}
	localRun, err := srv.store.BeginIndexRun(ctx, v.ID, false)
	if err != nil {
		t.Fatalf("BeginIndexRun: %v", err)
	}
	if err := srv.store.FinishRun(ctx, localRun, store.RunStatusSuccess, "", 0); err != nil {
		t.Fatalf("FinishRun local: %v", err)
	}
	recvRun, err := srv.store.BeginPeerSyncRun(ctx, v.ID, peer.ID, correlated+1, "peerA")
	if err != nil {
		t.Fatalf("BeginPeerSyncRun (receiver): %v", err)
	}
	return &preStageFixture{
		srv:      srv,
		router:   srv.router,
		store:    srv.store,
		vol:      vol,
		volID:    v.ID,
		peerID:   peer.ID,
		peerRun:  peerRun,
		localRun: localRun,
		recvRun:  recvRun,
	}
}

// seedIndexedFile writes content to path on disk and records a present
// index row for it attributed to the fixture's peer. It returns the recorded
// digest.
func (f *preStageFixture) seedIndexedFile(t *testing.T, ctx context.Context, path string, content []byte) []byte {
	t.Helper()
	abs := filepath.Join(f.vol.Path, path)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(abs, content, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	sum := blake3.Sum256(content)
	digest := sum[:]
	row := store.FileRow{
		VolumeID:       f.volID,
		Path:           path,
		Blake3:         digest,
		SizeBytes:      int64(len(content)),
		MtimeNs:        store.NowNs(),
		Status:         store.StatusPresent,
		FirstSeenRunID: f.peerRun,
		LastSeenRunID:  f.peerRun,
		IndexedAtNs:    store.NowNs(),
	}
	prov := &store.Provenance{NodeID: f.peerID, RunID: f.peerRun}
	if err := f.store.Upsert(ctx, row, prov); err != nil {
		t.Fatalf("Upsert %s: %v", path, err)
	}
	return digest
}

// seedLocalWrite is seedIndexedFile for a file which an index run of this machine
// found.
func (f *preStageFixture) seedLocalWrite(t *testing.T, ctx context.Context, path string, content []byte) {
	t.Helper()
	writeTree(t, f.vol.Path, path, string(content))
	if err := f.store.Upsert(ctx, store.FileRow{
		VolumeID: f.volID, Path: path, Blake3: blakeSum(content), SizeBytes: int64(len(content)),
		MtimeNs: store.NowNs(), Status: store.StatusPresent,
		FirstSeenRunID: f.localRun, LastSeenRunID: f.localRun, IndexedAtNs: store.NowNs(),
	}, nil); err != nil {
		t.Fatalf("Upsert %s: %v", path, err)
	}
}

// freshSession is a session of the peer's next sync.
func (f *preStageFixture) freshSession(t *testing.T) *peerSession {
	t.Helper()
	run, err := f.store.BeginPeerSyncRun(context.Background(), f.volID, f.peerID, 7, "peerA")
	if err != nil {
		t.Fatalf("BeginPeerSyncRun: %v", err)
	}
	sess := f.newSession()
	sess.receiverRunID = run
	return sess
}

// newSession returns a peerSession wired to the fixture's peer and the
// receiver run id, ready to hand to planSession.
func (f *preStageFixture) newSession() *peerSession {
	return &peerSession{
		receiverRunID:     f.recvRun,
		volume:            f.vol,
		volumeID:          f.volID,
		peerNodeID:        f.peerID,
		initiatorNodeName: "peerA",
		correlatedRunID:   6,
		dispositions:      make(map[string]*sessionEntry),
	}
}

// upload brings content to path in sess, as PUT /v1/sync/content does.
func (f *preStageFixture) upload(t *testing.T, sess *peerSession, path string, content []byte) {
	t.Helper()
	err := f.router.materializeContent(context.Background(), sess, blakeSum(content), []string{path}, int64(len(content)), bytes.NewReader(content))
	if err != nil {
		t.Fatalf("upload %s: %v", path, err)
	}
}

// TestCloseRecordsVerbatimOrigin: a /plan entry declaring a forwarded
// origin lands on the contents row exactly as declared — the origin
// node name is resolved (created) locally and the origin-space run id
// is stored untranslated. The receiver has never peered with "delta";
// only the forwarding initiator has.
func TestCloseRecordsVerbatimOrigin(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)

	content := []byte("forwarded bytes")
	sess := f.newSession()
	if _, err := f.router.planSession(ctx, sess, []syncproto.IndexEntry{
		{Path: "fwd.txt", Blake3Hex: blakeHex(content), SizeBytes: int64(len(content)),
			OriginNode: "delta", OriginRun: 5},
	}, false); err != nil {
		t.Fatalf("planSession: %v", err)
	}
	f.upload(t, sess, "fwd.txt", content)
	if _, err := f.router.closeSession(ctx, sess, store.RunStatusSuccess, nil); err != nil {
		t.Fatalf("closeSession: %v", err)
	}

	row, err := f.store.GetByPath(ctx, f.volID, "fwd.txt")
	if err != nil {
		t.Fatalf("GetByPath fwd.txt: %v", err)
	}
	delta, err := f.store.GetNodeByName(ctx, "delta")
	if err != nil {
		t.Fatalf("origin node row for delta was not created: %v", err)
	}
	if !row.OriginNodeID.Valid || row.OriginNodeID.Int64 != delta.ID {
		t.Fatalf("OriginNodeID = %+v, want delta's row %d (verbatim, not the initiator %d)",
			row.OriginNodeID, delta.ID, f.peerID)
	}
	if !row.OriginRunID.Valid || row.OriginRunID.Int64 != 5 {
		t.Fatalf("OriginRunID = %+v, want 5 (origin run space, untranslated)", row.OriginRunID)
	}
}

// TestCloseFallbackAttributesToInitiator: an entry without the origin
// pair (a pre-origin-exchange initiator) is attributed to the
// initiator itself at its declared sync run — the initiator-run-space
// coordinate the session already carries.
func TestCloseFallbackAttributesToInitiator(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)

	content := []byte("legacy entry without origin")
	sess := f.newSession()
	if _, err := f.router.planSession(ctx, sess, []syncproto.IndexEntry{
		{Path: "old.txt", Blake3Hex: blakeHex(content), SizeBytes: int64(len(content))},
	}, false); err != nil {
		t.Fatalf("planSession: %v", err)
	}
	f.upload(t, sess, "old.txt", content)
	if _, err := f.router.closeSession(ctx, sess, store.RunStatusSuccess, nil); err != nil {
		t.Fatalf("closeSession: %v", err)
	}

	row, err := f.store.GetByPath(ctx, f.volID, "old.txt")
	if err != nil {
		t.Fatalf("GetByPath old.txt: %v", err)
	}
	if !row.OriginNodeID.Valid || row.OriginNodeID.Int64 != f.peerID {
		t.Fatalf("OriginNodeID = %+v, want the initiator %d", row.OriginNodeID, f.peerID)
	}
	if !row.OriginRunID.Valid || row.OriginRunID.Int64 != sess.correlatedRunID {
		t.Fatalf("OriginRunID = %+v, want the initiator's sync run %d", row.OriginRunID, sess.correlatedRunID)
	}
}

// TestPlanRejectsMalformedOrigin: half-declared or invalid origins are
// refused at /plan, before any bytes move or rows commit.
func TestPlanRejectsMalformedOrigin(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	content := []byte("x")

	cases := []struct {
		name  string
		entry syncproto.IndexEntry
	}{
		{"node without run", syncproto.IndexEntry{
			Path: "a.txt", Blake3Hex: blakeHex(content), OriginNode: "delta"}},
		{"run without node", syncproto.IndexEntry{
			Path: "a.txt", Blake3Hex: blakeHex(content), OriginRun: 9}},
		{"negative run", syncproto.IndexEntry{
			Path: "a.txt", Blake3Hex: blakeHex(content), OriginNode: "delta", OriginRun: -1}},
		{"invalid name", syncproto.IndexEntry{
			Path: "a.txt", Blake3Hex: blakeHex(content), OriginNode: "../up", OriginRun: 9}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sess := f.newSession()
			if _, err := f.router.planSession(ctx, sess, []syncproto.IndexEntry{c.entry}, false); err == nil {
				t.Fatalf("planSession accepted %+v, want error", c.entry)
			}
		})
	}
}

// TestPlanRejectsSelfAttributedOrigin (#105): a peer is never
// authoritative about the receiver's own introductions, so an origin
// naming the receiver's self node is refused at /plan — whether it
// carries a plausible run id (a peer must re-introduce locally with a
// NULL origin) or an absurd one above the receiver's latest allocated
// run id (the durability-vector poisoning attack). A legitimate
// forwarded third-party origin under the same plan still commits.
func TestPlanRejectsSelfAttributedOrigin(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	self, err := f.store.GetSelfNode(ctx)
	if err != nil {
		t.Fatalf("GetSelfNode: %v", err)
	}
	content := []byte("incoming bytes")

	t.Run("self name with plausible run refused", func(t *testing.T) {
		sess := f.newSession()
		_, err := f.router.planSession(ctx, sess, []syncproto.IndexEntry{
			{Path: "a.txt", Blake3Hex: blakeHex(content), SizeBytes: int64(len(content)),
				OriginNode: self.Name, OriginRun: 1},
		}, false)
		if err == nil {
			t.Fatalf("planSession accepted a self-attributed origin, want refusal")
		}
	})

	t.Run("self name with absurd run refused", func(t *testing.T) {
		sess := f.newSession()
		_, err := f.router.planSession(ctx, sess, []syncproto.IndexEntry{
			{Path: "a.txt", Blake3Hex: blakeHex(content), SizeBytes: int64(len(content)),
				OriginNode: self.Name, OriginRun: sess.receiverRunID + 1_000_000},
		}, false)
		if err == nil {
			t.Fatalf("planSession accepted an absurd self origin_run, want refusal")
		}
	})

	t.Run("forwarded third-party origin accepted", func(t *testing.T) {
		sess := f.newSession()
		if _, err := f.router.planSession(ctx, sess, []syncproto.IndexEntry{
			{Path: "fwd.txt", Blake3Hex: blakeHex(content), SizeBytes: int64(len(content)),
				OriginNode: "delta", OriginRun: 7},
		}, false); err != nil {
			t.Fatalf("planSession refused a legitimate third-party origin: %v", err)
		}
		f.upload(t, sess, "fwd.txt", content)
		if _, err := f.router.closeSession(ctx, sess, store.RunStatusSuccess, nil); err != nil {
			t.Fatalf("closeSession: %v", err)
		}
		row, err := f.store.GetByPath(ctx, f.volID, "fwd.txt")
		if err != nil {
			t.Fatalf("GetByPath fwd.txt: %v", err)
		}
		delta, err := f.store.GetNodeByName(ctx, "delta")
		if err != nil {
			t.Fatalf("origin node delta not created: %v", err)
		}
		if !row.OriginNodeID.Valid || row.OriginNodeID.Int64 != delta.ID {
			t.Fatalf("OriginNodeID = %+v, want delta's row %d", row.OriginNodeID, delta.ID)
		}
		if !row.OriginRunID.Valid || row.OriginRunID.Int64 != 7 {
			t.Fatalf("OriginRunID = %+v, want 7 (origin run space, untranslated)", row.OriginRunID)
		}
	})
}

// TestPreStageTransferPreservesOutOfBandFile (#106a): a regular file
// dropped at a Transfer destination out-of-band (no live index row) must
// be moved into .squirrel-history/run-<id>/ before the transfer overwrites
// it. The destination
// is freed for the incoming bytes and the prior bytes stay recoverable.
func TestPreStageTransferPreservesOutOfBandFile(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)

	outOfBand := []byte("bytes a web app dropped in, never indexed")
	incoming := []byte("the initiator's incoming content")
	abs := filepath.Join(f.vol.Path, "drop.bin")
	if err := os.WriteFile(abs, outOfBand, 0o644); err != nil {
		t.Fatalf("write out-of-band file: %v", err)
	}

	sess := f.newSession()
	plan, err := f.router.planSession(ctx, sess, []syncproto.IndexEntry{
		{Path: "drop.bin", Blake3Hex: blakeHex(incoming), SizeBytes: int64(len(incoming))},
	}, false)
	if err != nil {
		t.Fatalf("planSession: %v", err)
	}
	if got := sess.dispositions["drop.bin"].disposition; got != syncproto.DispositionTransfer {
		t.Fatalf("disposition = %q, want transfer", got)
	}
	if len(plan.Dispositions) != 1 {
		t.Fatalf("plan = %+v, want the one file and no other name", plan.Dispositions)
	}

	// The destination is now free for the incoming bytes.
	if _, err := os.Lstat(abs); !os.IsNotExist(err) {
		t.Fatalf("Lstat drop.bin err = %v, want the destination cleared for the transfer", err)
	}

	// The prior bytes are preserved verbatim under this run's history dir.
	histPath := filepath.Join(f.vol.Path, HistoryDirName, "run-"+strconv.FormatInt(f.recvRun, 10), "drop.bin")
	got, err := os.ReadFile(histPath)
	if err != nil {
		t.Fatalf("read preserved history file: %v", err)
	}
	if string(got) != string(outOfBand) {
		t.Fatalf("preserved bytes = %q, want the out-of-band bytes", got)
	}
}

// TestValidateRelPathRejectsAllReservedDirs (#106b): the receiver's wire
// path allow-list must reject all five reserved sync directories, matching
// the initiator-side filter. A path under .squirrel-restore-history or
// .squirrel-index could otherwise let a peer overwrite the receiver's only
// pre-restore backup or its index ride-along.
func TestValidateRelPathRejectsAllReservedDirs(t *testing.T) {
	reserved := []string{
		HistoryDirName + "/run-1/x",
		ConflictsDirName + "/run-1/x",
		RestoreHistoryDirName + "/run-1/x",
		IndexDirName + "/index.db",
		StagingDirName + "/run-1/x",
		RestoreHistoryDirName,
		IndexDirName,
		StagingDirName,
	}
	for _, p := range reserved {
		t.Run(p, func(t *testing.T) {
			if err := validateRelPath(p); err == nil {
				t.Fatalf("validateRelPath(%q) = nil, want a reserved-dir rejection", p)
			}
			if err := validateFolderPath(p); err == nil {
				t.Fatalf("validateFolderPath(%q) = nil, want a reserved-dir rejection", p)
			}
		})
	}
	if err := validateRelPath("photos/2024/img.jpg"); err != nil {
		t.Fatalf("validateRelPath rejected an ordinary path: %v", err)
	}
}

// TestSessionBoundToCaller (#110a): a phase call presenting a caller
// identity that differs from the node that opened the session is refused.
// This exercises the lookup binding directly; the empty-caller case is
// the shared-token path (#110d), which carries no identity and so reaches
// the session unbound. The end-to-end binding over per-peer tokens is
// covered by TestPeerTokenSessionBinding.
func TestSessionBoundToCaller(t *testing.T) {
	f := newPreStageFixture(t)
	r := f.router
	r.storeSession(&peerSession{
		receiverRunID:     f.recvRun,
		volume:            f.vol,
		volumeID:          f.volID,
		peerNodeID:        f.peerID,
		initiatorNodeName: "owner",
		dispositions:      make(map[string]*sessionEntry),
	})

	if _, _, err := r.enterSession(f.recvRun, "intruder"); err == nil {
		t.Fatalf("enterSession bound to a foreign caller, want %v", errSessionCallerMismatch)
	}
	if sess, ok, err := r.enterSession(f.recvRun, "owner"); err != nil || !ok || sess == nil {
		t.Fatalf("enterSession for the owning caller = (%v, %v, %v), want the session", sess, ok, err)
	}
	if sess, ok, err := r.enterSession(f.recvRun, ""); err != nil || !ok || sess == nil {
		t.Fatalf("enterSession with no caller identity = (%v, %v, %v), want the session (pre-#110d)", sess, ok, err)
	}
	// A foreign caller must not be able to take (and thereby abort) the
	// session: it stays in place for the legitimate owner.
	if _, _, err := r.takeSession(f.recvRun, "intruder"); err == nil {
		t.Fatalf("takeSession bound to a foreign caller, want %v", errSessionCallerMismatch)
	}
	if sess, ok, err := r.takeSession(f.recvRun, "owner"); err != nil || !ok || sess == nil {
		t.Fatalf("takeSession for the owning caller = (%v, %v, %v), want the session removed", sess, ok, err)
	}
}

// TestPlanRejectsOversizedBody (#110c): /plan wraps the request body in
// http.MaxBytesReader, so a body past the cap is refused with 400 before
// it can be buffered into memory — a token-holding peer can't OOM the
// agent with one huge body. A separate len(Entries) cap guards against an
// entry count that stays within the byte ceiling.
func TestPlanRejectsOversizedBody(t *testing.T) {
	vol := &config.Volume{Name: "pics", Path: t.TempDir()}
	srv := newTestServer(t, Config{Live: config.NewLive(&config.Config{Volumes: map[string]*config.Volume{vol.Name: vol}})})

	t.Run("body over the byte cap", func(t *testing.T) {
		prev := maxPlanBodyBytes
		maxPlanBodyBytes = 64
		defer func() { maxPlanBodyBytes = prev }()

		body := append([]byte(`{"receiver_run_id":1,"entries":[`), bytes.Repeat([]byte(" "), 256)...)
		body = append(body, ']', '}')
		if code := postRaw(t, srv, "/v1/sync/plan", body); code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 for an over-cap body", code)
		}
	})

	t.Run("entry count over the cap", func(t *testing.T) {
		prev := maxPlanEntries
		maxPlanEntries = 1
		defer func() { maxPlanEntries = prev }()

		req := syncproto.PlanRequest{
			ReceiverRunID: 1,
			Entries: []syncproto.IndexEntry{
				{Path: "a.txt", Blake3Hex: blakeHex([]byte("a"))},
				{Path: "b.txt", Blake3Hex: blakeHex([]byte("b"))},
			},
		}
		encoded, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if code := postRaw(t, srv, "/v1/sync/plan", encoded); code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 for an over-cap entry count", code)
		}
	})
}

// TestPeerEndpointIgnoresWireEndpoint (#110b): the receiver derives the
// peer-row endpoint from the node name alone, never the unauthenticated
// InitiatorEndpoint, so a peer cannot bind an arbitrary dial-back URL at
// /begin. A real endpoint is bound only by operator config on the
// initiator side.
func TestPeerEndpointIgnoresWireEndpoint(t *testing.T) {
	got := peerEndpoint(syncproto.BeginRequest{
		ProtocolVersion:   syncproto.ProtocolVersion,
		InitiatorNodeName: "owner",
		InitiatorEndpoint: "https://attacker.example:8443",
	})
	if got != "peer://owner" {
		t.Fatalf("peerEndpoint = %q, want the name-derived placeholder peer://owner", got)
	}
}

// TestPeerTokenSessionBinding (#110a + safe #110d increment): with
// per-peer tokens configured, a session opened by one peer's token is
// bound to that peer's identity. A phase call carrying the same
// receiver_run_id but a different peer's token is refused with 403, so a
// second token-holder can't hijack (or /close-abort) the session. A
// shared-token caller still authenticates but, carrying no identity,
// reaches the session unbound (the pre-#110d behaviour).
func TestPeerTokenSessionBinding(t *testing.T) {
	vol := &config.Volume{Name: "pics", Path: t.TempDir()}
	srv := newTestServer(t, Config{
		Token:      "shared",
		Live:       config.NewLive(&config.Config{Volumes: map[string]*config.Volume{vol.Name: vol}}),
		PeerTokens: map[string]string{"owner-token": "owner", "intruder-token": "intruder"},
	})

	var begin syncproto.BeginResponse
	if code := postJSON(t, srv, "/v1/sync/begin", "owner-token", syncproto.BeginRequest{
		ProtocolVersion: syncproto.ProtocolVersion,
		Volume:          vol.Name, InitiatorNodeName: "owner", InitiatorRunID: 1,
	}, &begin); code != http.StatusOK {
		t.Fatalf("begin as owner: status = %d, want 200", code)
	}

	verify := syncproto.VerifyRequest{ReceiverRunID: begin.ReceiverRunID}
	if code := postJSON(t, srv, "/v1/sync/verify", "intruder-token", verify, nil); code != http.StatusForbidden {
		t.Fatalf("verify as intruder: status = %d, want 403", code)
	}
	if code := postJSON(t, srv, "/v1/sync/verify", "owner-token", verify, nil); code != http.StatusOK {
		t.Fatalf("verify as owner: status = %d, want 200", code)
	}
}

// TestBeginRejectsImpersonatedNodeName (safe #110d increment): a caller
// authenticated as one node may not open a session declaring a different
// initiator_node_name, so the declared identity is bound to the
// credential rather than self-asserted.
func TestBeginRejectsImpersonatedNodeName(t *testing.T) {
	vol := &config.Volume{Name: "pics", Path: t.TempDir()}
	srv := newTestServer(t, Config{
		Token:      "shared",
		Live:       config.NewLive(&config.Config{Volumes: map[string]*config.Volume{vol.Name: vol}}),
		PeerTokens: map[string]string{"owner-token": "owner"},
	})
	code := postJSON(t, srv, "/v1/sync/begin", "owner-token", syncproto.BeginRequest{
		ProtocolVersion: syncproto.ProtocolVersion,
		Volume:          vol.Name, InitiatorNodeName: "someone-else", InitiatorRunID: 1,
	}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("begin impersonating someone-else: status = %d, want 403", code)
	}
}

// postJSON marshals body, POSTs it to urlPath with the given bearer
// token, decodes a 200 response into out (when non-nil), and returns the
// status so a test can assert auth/binding rejections.
func postJSON(t *testing.T, srv *Server, urlPath, token string, body, out any) int {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, urlPath, bytes.NewReader(encoded))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusOK && out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	}
	return rec.Code
}

// postRaw POSTs body verbatim to urlPath with the test bearer token and
// returns the HTTP status, so a malformed or oversized body can be driven
// without the typed marshal helpers rejecting it first.
func postRaw(t *testing.T, srv *Server, urlPath string, body []byte) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, urlPath, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec.Code
}
