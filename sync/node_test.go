package sync

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// nodeFixture wires an in-process initiator + receiver pair. The
// initiator has its own store/volume; the receiver has an agent
// running off another store + on-disk volume directory. Tests drive
// the public `SyncNode` API end-to-end; the agent is reached via
// httptest.Server so no TCP port is opened.
type nodeFixture struct {
	initStore *store.Store
	recvStore *store.Store
	initVol   *config.Volume
	recvVol   *config.Volume
	node      *config.Node
	server    *httptest.Server
}

// setupNodeFixture lays down the on-disk volume dirs, opens initiator and
// receiver stores, and spins an in-process agent to back the receiver.
func setupNodeFixture(t *testing.T) *nodeFixture {
	t.Helper()
	root := t.TempDir()
	initVolPath := filepath.Join(root, "init", "pics")
	recvVolRoot := filepath.Join(root, "recv")
	recvVolPath := filepath.Join(recvVolRoot, "pics")
	for _, p := range []string{initVolPath, recvVolPath} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
	}

	initStore := openStoreWithName(t, filepath.Join(root, "init.db"), "init")
	recvStore := openStoreWithName(t, filepath.Join(root, "recv.db"), "nas")

	initVol := &config.Volume{Name: "pics", Path: initVolPath}
	recvVol := &config.Volume{Name: "pics", Path: recvVolPath}

	srv, err := agent.New(agent.Config{
		Listen:  "127.0.0.1:0",
		Token:   "test-token",
		Version: "test",
		Live:    config.NewLive(&config.Config{Volumes: map[string]*config.Volume{"pics": recvVol}}),
	}, recvStore)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	endpoint, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse test URL: %v", err)
	}

	node := &config.Node{
		Name:     "nas",
		Endpoint: endpoint,
		Token:    "test-token",
	}

	return &nodeFixture{
		initStore: initStore,
		recvStore: recvStore,
		initVol:   initVol,
		recvVol:   recvVol,
		node:      node,
		server:    ts,
	}
}

func openStoreWithName(t *testing.T, path, name string) *store.Store {
	t.Helper()
	s, err := store.OpenWithOptions(path, store.OpenOptions{NodeName: name})
	if err != nil {
		t.Fatalf("OpenWithOptions(%s, %s): %v", path, name, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// indexInitiator runs the indexer on the initiator side so the
// prerequisite-check passes. The receiver-side index is built up
// piecemeal by the sync runs themselves (single-writer model).
func (f *nodeFixture) indexInitiator(t *testing.T) {
	t.Helper()
	if _, err := index.Index(context.Background(), f.initStore, f.initVol.Path,
		index.Options{Name: f.initVol.Name}); err != nil {
		t.Fatalf("index.Index: %v", err)
	}
}

func TestNodeSyncTransfersFiles(t *testing.T) {
	f := setupNodeFixture(t)

	files := map[string]string{
		"a.txt":     "alpha",
		"sub/b.txt": "beta",
		"sub/c.txt": "gamma",
	}
	for name, body := range files {
		full := filepath.Join(f.initVol.Path, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.indexInitiator(t)

	rep, err := SyncNode(context.Background(), f.initStore, f.initVol, f.node, Options{})
	if err != nil {
		t.Fatalf("SyncNode: %v (rep=%+v)", err, rep)
	}
	if rep.Status != store.RunStatusSuccess {
		t.Fatalf("Status = %q, want success: %+v", rep.Status, rep)
	}
	if rep.NodeReceiverRunID == 0 {
		t.Fatalf("NodeReceiverRunID = 0; want non-zero (begin handshake produced one)")
	}
	if len(rep.NodeVerify.Matched) != len(files) {
		t.Fatalf("Verify.Matched = %d, want %d", len(rep.NodeVerify.Matched), len(files))
	}
	if len(rep.NodeVerify.Mismatched) != 0 || len(rep.NodeVerify.Missing) != 0 {
		t.Fatalf("expected clean verify, got %+v", rep.NodeVerify)
	}

	// All files landed at the receiver-side path.
	for name, body := range files {
		got, err := os.ReadFile(filepath.Join(f.recvVol.Path, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if string(got) != body {
			t.Fatalf("%s content = %q, want %q", name, got, body)
		}
	}

	// Receiver-side index reflects the new rows, each carrying the
	// content's origin coordinate: the initiator's node name (mapped
	// to the receiver's row for it) and the initiator-side run that
	// introduced the content — not the receiver's own run.
	v, err := f.recvStore.GetVolumeByName(context.Background(), "pics")
	if err != nil {
		t.Fatalf("GetVolumeByName on receiver: %v", err)
	}
	initSelfPre, err := f.initStore.GetSelfNode(context.Background())
	if err != nil {
		t.Fatalf("GetSelfNode on initiator: %v", err)
	}
	initVolRow, err := f.initStore.GetVolumeByName(context.Background(), "pics")
	if err != nil {
		t.Fatalf("GetVolumeByName on initiator: %v", err)
	}
	originNode, err := f.recvStore.GetNodeByName(context.Background(), initSelfPre.Name)
	if err != nil {
		t.Fatalf("receiver has no nodes row named %q: %v", initSelfPre.Name, err)
	}
	for name := range files {
		row, err := f.recvStore.GetByPath(context.Background(), v.ID, name)
		if err != nil {
			t.Fatalf("GetByPath %s on receiver: %v", name, err)
		}
		if !row.OriginNodeID.Valid || row.OriginNodeID.Int64 != originNode.ID {
			t.Fatalf("%s OriginNodeID = %+v, want %d (the initiator's row by name)",
				name, row.OriginNodeID, originNode.ID)
		}
		initRow, err := f.initStore.GetByPath(context.Background(), initVolRow.ID, name)
		if err != nil {
			t.Fatalf("GetByPath %s on initiator: %v", name, err)
		}
		if !row.OriginRunID.Valid || row.OriginRunID.Int64 != initRow.FirstSeenRunID {
			t.Fatalf("%s OriginRunID = %+v, want the initiator's introduction run %d",
				name, row.OriginRunID, initRow.FirstSeenRunID)
		}
	}

	// peer_sync_state advanced.
	initSelf, _ := f.initStore.GetSelfNode(context.Background())
	peerOnRecv, _ := f.recvStore.GetNodeByName(context.Background(), initSelf.Name)
	state, err := f.recvStore.GetPeerSyncState(context.Background(), v.ID, peerOnRecv.ID)
	if err != nil {
		t.Fatalf("peer_sync_state lookup: %v", err)
	}
	if !state.LastSharedRunID.Valid || state.LastSharedRunID.Int64 != rep.RunID {
		t.Fatalf("peer_sync_state.last_shared_run_id = %+v, want %d", state.LastSharedRunID, rep.RunID)
	}

	// Run row on the initiator carries peer linkage.
	runRow, err := f.initStore.GetRun(context.Background(), rep.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if !runRow.PeerNodeID.Valid {
		t.Fatalf("initiator run has NULL peer_node_id; want non-NULL")
	}
	if !runRow.CorrelatedRunID.Valid || runRow.CorrelatedRunID.Int64 != rep.NodeReceiverRunID {
		t.Fatalf("CorrelatedRunID = %+v, want %d", runRow.CorrelatedRunID, rep.NodeReceiverRunID)
	}
}

// TestNodeSyncSupersedeMovesPriorBytes drives two sync rounds: the
// first establishes the prior version, the second overwrites it, and
// we assert the prior bytes were pre-moved into
// .squirrel-history/run-<id>/ before the new bytes landed.
func TestNodeSyncSupersedeMovesPriorBytes(t *testing.T) {
	f := setupNodeFixture(t)

	target := filepath.Join(f.initVol.Path, "doc.md")
	if err := os.WriteFile(target, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.indexInitiator(t)
	if _, err := SyncNode(context.Background(), f.initStore, f.initVol, f.node, Options{}); err != nil {
		t.Fatalf("first SyncNode: %v", err)
	}

	if err := os.WriteFile(target, []byte("v2-different"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.indexInitiator(t)
	rep, err := SyncNode(context.Background(), f.initStore, f.initVol, f.node, Options{})
	if err != nil {
		t.Fatalf("second SyncNode: %v", err)
	}
	if rep.Status != store.RunStatusSuccess {
		t.Fatalf("Status = %q, want success", rep.Status)
	}

	live, err := os.ReadFile(filepath.Join(f.recvVol.Path, "doc.md"))
	if err != nil {
		t.Fatalf("read live: %v", err)
	}
	if string(live) != "v2-different" {
		t.Fatalf("live content = %q, want v2-different", live)
	}

	histDir := filepath.Join(f.recvVol.Path, agent.HistoryDirName)
	matches, _ := filepath.Glob(filepath.Join(histDir, "run-*", "doc.md"))
	if len(matches) == 0 {
		t.Fatalf("no pre-moved prior copy under %s", histDir)
	}
	old, _ := os.ReadFile(matches[0])
	if string(old) != "v1" {
		t.Fatalf("history copy = %q, want 'v1'", old)
	}
}

// TestNodeSyncIdempotentRerun: a second sync of an unchanged volume
// transfers nothing and has nothing to verify.
func TestNodeSyncIdempotentRerun(t *testing.T) {
	f := setupNodeFixture(t)
	if err := os.WriteFile(filepath.Join(f.initVol.Path, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.indexInitiator(t)

	rep1, err := SyncNode(context.Background(), f.initStore, f.initVol, f.node, Options{})
	if err != nil {
		t.Fatalf("first SyncNode: %v", err)
	}
	if rep1.Status != store.RunStatusSuccess {
		t.Fatalf("first run status = %q", rep1.Status)
	}

	rep2, err := SyncNode(context.Background(), f.initStore, f.initVol, f.node, Options{})
	if err != nil {
		t.Fatalf("second SyncNode: %v", err)
	}
	if rep2.Status != store.RunStatusSuccess {
		t.Fatalf("second run status = %q", rep2.Status)
	}
	if rep2.Transfer.Transferred != 0 {
		t.Fatalf("idempotent re-run transferred %d files, want 0", rep2.Transfer.Transferred)
	}
	// Verify report should be empty (no transfer + no supersede ⇒
	// nothing to verify).
	if len(rep2.NodeVerify.Matched)+len(rep2.NodeVerify.Mismatched) != 0 {
		t.Fatalf("expected nothing to verify on idempotent re-run, got %+v", rep2.NodeVerify)
	}
}

// TestNodeSyncRejectsUnknownVolume exercises the agent-side guard:
// /begin against a volume the receiver doesn't declare must 404.
func TestNodeSyncRejectsUnknownVolume(t *testing.T) {
	f := setupNodeFixture(t)
	// Initiator uses a fresh config with a volume name the receiver
	// never declared.
	other := *f.initVol
	other.Name = "ghost"
	if err := os.WriteFile(filepath.Join(f.initVol.Path, "x.txt"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Re-index under the new name so the initiator side has it.
	if _, err := index.Index(context.Background(), f.initStore, f.initVol.Path,
		index.Options{Name: other.Name}); err != nil {
		t.Fatalf("re-index: %v", err)
	}
	_, err := SyncNode(context.Background(), f.initStore, &other, f.node, Options{})
	if err == nil {
		t.Fatalf("expected error; got nil")
	}
	if !strings.Contains(err.Error(), "is not declared on this node") {
		t.Fatalf("error = %v, want 'is not declared on this node'", err)
	}
}

// TestVerifyReportsMismatch is an agent-side check: drive begin →
// plan → corrupt the on-disk content → verify. The verify endpoint
// must surface the mismatch. It drives the endpoints directly so it can
// corrupt the receiver's tree between /plan and /verify.
func TestVerifyReportsMismatch(t *testing.T) {
	f := setupNodeFixture(t)
	ctx := context.Background()

	initSelf, _ := f.initStore.GetSelfNode(ctx)
	client := newNodeClient(f.node)
	begin, err := client.begin(ctx, syncproto.BeginRequest{
		ProtocolVersion:   syncproto.ProtocolVersion,
		Volume:            f.recvVol.Name,
		InitiatorNodeName: initSelf.Name,
		InitiatorRunID:    1,
	})
	if err != nil {
		t.Fatalf("/begin: %v", err)
	}
	t.Cleanup(func() {
		_ = client.close(ctx, syncproto.CloseRequest{
			ReceiverRunID: begin.ReceiverRunID,
			Status:        store.RunStatusFailed,
		})
	})
	// Initiator claims a different blake3 at a.txt than what's on
	// the receiver's disk.
	_, err = client.plan(ctx, syncproto.PlanRequest{
		ReceiverRunID: begin.ReceiverRunID,
		Entries: []syncproto.IndexEntry{
			{Path: "a.txt", Blake3Hex: hexDigest(0x99), SizeBytes: 5, MtimeNs: 1},
		},
	})
	if err != nil {
		t.Fatalf("/plan: %v", err)
	}
	// Plant a file on disk at the receiver after /plan: this represents
	// the bytes a (mocked) transfer delivered to the Transfer
	// destination, with content that doesn't match the initiator's claim.
	// Planting it post-plan keeps it clear of the Transfer pre-stage,
	// which moves any out-of-band pre-existing file aside.
	if err := os.WriteFile(filepath.Join(f.recvVol.Path, "a.txt"), []byte("not-what-initiator-claims"), 0o644); err != nil {
		t.Fatal(err)
	}
	v, err := client.verify(ctx, syncproto.VerifyRequest{ReceiverRunID: begin.ReceiverRunID})
	if err != nil {
		t.Fatalf("/verify: %v", err)
	}
	if len(v.Mismatched) != 1 || v.Mismatched[0].Path != "a.txt" {
		t.Fatalf("mismatched = %+v, want one entry for a.txt", v.Mismatched)
	}
	if v.Mismatched[0].ExpectedHex != hexDigest(0x99) {
		t.Fatalf("expected hex = %q, want %q", v.Mismatched[0].ExpectedHex, hexDigest(0x99))
	}
}

// TestVolumeLockSerializesInFlightSyncs proves another sender's /begin
// against the same volume while one is open returns 409, preventing
// concurrent index commits that would race the per-volume invariant.
func TestVolumeLockSerializesInFlightSyncs(t *testing.T) {
	f := setupNodeFixture(t)
	ctx := context.Background()

	initSelf, _ := f.initStore.GetSelfNode(ctx)
	client := newNodeClient(f.node)
	begin, err := client.begin(ctx, syncproto.BeginRequest{
		ProtocolVersion:   syncproto.ProtocolVersion,
		Volume:            f.recvVol.Name,
		InitiatorNodeName: initSelf.Name,
		InitiatorRunID:    1,
	})
	if err != nil {
		t.Fatalf("first /begin: %v", err)
	}
	defer func() {
		_ = client.close(ctx, syncproto.CloseRequest{
			ReceiverRunID: begin.ReceiverRunID,
			Status:        store.RunStatusFailed,
		})
	}()

	_, err = client.begin(ctx, syncproto.BeginRequest{
		ProtocolVersion:   syncproto.ProtocolVersion,
		Volume:            f.recvVol.Name,
		InitiatorNodeName: "another-sender",
		InitiatorRunID:    2,
	})
	if err == nil {
		t.Fatalf("second /begin against locked volume succeeded; want 409")
	}
	if !strings.Contains(err.Error(), "already has an in-flight sync") {
		t.Fatalf("error = %v, want 'already has an in-flight sync'", err)
	}
}

// TestPlanResponseContainsAllDispositions is an agent-side white-box
// check that the four dispositions emerge from one mixed payload, through
// /begin and /plan on the test HTTP server.
func TestPlanResponseContainsAllDispositions(t *testing.T) {
	f := setupNodeFixture(t)
	ctx := context.Background()

	// Receiver-side: prepare three pre-existing rows under one
	// volume, three dispositions ahead of /plan:
	//   - "same.txt"      → same blake3 ⇒ already-correct
	//   - "evolved.txt"   → the version both agreed on ⇒ supersede
	//   - "novel.txt"     → no receiver-side row ⇒ transfer
	//   - "local.txt"     → another version, and none agreed ⇒ conflict
	v, err := f.recvStore.CreateVolume(ctx, f.recvVol.Name, f.recvVol.Path)
	if err != nil {
		t.Fatalf("seed receiver volume: %v", err)
	}
	// Seed initiator on receiver's nodes table with the same
	// synthetic placeholder endpoint the agent uses for
	// single-writer initiators, so the subsequent /begin call's
	// GetOrCreatePeerNode finds the row and treats it as existing.
	initSelf, _ := f.initStore.GetSelfNode(ctx)
	peer, err := f.recvStore.CreateNode(ctx, initSelf.Name, "peer://"+initSelf.Name)
	if err != nil {
		t.Fatalf("seed peer row: %v", err)
	}
	// Receiver-side run that "supplied" the evolved row's prior
	// content.
	const priorInitiatorRunID = 5
	priorRun, err := f.recvStore.BeginPeerSyncRun(ctx, v.ID, peer.ID, priorInitiatorRunID, initSelf.Name)
	if err != nil {
		t.Fatalf("BeginPeerSyncRun: %v", err)
	}
	_ = f.recvStore.FinishRun(ctx, priorRun, store.RunStatusSuccess, "", 1)
	localRun, err := f.recvStore.BeginIndexRun(ctx, v.ID, false)
	if err != nil {
		t.Fatalf("BeginIndexRun: %v", err)
	}
	_ = f.recvStore.FinishRun(ctx, localRun, store.RunStatusSuccess, "", 1)

	mustUpsert := func(path string, digest []byte, firstSeen int64, prov *store.Provenance) {
		t.Helper()
		if err := f.recvStore.Upsert(ctx, store.FileRow{
			VolumeID: v.ID, Path: path, Blake3: digest,
			SizeBytes: 1, MtimeNs: 1, Status: store.StatusPresent,
			FirstSeenRunID: firstSeen, LastSeenRunID: firstSeen, IndexedAtNs: 1,
		}, prov); err != nil {
			t.Fatalf("upsert receiver %s: %v", path, err)
		}
	}

	// evolved.txt is hashed again before it is moved (#76), so its recorded
	// digest has to be that of the file.
	for _, p := range []string{"same.txt", "evolved.txt", "local.txt"} {
		if err := os.WriteFile(filepath.Join(f.recvVol.Path, p), []byte("seed-"+p), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	evolvedDigest := hashFile(t, filepath.Join(f.recvVol.Path, "evolved.txt"))
	localDigest := hashFile(t, filepath.Join(f.recvVol.Path, "local.txt"))

	mustUpsert("same.txt", bytesDigest(0xAA), priorRun, nil)
	mustUpsert("evolved.txt", evolvedDigest, priorRun, &store.Provenance{NodeID: peer.ID, RunID: priorInitiatorRunID})
	mustUpsert("local.txt", localDigest, localRun, nil)

	if err := f.recvStore.UpsertPeerSyncState(ctx, v.ID, peer.ID, priorInitiatorRunID+10); err != nil {
		t.Fatalf("UpsertPeerSyncState: %v", err)
	}

	// Drive /begin + /plan directly via the client.
	client := newNodeClient(f.node)
	begin, err := client.begin(ctx, syncproto.BeginRequest{
		ProtocolVersion:   syncproto.ProtocolVersion,
		Volume:            f.recvVol.Name,
		InitiatorNodeName: initSelf.Name,
		InitiatorRunID:    100,
	})
	if err != nil {
		t.Fatalf("/begin: %v", err)
	}
	plan, err := client.plan(ctx, syncproto.PlanRequest{
		ReceiverRunID: begin.ReceiverRunID,
		Entries: []syncproto.IndexEntry{
			{Path: "same.txt", Blake3Hex: hexDigest(0xAA), SizeBytes: 1, MtimeNs: 1},
			{Path: "evolved.txt", Blake3Hex: hexDigest(0xCD), SizeBytes: 2, MtimeNs: 2, Agreed: hex.EncodeToString(evolvedDigest)},
			{Path: "novel.txt", Blake3Hex: hexDigest(0xEF), SizeBytes: 1, MtimeNs: 1},
			{Path: "local.txt", Blake3Hex: hexDigest(0xDE), SizeBytes: 1, MtimeNs: 1},
		},
	})
	if err != nil {
		t.Fatalf("/plan: %v", err)
	}
	defer func() {
		_ = client.close(ctx, syncproto.CloseRequest{
			ReceiverRunID: begin.ReceiverRunID,
			Status:        store.RunStatusFailed,
		})
	}()

	got := map[string]string{}
	for _, d := range plan.Dispositions {
		got[d.Path] = d.Disposition
	}
	want := map[string]string{
		"same.txt":    syncproto.DispositionAlreadyCorrect,
		"evolved.txt": syncproto.DispositionSupersede,
		"novel.txt":   syncproto.DispositionTransfer,
		"local.txt":   syncproto.DispositionConflict,
	}
	for path, w := range want {
		if got[path] != w {
			t.Fatalf("disposition[%s] = %q, want %q (full: %+v)", path, got[path], w, got)
		}
	}
	conflict := plan.Dispositions[3]
	if len(plan.Dispositions) != 5 || conflict.KeptAs == "" || plan.Dispositions[4].Path != conflict.KeptAs ||
		plan.Dispositions[4].Disposition != syncproto.DispositionTransfer {
		t.Fatalf("plan = %+v, want local.txt to be sent under another name", plan.Dispositions)
	}

	// Supersede side-effect: prior bytes moved into history dir.
	matches, _ := filepath.Glob(filepath.Join(f.recvVol.Path, agent.HistoryDirName, "run-*", "evolved.txt"))
	if len(matches) == 0 {
		t.Fatalf("evolved.txt prior bytes were not pre-moved")
	}
	if got, err := os.ReadFile(filepath.Join(f.recvVol.Path, "local.txt")); err != nil || string(got) != "seed-local.txt" {
		t.Fatalf("local.txt = (%q, %v), want the receiver's version in its place", got, err)
	}
}

// TestPlanEntriesSkipsReservedDirs pins the initiator-side
// filter: rows under .squirrel-history/ and .squirrel-conflicts/ are
// reachable via the local index for `squirrel query`, but they must
// not be advertised on the wire to peers. A node that has acted as a
// receiver and accumulated conflict-path rows would otherwise
// re-publish those losers when it later initiates a sync.
func TestPlanEntriesSkipsReservedDirs(t *testing.T) {
	f := setupNodeFixture(t)
	ctx := context.Background()

	// Build the initiator-side volume row + a few file rows.
	v, err := f.initStore.CreateVolume(ctx, f.initVol.Name, f.initVol.Path)
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	runID, err := f.initStore.BeginIndexRun(ctx, v.ID, false)
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	_ = f.initStore.FinishRun(ctx, runID, store.RunStatusSuccess, "", 0)
	mustUpsert := func(path string, b byte) {
		t.Helper()
		if err := f.initStore.Upsert(ctx, store.FileRow{
			VolumeID: v.ID, Path: path, Blake3: bytesDigest(b),
			SizeBytes: 1, MtimeNs: 1, Status: store.StatusPresent,
			FirstSeenRunID: runID, LastSeenRunID: runID, IndexedAtNs: 1,
		}, nil); err != nil {
			t.Fatalf("upsert %s: %v", path, err)
		}
	}
	mustUpsert("a.txt", 0xAA)
	mustUpsert("sub/b.txt", 0xBB)
	mustUpsert(HistoryDirName+"/run-1/leftover.bin", 0xCC)
	mustUpsert(ConflictsDirName+"/run-1/loser.md", 0xDD)

	driver := &nodeSyncDriver{
		ctx: ctx, store: f.initStore, vol: f.initVol, volID: v.ID,
	}
	entries := driver.entriesForAnEmptyPeer(t)
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		seen[e.Path] = struct{}{}
	}
	want := []string{"a.txt", "sub/b.txt"}
	for _, p := range want {
		if _, ok := seen[p]; !ok {
			t.Fatalf("missing %q in index slice: %+v", p, seen)
		}
	}
	for _, p := range []string{
		HistoryDirName + "/run-1/leftover.bin",
		ConflictsDirName + "/run-1/loser.md",
	} {
		if _, ok := seen[p]; ok {
			t.Fatalf("reserved-dir path %q leaked onto the wire", p)
		}
	}
}

// TestBeginPendingWarningsSurfaceMissing covers the other half of
// drift: a file vanishes from disk between syncs, a full index marks it
// missing via the schema's MarkMissing flip, and the next handshake
// surfaces the missing count in PendingWarnings. Originally the
// receiver only counted modifications and silently dropped pure
// deletions (Copilot review on PR 31).
func TestBeginPendingWarningsSurfaceMissing(t *testing.T) {
	f := setupNodeFixture(t)
	ctx := context.Background()

	v, err := f.recvStore.CreateVolume(ctx, f.recvVol.Name, f.recvVol.Path)
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	initSelf, _ := f.initStore.GetSelfNode(ctx)
	peer, err := f.recvStore.CreateNode(ctx, initSelf.Name, "peer://"+initSelf.Name)
	if err != nil {
		t.Fatalf("seed peer node: %v", err)
	}
	priorRun, err := f.recvStore.BeginPeerSyncRun(ctx, v.ID, peer.ID, 5, initSelf.Name)
	if err != nil {
		t.Fatalf("BeginPeerSyncRun: %v", err)
	}
	_ = f.recvStore.FinishRun(ctx, priorRun, store.RunStatusSuccess, "", 1)

	// Place the file on disk so the row's last_seen_run_id is the
	// prior sync run, then "delete" it before the index.
	doc := filepath.Join(f.recvVol.Path, "gone.md")
	if err := os.WriteFile(doc, []byte("baseline"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.recvStore.Upsert(ctx, store.FileRow{
		VolumeID: v.ID, Path: "gone.md", Blake3: bytesDigest(0x77),
		SizeBytes: 8, MtimeNs: 1, Status: store.StatusPresent,
		FirstSeenRunID: priorRun, LastSeenRunID: priorRun, IndexedAtNs: 1,
	}, &store.Provenance{NodeID: peer.ID, RunID: priorRun}); err != nil {
		t.Fatalf("seed receiver row: %v", err)
	}
	if err := f.recvStore.UpsertPeerSyncState(ctx, v.ID, peer.ID, 5); err != nil {
		t.Fatalf("UpsertPeerSyncState: %v", err)
	}
	if err := os.Remove(doc); err != nil {
		t.Fatal(err)
	}

	rep, err := index.Index(ctx, f.recvStore, f.recvVol.Path, index.Options{
		Name: f.recvVol.Name,
	})
	if err != nil {
		t.Fatalf("receiver index: %v", err)
	}
	if rep.Missing != 1 {
		t.Fatalf("missing count = %d, want 1", rep.Missing)
	}
	indexRunID := rep.RunID

	client := newNodeClient(f.node)
	resp, err := client.begin(ctx, syncproto.BeginRequest{
		ProtocolVersion:   syncproto.ProtocolVersion,
		Volume:            f.recvVol.Name,
		InitiatorNodeName: initSelf.Name,
		InitiatorRunID:    101,
	})
	if err != nil {
		t.Fatalf("/begin: %v", err)
	}
	t.Cleanup(func() {
		_ = client.close(ctx, syncproto.CloseRequest{
			ReceiverRunID: resp.ReceiverRunID,
			Status:        store.RunStatusFailed,
		})
	})
	wantSubstr := fmt.Sprintf("index run %d on volume %s", indexRunID, f.recvVol.Name)
	if len(resp.PendingWarnings) == 0 || !strings.Contains(resp.PendingWarnings[0], wantSubstr) {
		t.Fatalf("PendingWarnings = %v, want a line for %q", resp.PendingWarnings, wantSubstr)
	}
	if !strings.Contains(resp.PendingWarnings[0], "1 missing") {
		t.Fatalf("PendingWarnings[0] = %q, want '1 missing'", resp.PendingWarnings[0])
	}
}

// TestBeginPendingWarningsEmptyAfterWatermark checks that runs
// preceding peer_sync_state.last_synced_at are NOT replayed —
// drift surfaced on one round shouldn't re-fire on the next. The
// watermark advances on the receiver via UpsertPeerSyncState, which
// /close calls automatically on success.
func TestBeginPendingWarningsEmptyAfterWatermark(t *testing.T) {
	f := setupNodeFixture(t)
	ctx := context.Background()

	v, err := f.recvStore.CreateVolume(ctx, f.recvVol.Name, f.recvVol.Path)
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	initSelf, _ := f.initStore.GetSelfNode(ctx)
	peer, err := f.recvStore.CreateNode(ctx, initSelf.Name, "peer://"+initSelf.Name)
	if err != nil {
		t.Fatalf("seed peer node: %v", err)
	}
	priorRun, err := f.recvStore.BeginPeerSyncRun(ctx, v.ID, peer.ID, 5, initSelf.Name)
	if err != nil {
		t.Fatalf("BeginPeerSyncRun: %v", err)
	}
	_ = f.recvStore.FinishRun(ctx, priorRun, store.RunStatusSuccess, "", 1)
	if err := f.recvStore.Upsert(ctx, store.FileRow{
		VolumeID: v.ID, Path: "doc.md", Blake3: bytesDigest(0x22),
		SizeBytes: 8, MtimeNs: 1, Status: store.StatusPresent,
		FirstSeenRunID: priorRun, LastSeenRunID: priorRun, IndexedAtNs: 1,
	}, &store.Provenance{NodeID: peer.ID, RunID: priorRun}); err != nil {
		t.Fatalf("seed receiver row: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.recvVol.Path, "doc.md"), []byte("drifted"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := index.Index(ctx, f.recvStore, f.recvVol.Path, index.Options{
		Name: f.recvVol.Name,
	}); err != nil {
		t.Fatalf("receiver index: %v", err)
	}

	// Advance the watermark past the run's timestamp so the
	// post-watermark /begin sees no drift to surface. The audit row's
	// started_at_ns is the truth; we use NowNs() which is >= it.
	if err := f.recvStore.UpsertPeerSyncState(ctx, v.ID, peer.ID, 99); err != nil {
		t.Fatalf("UpsertPeerSyncState: %v", err)
	}

	client := newNodeClient(f.node)
	resp, err := client.begin(ctx, syncproto.BeginRequest{
		ProtocolVersion:   syncproto.ProtocolVersion,
		Volume:            f.recvVol.Name,
		InitiatorNodeName: initSelf.Name,
		InitiatorRunID:    200,
	})
	if err != nil {
		t.Fatalf("/begin: %v", err)
	}
	t.Cleanup(func() {
		_ = client.close(ctx, syncproto.CloseRequest{
			ReceiverRunID: resp.ReceiverRunID,
			Status:        store.RunStatusFailed,
		})
	})
	if len(resp.PendingWarnings) != 0 {
		t.Fatalf("PendingWarnings = %v, want empty (the run predates the watermark)", resp.PendingWarnings)
	}
}

// bytesDigest returns a 32-byte buffer filled with b for compact
// fixture digests.
func bytesDigest(b byte) []byte {
	return bytes.Repeat([]byte{b}, 32)
}

// hexDigest returns the hex encoding of bytesDigest(b).
func hexDigest(b byte) string {
	return hex.EncodeToString(bytesDigest(b))
}

// fileInode returns the inode number of the file at abs. Used by the
// CopyFromExisting tests to assert the pre-stage produced an
// independent inode (not a hardlink) — the receiver's invariant that
// paths are independent observations of content.
func fileInode(t *testing.T, abs string) uint64 {
	t.Helper()
	info, err := os.Stat(abs)
	if err != nil {
		t.Fatalf("stat %s: %v", abs, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("stat %s: unexpected Sys() type %T", abs, info.Sys())
	}
	return st.Ino
}

// TestNodeSyncCopyFromExistingDedup is the headline acceptance test
// for issue #14. Sync round 1 plants `a.jpg` on the receiver. The
// initiator then renames its copy to `pets/a.jpg` (same content,
// different path). Round 2 must satisfy `pets/a.jpg` from the
// receiver's existing `a.jpg` via the CopyFromExisting branch — no
// transfer happens, and the materialised path is an
// independent inode (not a hardlink to the source) so a future
// per-path edit on either side can't propagate through shared inode
// metadata.
func TestNodeSyncCopyFromExistingDedup(t *testing.T) {
	f := setupNodeFixture(t)
	ctx := context.Background()

	body := []byte("the same exact bytes for both paths")
	original := filepath.Join(f.initVol.Path, "a.jpg")
	if err := os.WriteFile(original, body, 0o644); err != nil {
		t.Fatal(err)
	}
	f.indexInitiator(t)
	if _, err := SyncNode(ctx, f.initStore, f.initVol, f.node, Options{}); err != nil {
		t.Fatalf("first SyncNode: %v", err)
	}

	// Rename on the initiator: remove the old path, write the same
	// content at a new path. Re-indexing flips the old row to missing
	// and inserts a new present row at the new path.
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	renamed := filepath.Join(f.initVol.Path, "pets", "a.jpg")
	if err := os.MkdirAll(filepath.Dir(renamed), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(renamed, body, 0o644); err != nil {
		t.Fatal(err)
	}
	f.indexInitiator(t)

	rep, err := SyncNode(ctx, f.initStore, f.initVol, f.node, Options{})
	if err != nil {
		t.Fatalf("second SyncNode: %v", err)
	}
	if rep.Status != store.RunStatusSuccess {
		t.Fatalf("Status = %q, want success: %+v", rep.Status, rep)
	}

	// Nothing may travel: pets/a.jpg was the only
	// thing to sync, and the receiver materialised it locally. The
	// zero-valued Transfer is the signal that phaseTransfer
	// short-circuited.
	if rep.Transfer.Transferred != 0 {
		t.Fatalf("Transfer.Transferred = %d, want 0 (CopyFromExisting sends nothing)", rep.Transfer.Transferred)
	}

	// The new path lives on the receiver with the expected content.
	recvNew := filepath.Join(f.recvVol.Path, "pets", "a.jpg")
	got, err := os.ReadFile(recvNew)
	if err != nil {
		t.Fatalf("read receiver pets/a.jpg: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("pets/a.jpg content = %q, want %q", got, body)
	}

	// The new path is an independent inode, not a hardlink to the
	// a.jpg in the receiver's history.
	recvSource := filepath.Join(f.recvVol.Path, HistoryDirName, fmt.Sprintf("run-%d", rep.NodeReceiverRunID), "a.jpg")
	if a, b := fileInode(t, recvSource), fileInode(t, recvNew); a == b {
		t.Fatalf("inode collision: a.jpg and pets/a.jpg share inode %d (hardlink slipped in)", a)
	}

	// Verify report confirms exactly one matched path (pets/a.jpg).
	if len(rep.NodeVerify.Matched) != 1 || rep.NodeVerify.Matched[0] != "pets/a.jpg" {
		t.Fatalf("Verify.Matched = %+v, want [pets/a.jpg]", rep.NodeVerify.Matched)
	}

	// Receiver's index has the new row with initiator provenance,
	// matching the shape a Transfer would have produced.
	v, _ := f.recvStore.GetVolumeByName(ctx, "pics")
	newRow, err := f.recvStore.GetByPath(ctx, v.ID, "pets/a.jpg")
	if err != nil {
		t.Fatalf("GetByPath pets/a.jpg: %v", err)
	}
	if !newRow.OriginNodeID.Valid {
		t.Fatalf("pets/a.jpg row has NULL origin; want the initiator-introduced content's origin")
	}
}

// TestPlanCopyFromExistingDirectAPI drives /v1/sync/plan against a
// receiver pre-loaded with one file. The initiator presents the same
// content at a different path; the plan must respond with
// CopyFromExisting and the pre-stage must have left the bytes at the
// new path with an independent inode.
func TestPlanCopyFromExistingDirectAPI(t *testing.T) {
	f := setupNodeFixture(t)
	ctx := context.Background()

	body := []byte("dedup-me-locally")
	existingAbs := filepath.Join(f.recvVol.Path, "existing.jpg")
	if err := os.WriteFile(existingAbs, body, 0o644); err != nil {
		t.Fatal(err)
	}
	existingDigest := hashFile(t, existingAbs)

	v, err := f.recvStore.GetOrCreateVolume(ctx, f.recvVol.Path)
	if err != nil {
		t.Fatalf("GetOrCreateVolume: %v", err)
	}
	runID, err := f.recvStore.BeginIndexRun(ctx, v.ID, false)
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := f.recvStore.Upsert(ctx, store.FileRow{
		VolumeID: v.ID, Path: "existing.jpg", Blake3: existingDigest,
		SizeBytes: int64(len(body)), MtimeNs: 1, Status: store.StatusPresent,
		FirstSeenRunID: runID, LastSeenRunID: runID, IndexedAtNs: 1,
	}, nil); err != nil {
		t.Fatalf("seed existing row: %v", err)
	}

	initSelf, _ := f.initStore.GetSelfNode(ctx)
	client := newNodeClient(f.node)
	begin, err := client.begin(ctx, syncproto.BeginRequest{
		ProtocolVersion:   syncproto.ProtocolVersion,
		Volume:            f.recvVol.Name,
		InitiatorNodeName: initSelf.Name,
		InitiatorRunID:    1,
	})
	if err != nil {
		t.Fatalf("/begin: %v", err)
	}
	t.Cleanup(func() {
		_ = client.close(ctx, syncproto.CloseRequest{
			ReceiverRunID: begin.ReceiverRunID,
			Status:        store.RunStatusFailed,
		})
	})

	plan, err := client.plan(ctx, syncproto.PlanRequest{
		ReceiverRunID: begin.ReceiverRunID,
		Entries: []syncproto.IndexEntry{
			{Path: "pets/new.jpg", Blake3Hex: hex.EncodeToString(existingDigest), SizeBytes: int64(len(body)), MtimeNs: 1},
		},
	})
	if err != nil {
		t.Fatalf("/plan: %v", err)
	}
	if len(plan.Dispositions) != 1 {
		t.Fatalf("Dispositions = %+v, want one", plan.Dispositions)
	}
	d := plan.Dispositions[0]
	if d.Disposition != syncproto.DispositionCopyFromExisting {
		t.Fatalf("Disposition = %q, want %q", d.Disposition, syncproto.DispositionCopyFromExisting)
	}
	if d.CopyFromPath != "existing.jpg" {
		t.Fatalf("CopyFromPath = %q, want %q", d.CopyFromPath, "existing.jpg")
	}

	// Pre-stage materialised the bytes locally.
	newAbs := filepath.Join(f.recvVol.Path, "pets", "new.jpg")
	got, err := os.ReadFile(newAbs)
	if err != nil {
		t.Fatalf("read materialised path: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("content mismatch: got %q, want %q", got, body)
	}
	if a, b := fileInode(t, existingAbs), fileInode(t, newAbs); a == b {
		t.Fatalf("shared inode %d — pre-stage produced a hardlink, want independent file", a)
	}

	// File mode is inherited from the source: the user wrote the
	// source as 0o644 above; the dedup'd path must not silently
	// downgrade to the os.CreateTemp default (0o600).
	srcInfo, err := os.Stat(existingAbs)
	if err != nil {
		t.Fatalf("stat source: %v", err)
	}
	newInfo, err := os.Stat(newAbs)
	if err != nil {
		t.Fatalf("stat materialised: %v", err)
	}
	if srcInfo.Mode().Perm() != newInfo.Mode().Perm() {
		t.Fatalf("mode mismatch: source=%v dedup=%v", srcInfo.Mode().Perm(), newInfo.Mode().Perm())
	}
}

// TestPlanSupersedeWinsOverDedup proves the classifier consults the
// by-path lookup before the blake3-wide lookup: an existing live row
// at the target path takes precedence (Supersede or Conflict) even if
// the requested blake3 also lives at another path.
func TestPlanSupersedeWinsOverDedup(t *testing.T) {
	f := setupNodeFixture(t)
	ctx := context.Background()

	// Receiver holds two rows: target path has content Y (from this
	// peer at an earlier shared run), and dedup-source has content X.
	// Initiator wants target path to become X.
	bodyTarget := []byte("old-content-Y")
	bodySource := []byte("dedup-content-X")
	targetAbs := filepath.Join(f.recvVol.Path, "target.jpg")
	sourceAbs := filepath.Join(f.recvVol.Path, "elsewhere.jpg")
	if err := os.WriteFile(targetAbs, bodyTarget, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sourceAbs, bodySource, 0o644); err != nil {
		t.Fatal(err)
	}
	digestTarget := hashFile(t, targetAbs)
	digestSource := hashFile(t, sourceAbs)

	v, err := f.recvStore.GetOrCreateVolume(ctx, f.recvVol.Path)
	if err != nil {
		t.Fatalf("GetOrCreateVolume: %v", err)
	}

	initSelf, _ := f.initStore.GetSelfNode(ctx)
	peer, err := f.recvStore.GetOrCreatePeerNode(ctx, initSelf.Name, "peer://"+initSelf.Name, false)
	if err != nil {
		t.Fatalf("GetOrCreatePeerNode: %v", err)
	}
	priorRunID, err := f.recvStore.BeginPeerSyncRun(ctx, v.ID, peer.ID, 1, initSelf.Name)
	if err != nil {
		t.Fatalf("BeginPeerSyncRun: %v", err)
	}
	if err := f.recvStore.Upsert(ctx, store.FileRow{
		VolumeID: v.ID, Path: "target.jpg", Blake3: digestTarget,
		SizeBytes: int64(len(bodyTarget)), MtimeNs: 1, Status: store.StatusPresent,
		FirstSeenRunID: priorRunID, LastSeenRunID: priorRunID, IndexedAtNs: 1,
	}, &store.Provenance{NodeID: peer.ID, RunID: priorRunID}); err != nil {
		t.Fatalf("seed target row: %v", err)
	}
	if err := f.recvStore.Upsert(ctx, store.FileRow{
		VolumeID: v.ID, Path: "elsewhere.jpg", Blake3: digestSource,
		SizeBytes: int64(len(bodySource)), MtimeNs: 1, Status: store.StatusPresent,
		FirstSeenRunID: priorRunID, LastSeenRunID: priorRunID, IndexedAtNs: 1,
	}, &store.Provenance{NodeID: peer.ID, RunID: priorRunID}); err != nil {
		t.Fatalf("seed source row: %v", err)
	}
	if err := f.recvStore.UpsertPeerSyncState(ctx, v.ID, peer.ID, 1); err != nil {
		t.Fatalf("UpsertPeerSyncState: %v", err)
	}
	if err := f.recvStore.FinishRun(ctx, priorRunID, store.RunStatusSuccess, "", 2); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	client := newNodeClient(f.node)
	begin, err := client.begin(ctx, syncproto.BeginRequest{
		ProtocolVersion:   syncproto.ProtocolVersion,
		Volume:            f.recvVol.Name,
		InitiatorNodeName: initSelf.Name,
		InitiatorRunID:    99,
	})
	if err != nil {
		t.Fatalf("/begin: %v", err)
	}
	t.Cleanup(func() {
		_ = client.close(ctx, syncproto.CloseRequest{
			ReceiverRunID: begin.ReceiverRunID,
			Status:        store.RunStatusFailed,
		})
	})

	plan, err := client.plan(ctx, syncproto.PlanRequest{
		ReceiverRunID: begin.ReceiverRunID,
		Entries: []syncproto.IndexEntry{
			{Path: "target.jpg", Blake3Hex: hex.EncodeToString(digestSource), SizeBytes: int64(len(bodySource)), MtimeNs: 1, Agreed: hex.EncodeToString(digestTarget)},
		},
	})
	if err != nil {
		t.Fatalf("/plan: %v", err)
	}
	if d := plan.Dispositions[0]; d.Disposition != syncproto.DispositionSupersede {
		t.Fatalf("Disposition = %q, want %q (the path comes first)", d.Disposition, syncproto.DispositionSupersede)
	}
	if plan.Dispositions[0].CopyFromPath != "" {
		t.Fatalf("CopyFromPath = %q, want empty (no dedup for non-missing path)", plan.Dispositions[0].CopyFromPath)
	}
}

// markFolder leaves the marker an index run leaves.
func markFolder(t *testing.T, vol *config.Volume) {
	t.Helper()
	if err := volmark.Write(vol.Path, volmark.Marker{Volume: vol.Name}); err != nil {
		t.Fatal(err)
	}
}

// hashFile is a small test helper that re-hashes a file on disk with
// BLAKE3 so tests can refer to the digest of fixture content without
// hard-coding hex constants.
func hashFile(t *testing.T, abs string) []byte {
	t.Helper()
	data, err := os.ReadFile(abs)
	if err != nil {
		t.Fatalf("read %s: %v", abs, err)
	}
	h := blake3.New()
	if _, err := h.Write(data); err != nil {
		t.Fatalf("hash %s: %v", abs, err)
	}
	return h.Sum(nil)
}

// TestNodeSyncCopyFromExistingPreservesOutOfBandFile covers issue #62.
// When classify decides CopyFromExisting based on the index alone, an
// out-of-band file at the destination path on disk (no index row, so
// classify can't see it) used to be silently overwritten by the
// pre-stage's os.Rename. The pre-stage must now move the prior bytes
// to .squirrel-history/run-<receiverRunID>/<path>/ before
// materialising the dedup'd content, mirroring preMoveSupersedes.
func TestNodeSyncCopyFromExistingPreservesOutOfBandFile(t *testing.T) {
	f := setupNodeFixture(t)
	ctx := context.Background()

	// Step 1: round-trip a file so the receiver has an indexed
	// `a.jpg` whose blake3 will satisfy the CopyFromExisting branch.
	body := []byte("the dedup-source bytes")
	original := filepath.Join(f.initVol.Path, "a.jpg")
	if err := os.WriteFile(original, body, 0o644); err != nil {
		t.Fatal(err)
	}
	f.indexInitiator(t)
	if _, err := SyncNode(ctx, f.initStore, f.initVol, f.node, Options{}); err != nil {
		t.Fatalf("seed SyncNode: %v", err)
	}

	// Step 2: rename on the initiator and re-index, so round 2 will
	// classify pets/a.jpg as CopyFromExisting on the receiver.
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	renamed := filepath.Join(f.initVol.Path, "pets", "a.jpg")
	if err := os.MkdirAll(filepath.Dir(renamed), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(renamed, body, 0o644); err != nil {
		t.Fatal(err)
	}
	f.indexInitiator(t)

	// Step 3: plant an out-of-band file at the receiver's
	// pets/a.jpg — exactly the bug scenario. No index row exists
	// for it (we never indexed the receiver), so classify decides
	// CopyFromExisting in good faith.
	priorBytes := []byte("user wrote this directly via the NAS web UI")
	recvNew := filepath.Join(f.recvVol.Path, "pets", "a.jpg")
	if err := os.MkdirAll(filepath.Dir(recvNew), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recvNew, priorBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := SyncNode(ctx, f.initStore, f.initVol, f.node, Options{})
	if err != nil {
		t.Fatalf("dedup SyncNode: %v", err)
	}
	if rep.Status != store.RunStatusSuccess {
		t.Fatalf("Status = %q, want success: %+v", rep.Status, rep)
	}

	// Initiator's dedup'd bytes are live at pets/a.jpg.
	got, err := os.ReadFile(recvNew)
	if err != nil {
		t.Fatalf("read receiver pets/a.jpg: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("pets/a.jpg content = %q, want dedup-source bytes", got)
	}

	// The out-of-band bytes survive at
	// .squirrel-history/run-<receiverRunID>/pets/a.jpg. The receiver
	// run id isn't part of the report so glob the run-* directories
	// and check there's exactly one history entry with our prior
	// bytes.
	histRoot := filepath.Join(f.recvVol.Path, ".squirrel-history")
	matches, err := filepath.Glob(filepath.Join(histRoot, "run-*", "pets", "a.jpg"))
	if err != nil {
		t.Fatalf("glob history: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("history glob = %d match(es) under %s, want exactly 1: %+v", len(matches), histRoot, matches)
	}
	preserved, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read history copy %s: %v", matches[0], err)
	}
	if !bytes.Equal(preserved, priorBytes) {
		t.Fatalf("history copy = %q, want %q", preserved, priorBytes)
	}
}
