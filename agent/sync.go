package agent

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// HistoryDirName mirrors sync.HistoryDirName at the agent side — the
// reserved directory at the volume root where pre-supersede moves
// stage prior bytes. Duplicated here because the sync package's tests
// import agent, so agent cannot import sync.
const HistoryDirName = ".squirrel-history"

// ConflictsDirName mirrors sync.ConflictsDirName, the reserved directory in
// which earlier versions put one of two conflicting files.
const ConflictsDirName = ".squirrel-conflicts"

// RestoreHistoryDirName, IndexDirName and StagingDirName mirror their sync
// package namesakes at the agent side (duplicated for the same reason as
// HistoryDirName). Of these the receiver writes into the staging directory
// alone, but a peer's wire path can name any of them; the path validators
// reject them so the initiator-side reserved filter (sync.isReservedSyncPath /
// isReservedFolderPath) and the receiver allow-list cover the same five
// names. A wire path under
// .squirrel-restore-history could otherwise overwrite the receiver's
// only pre-restore backup.
const (
	RestoreHistoryDirName = ".squirrel-restore-history"
	IndexDirName          = ".squirrel-index"
	StagingDirName        = index.StagingDirName
)

// maxPlanBodyBytes caps a decoded request body. decodeJSON applies it to
// every sync endpoint's body (begin/plan/verify/close/durability); plan
// bodies are the largest, carrying one IndexEntry per differing file at a
// few hundred bytes each, so 256 MiB is a generous ceiling for even a
// full-volume flat plan while still refusing the unbounded body a
// token-holding peer could otherwise stream to OOM the agent (#110c). A
// var so tests can drive the boundary without a 256 MiB payload.
var maxPlanBodyBytes int64 = 256 << 20

// maxPlanEntries caps len(PlanRequest.Entries) so a single /plan can't
// pin an unbounded slice in memory even within the byte ceiling. One
// million entries is far above any realistic differing-folder slice the
// Merkle walk produces and still bounds the worst case.
var maxPlanEntries = 1 << 20

// peerSyncRouter holds per-server state shared by all peer-sync
// endpoints: the folder locks of the sessions (one in-flight session per
// volume) and the session table (transient state between /begin and
// /close, keyed by receiver_run_id).
// The volume set is deliberately not a field: it is read from the server's
// live config per request, so an operator adding a volume to config gets a
// receiver that hosts it without a restart (#204). The lock map is not — an
// in-flight session's lock must outlive any reload — and a session captures
// its *config.Volume at /begin, so one sync run always sees one policy.
type peerSyncRouter struct {
	srv *Server
	// silenceLimit is silentSessionLimit, shortened by tests.
	silenceLimit time.Duration
	mu           sync.Mutex
	locks        map[int64]io.Closer    // volume_id → folder lock
	sessions     map[int64]*peerSession // receiver_run_id → state
}

// peerSession captures everything one in-flight sync run carries
// between the four endpoint calls. Lives in memory; agent restart
// drops all in-flight sessions (acceptable for v1 — the next sync
// replans from scratch).
type peerSession struct {
	receiverRunID int64
	volume        *config.Volume
	volumeID      int64
	peerNodeID    int64
	// initiatorNodeName is the caller identity declared at /begin,
	// recorded so a later phase call is bound back to the node that
	// opened the session. enterSession compares it against the caller's
	// authenticated identity when per-peer tokens make one recoverable
	// (#110a); a shared-token caller carries no identity (#110d) and the
	// comparison is skipped.
	initiatorNodeName string
	correlatedRunID   int64
	// dispositions stores the receiver's verdict per path so /verify
	// and /close can rehash and commit without re-running the diff.
	dispositions map[string]*sessionEntry
	// calls counts the requests at work on the session. /close waits on it,
	// so none of them writes after the session has committed.
	calls sync.WaitGroup
	// active is the same count, and idleSince when it last fell to zero, both
	// guarded by peerSyncRouter.mu for the abandoned-session check.
	active    int
	idleSince time.Time
	// endReason is the run's error text when the receiver ends the session.
	endReason string
	// placeMu makes the look at a destination, what is kept of it, the rename
	// onto it and its row one step among the uploads of the session. It guards
	// landed: the paths whose rows list what this session delivered.
	placeMu sync.Mutex
	landed  map[string]struct{}
	// deleted has the content of each file this session deleted, in hexadecimal, and
	// where the history has it.
	deleted map[string]string
	// deletions counts those files.
	deletions int
}

// freeHistoryPath makes the folders for rel in this run's history and returns
// where it goes: in run-<id>/, or the first of run-<id>-2/, run-<id>-3/ that
// holds nothing there, as an index made anew counts its runs from 1 again.
func (sess *peerSession) freeHistoryPath(rel string) (string, error) {
	history := filepath.Join(sess.volume.Path, HistoryDirName)
	if err := os.MkdirAll(history, 0o755); err != nil {
		return "", err
	}
	run := filepath.Join(history, "run-"+strconv.FormatInt(sess.receiverRunID, 10))
	for dir, n := run, 2; ; dir, n = run+"-"+strconv.Itoa(n), n+1 {
		free := filepath.Join(dir, rel)
		err := os.MkdirAll(filepath.Dir(free), 0o755)
		if err == nil {
			_, err = os.Lstat(free)
		}
		switch {
		case errors.Is(err, os.ErrNotExist):
			return free, nil
		case err != nil && !errors.Is(err, syscall.ENOTDIR):
			return "", err
		}
	}
}

// sessionEntry is one path's state across the session: the
// initiator's claim from /plan, used at /verify (to know what hash
// to compare on-disk bytes against) and at /close (to construct the
// new file row).
type sessionEntry struct {
	disposition string
	blake3      []byte
	size        int64
	mtimeNs     int64
	// agreed is the version of the path which the initiator last had in common
	// with this machine, nil where it knows none, and agreedDeleted is set where it
	// put the file back at a path it knows as deleted.
	agreed        []byte
	agreedDeleted bool
	// originNode + originRun are the content's global origin
	// coordinate as declared on the wire (node name + origin-space
	// run id), recorded verbatim on the contents row as the file lands.
	// Both empty when the initiator predates the origin exchange; that
	// then falls back to attributing the content to the initiator at
	// its declared sync run.
	originNode string
	originRun  int64
	// priorRow is the live row at this path which a supersede replaces.
	priorRow *store.FileRow
	// keptAs is the path at which a conflict keeps the initiator's version.
	keptAs string
	// copyFromPath is the volume-relative path whose bytes were
	// copied to satisfy a CopyFromExisting disposition. Stamped by
	// classify, consumed by preStageCopyFromExisting, and echoed onto
	// the /plan response. Cleared if pre-stage downgrades the entry
	// to Transfer (e.g., the source file vanished between the index
	// observation and the sync).
	copyFromPath string
	// blocked says why the path cannot be written, for a blocked entry.
	blocked error
}

func newPeerSyncRouter(srv *Server) *peerSyncRouter {
	return &peerSyncRouter{
		srv:          srv,
		silenceLimit: silentSessionLimit,
		locks:        make(map[int64]io.Closer),
		sessions:     make(map[int64]*peerSession),
	}
}

// register attaches the /v1/sync/* routes to mux. Health and the
// placeholder /v1/plan stay where buildHandler put them; this
// function is the only place new routes land.
func (r *peerSyncRouter) register(mux *http.ServeMux) {
	mux.Handle("POST /v1/sync/begin", r.srv.requireBearer(http.HandlerFunc(r.handleBegin)))
	mux.Handle("POST /v1/sync/plan", r.srv.requireBearer(http.HandlerFunc(r.handlePlan)))
	mux.Handle("POST /v1/sync/plan-folders", r.srv.requireBearer(http.HandlerFunc(r.handlePlanFolders)))
	mux.Handle("PUT /v1/sync/content/{run}/{blake3}", r.srv.requireBearer(http.HandlerFunc(r.handlePutContent)))
	mux.Handle("POST /v1/sync/verify", r.srv.requireBearer(http.HandlerFunc(r.handleVerify)))
	mux.Handle("POST /v1/sync/close", r.srv.requireBearer(http.HandlerFunc(r.handleClose)))
	mux.Handle("POST /v1/sync/durability", r.srv.requireBearer(http.HandlerFunc(r.handleDurability)))
	mux.Handle("POST /v1/sync/held", r.srv.requireBearer(http.HandlerFunc(r.handleHeld)))
	mux.Handle("POST /v1/sync/files", r.srv.requireBearer(http.HandlerFunc(r.handleFiles)))
	mux.Handle("POST /v1/sync/fetch", r.srv.requireBearer(http.HandlerFunc(r.handleFetch)))
}

// acquireVolumeLock takes the lock of the volume's folder or returns false. The
// caller must release on every exit path (success and error).
func (r *peerSyncRouter) acquireVolumeLock(volumeID int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lockFolderLocked(volumeID)
}

// lockFolderLocked is acquireVolumeLock for a caller that holds mu.
func (r *peerSyncRouter) lockFolderLocked(volumeID int64) bool {
	if r.locks[volumeID] != nil {
		return false
	}
	lock, err := r.srv.store.LockVolume(volumeID)
	if err != nil {
		if !errors.Is(err, store.ErrVolumeLocked) {
			r.srv.cfg.Logger.Warn("sync.folder.lock_failed", "volume_id", volumeID, "err", err.Error())
		}
		return false
	}
	r.locks[volumeID] = lock
	return true
}

func (r *peerSyncRouter) releaseVolumeLock(volumeID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if lock := r.locks[volumeID]; lock != nil {
		_ = lock.Close()
		delete(r.locks, volumeID)
	}
}

func (r *peerSyncRouter) storeSession(s *peerSession) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s.idleSince = time.Now()
	r.sessions[s.receiverRunID] = s
}

// takeSession resolves and removes the session for receiverRunID,
// binding it to the caller the same way enterSession does: a non-empty
// callerNode that doesn't match the begin-recorded initiator leaves the
// session in place and returns errSessionCallerMismatch, so a foreign
// token-holder cannot /close (and thereby abort) another node's session.
// ok is false when no session exists.
func (r *peerSyncRouter) takeSession(receiverRunID int64, callerNode string) (sess *peerSession, ok bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sess, ok = r.sessions[receiverRunID]
	if !ok {
		return nil, false, nil
	}
	if callerNode != "" && callerNode != sess.initiatorNodeName {
		return nil, true, errSessionCallerMismatch
	}
	delete(r.sessions, receiverRunID)
	return sess, true, nil
}

// errSessionCallerMismatch is returned when a phase call presents a
// caller identity that differs from the node that opened the session.
var errSessionCallerMismatch = errors.New("caller node does not own this session")

// enterSession resolves the session for receiverRunID, binds it to the caller
// and counts a call at work on it, under the same lock the session is removed
// with: /close waits for the call, the abandoned-session check leaves the session
// alone, or the call finds no session. The caller must call leaveSession.
//
// A non-empty callerNode must equal the initiator name
// recorded at /begin, so a node authenticated as one identity cannot
// drive another node's in-flight session (#110a). callerNode is "" for a
// shared-token caller (no recoverable identity, #110d); the comparison
// then yields verbatim, leaving the session unbound for that caller. This
// is the single place the binding is enforced. ok is false when no
// session exists; err is non-nil only on a caller mismatch.
func (r *peerSyncRouter) enterSession(receiverRunID int64, callerNode string) (sess *peerSession, ok bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sess, ok = r.sessions[receiverRunID]
	if !ok {
		return nil, false, nil
	}
	if callerNode != "" && callerNode != sess.initiatorNodeName {
		return nil, true, errSessionCallerMismatch
	}
	sess.active++
	sess.calls.Add(1)
	return sess, true, nil
}

func (r *peerSyncRouter) leaveSession(sess *peerSession) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sess.active--
	sess.idleSince = time.Now()
	sess.calls.Done()
}

// callerNodeContextKey types the request-context slot requireBearer
// stamps with the authenticated caller's node name.
type callerNodeContextKey struct{}

// withCallerNode returns req carrying node as its authenticated caller
// identity. An empty node (the shared-token case, which carries no
// recoverable identity) is stored verbatim so callerNodeName reads it
// back as "" and the session binding stays a no-op for that caller.
func withCallerNode(req *http.Request, node string) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), callerNodeContextKey{}, node))
}

// callerNodeName returns the authenticated initiator identity requireBearer
// stamped on the request, or "" when none is recoverable. A per-peer token
// resolves to its node name; the single shared token authenticates without
// an identity (#110d), so this returns "" and enterSession leaves the
// session unbound for that caller.
func callerNodeName(req *http.Request) string {
	node, _ := req.Context().Value(callerNodeContextKey{}).(string)
	return node
}

// handleBegin implements POST /v1/sync/begin. The handler is the
// thin HTTP shell over beginSession, which carries the actual flow.
func (r *peerSyncRouter) handleBegin(w http.ResponseWriter, req *http.Request) {
	var body syncproto.BeginRequest
	if err := decodeJSON(w, req, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	resp, status, err := r.beginSession(req.Context(), body, callerNodeName(req))
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// beginSession is the handler body in plain-function form so each
// failure mode pairs its error with the right HTTP status without
// burying the control flow in repeated writeError/return tuples.
// The lock is acquired before any DB row insertion that would need
// rollback on a later failure; releasing it lives in the per-phase
// guard.
func (r *peerSyncRouter) beginSession(ctx context.Context, body syncproto.BeginRequest, callerNode string) (syncproto.BeginResponse, int, error) {
	if body.Volume == "" || body.InitiatorNodeName == "" || body.InitiatorRunID == 0 {
		return syncproto.BeginResponse{}, http.StatusBadRequest, errors.New("volume, initiator_node_name, and initiator_run_id are required")
	}
	if callerNode != "" && callerNode != body.InitiatorNodeName {
		return syncproto.BeginResponse{}, http.StatusForbidden, fmt.Errorf("authenticated node %q may not open a session as %q", callerNode, body.InitiatorNodeName)
	}
	if err := requireProtocol(body.ProtocolVersion, body.InitiatorNodeName); err != nil {
		return syncproto.BeginResponse{}, http.StatusBadRequest, err
	}
	vol, ok := r.srv.live.Get().Volumes[body.Volume]
	if !ok {
		return syncproto.BeginResponse{}, http.StatusNotFound, fmt.Errorf("volume %q is not declared on this node", body.Volume)
	}
	v, err := r.ensureVolumeRow(ctx, body.Volume, vol.Path)
	if err != nil {
		return syncproto.BeginResponse{}, http.StatusInternalServerError, err
	}
	if err := r.refuseUsedRunNumber(ctx, v.ID, body.InitiatorNodeName, body.InitiatorRunID); err != nil {
		return syncproto.BeginResponse{}, http.StatusConflict, err
	}
	stale, ok := r.claimVolume(v.ID, body.InitiatorNodeName)
	if !ok {
		return syncproto.BeginResponse{}, http.StatusConflict, fmt.Errorf("volume %q already has an in-flight sync or an index run writing into it", body.Volume)
	}
	if stale != nil {
		r.endSession(context.WithoutCancel(ctx), stale, body.InitiatorNodeName+" started a new sync")
	}
	resp, status, err := r.finishBegin(ctx, body, vol, v)
	if err != nil {
		r.releaseVolumeLock(v.ID)
	}
	return resp, status, err
}

// refuseUsedRunNumber fails for a sender whose run number isn't above the last
// one shared with it: its files would be recorded under numbers used before.
func (r *peerSyncRouter) refuseUsedRunNumber(ctx context.Context, volumeID int64, node string, runID int64) error {
	peer, err := r.srv.store.GetNodeByName(ctx, node)
	if err != nil && !store.IsNotFound(err) {
		return err
	}
	state, err := r.srv.store.GetPeerSyncState(ctx, volumeID, peer.ID)
	if store.IsNotFound(err) || err == nil && runID > state.LastSharedRunID.Int64 {
		return nil
	}
	return cmp.Or(err, fmt.Errorf("run %d is not above run %d, the last one shared with node name %q. Either the index "+
		"on the sender was replaced by an older one: run `squirrel db backup --to <file>` and `squirrel db restore <file>` "+
		"there (on a rebuilt machine, `squirrel restore` every folder first). Or two machines use this node name",
		runID, state.LastSharedRunID.Int64, node))
}

// ensureVolumeRow looks up the volume by name on the receiver side
// and creates the row on first contact. The config-declared path is
// what we materialise; a subsequent `squirrel index` run on the
// receiver host refills the file rows from disk.
func (r *peerSyncRouter) ensureVolumeRow(ctx context.Context, name, absPath string) (store.Volume, error) {
	v, err := r.srv.store.GetVolumeByName(ctx, name)
	if err == nil {
		return v, nil
	}
	if !store.IsNotFound(err) {
		return store.Volume{}, fmt.Errorf("lookup volume: %w", err)
	}
	created, err := r.srv.store.CreateVolume(ctx, name, absPath)
	if err != nil {
		return store.Volume{}, fmt.Errorf("create volume row: %w", err)
	}
	return created, nil
}

// finishBegin runs the post-lock steps: peer/self lookup, runs-row
// insertion, in-memory session registration. The caller releases the
// volume lock on any non-nil error.
func (r *peerSyncRouter) finishBegin(ctx context.Context, body syncproto.BeginRequest, vol *config.Volume, v store.Volume) (syncproto.BeginResponse, int, error) {
	peer, err := r.srv.store.GetOrCreatePeerNode(ctx, body.InitiatorNodeName, peerEndpoint(body), false)
	if err != nil {
		return syncproto.BeginResponse{}, http.StatusConflict, err
	}
	self, err := r.srv.store.GetSelfNode(ctx)
	if err != nil {
		return syncproto.BeginResponse{}, http.StatusInternalServerError, fmt.Errorf("look up self node: %w", err)
	}
	runID, err := r.srv.store.BeginPeerSyncRun(ctx, v.ID, peer.ID, body.InitiatorRunID, body.InitiatorNodeName)
	if err != nil {
		return syncproto.BeginResponse{}, http.StatusInternalServerError, fmt.Errorf("begin run: %w", err)
	}
	warnings, err := r.collectDriftWarnings(ctx, body.Volume, v.ID, peer.ID)
	if err != nil {
		return syncproto.BeginResponse{}, http.StatusInternalServerError, fmt.Errorf("collect drift warnings: %w", err)
	}
	r.storeSession(&peerSession{
		receiverRunID:     runID,
		volume:            vol,
		volumeID:          v.ID,
		peerNodeID:        peer.ID,
		initiatorNodeName: body.InitiatorNodeName,
		correlatedRunID:   body.InitiatorRunID,
		dispositions:      make(map[string]*sessionEntry),
	})
	return syncproto.BeginResponse{
		ReceiverRunID:    runID,
		ReceiverNodeName: self.Name,
		PendingWarnings:  warnings,
		ProtocolVersion:  syncproto.ProtocolVersion,
	}, http.StatusOK, nil
}

// collectDriftWarnings names each full index of the volume since the last
// successful sync with peerNodeID, or every one before the first, which found
// files damaged (see store.FileRow.DamagedInto) or gone. An edit is neither.
func (r *peerSyncRouter) collectDriftWarnings(ctx context.Context, volumeName string, volumeID, peerNodeID int64) ([]string, error) {
	state, err := r.srv.store.GetPeerSyncState(ctx, volumeID, peerNodeID)
	var sinceNs int64
	if err == nil {
		sinceNs = state.LastSyncedAtNs
	} else if !store.IsNotFound(err) {
		return nil, fmt.Errorf("peer_sync_state: %w", err)
	}
	runs, err := r.srv.store.ListDriftRunsSince(ctx, volumeID, sinceNs)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, run := range runs {
		damaged, err := r.srv.store.CountDamagedFilesByRun(ctx, run.ID)
		if err != nil {
			return nil, err
		}
		missing, err := r.srv.store.CountMissingFilesByRun(ctx, run.ID)
		if err != nil {
			return nil, err
		}
		if damaged > 0 || missing > 0 {
			out = append(out, fmt.Sprintf("%s run %d on volume %s: %d damaged, %d missing",
				run.Kind, run.ID, volumeName, damaged, missing))
		}
	}
	return out, nil
}

// requireProtocol refuses a peer that speaks another protocol version.
func requireProtocol(version int, node string) error {
	if version == syncproto.ProtocolVersion {
		return nil
	}
	return fmt.Errorf("%s speaks peer-sync protocol v%d and this machine v%d: install the same version of squirrel on both", node, version, syncproto.ProtocolVersion)
}

// peerEndpoint resolves the endpoint string to store on the peer
// nodes row at /begin. It always yields the stable name-derived
// "peer://<name>" placeholder rather than the wire-supplied
// InitiatorEndpoint: that field is unauthenticated, and binding it to a
// node row would let a peer point an arbitrary node-name's dial-back URL
// at an attacker address (latent until peer-initiated pulls land, an
// SSRF/redirect then). A real endpoint is bound only by operator
// configuration through the initiator-side GetOrCreatePeerNode upgrade.
func peerEndpoint(body syncproto.BeginRequest) string {
	return "peer://" + body.InitiatorNodeName
}

// handlePlan implements POST /v1/sync/plan: diff the initiator's index
// slice against the receiver's store and pre-move the supersede paths.
func (r *peerSyncRouter) handlePlan(w http.ResponseWriter, req *http.Request) {
	var body syncproto.PlanRequest
	if err := decodeJSON(w, req, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if n := max(len(body.Entries), len(body.Deletions)); n > maxPlanEntries {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("plan carries %d entries, exceeding the %d cap", n, maxPlanEntries))
		return
	}
	sess, ok, err := r.enterSession(body.ReceiverRunID, callerNodeName(req))
	if err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "no session for receiver_run_id")
		return
	}
	defer r.leaveSession(sess)
	ctx := req.Context()
	resp, err := r.deleteAndPlan(ctx, sess, body)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// deleteAndPlan deletes what the sender deleted, and then answers for its files.
func (r *peerSyncRouter) deleteAndPlan(ctx context.Context, sess *peerSession, body syncproto.PlanRequest) (syncproto.PlanResponse, error) {
	defer r.fillFolderHashes(ctx, sess.volumeID, sess.receiverRunID)
	deleted, err := r.deleteAll(ctx, sess, body.Deletions, body.DryRun)
	if err != nil {
		return syncproto.PlanResponse{}, err
	}
	resp, err := r.planSession(ctx, sess, body.Entries, body.DryRun)
	resp.Deletions = deleted
	return resp, err
}

// planSession answers what becomes of each entry, and makes room for those which
// will arrive. What a step has copied or moved stays, listed or in the history,
// when a later one fails, and an answer which a step has changed is the one sent.
func (r *peerSyncRouter) planSession(ctx context.Context, sess *peerSession, entries []syncproto.IndexEntry, dryRun bool) (syncproto.PlanResponse, error) {
	if err := r.classifyAll(ctx, sess, entries); err != nil {
		return syncproto.PlanResponse{}, err
	}
	defer r.fillFolderHashes(ctx, sess.volumeID, sess.receiverRunID)
	// The copies come before the moves, which can take their sources away.
	before := []planStep{r.clearTheWay, r.preStageCopyFromExisting, r.preMoveSupersedes}
	if dryRun {
		before = nil
	}
	for _, step := range before {
		if err := sess.pathByPath(ctx, step); err != nil {
			return syncproto.PlanResponse{}, fmt.Errorf("prepare the plan: %w", err)
		}
	}
	kept, err := r.keepBoth(ctx, sess, entries)
	if err != nil {
		return syncproto.PlanResponse{}, fmt.Errorf("name the conflicting versions: %w", err)
	}
	if !dryRun {
		if err := sess.pathByPath(ctx, r.preStageTransfers); err != nil {
			return syncproto.PlanResponse{}, fmt.Errorf("pre-stage transfers: %w", err)
		}
	}
	resp := syncproto.PlanResponse{Dispositions: make([]syncproto.PlanDisposition, 0, len(entries)+len(kept))}
	for _, e := range entries {
		resp.Dispositions = append(resp.Dispositions, sess.answer(e.Path))
	}
	for _, rel := range kept {
		resp.Dispositions = append(resp.Dispositions, sess.answer(rel))
	}
	return resp, nil
}

func (sess *peerSession) answer(rel string) syncproto.PlanDisposition {
	entry := sess.dispositions[rel]
	disposition := entry.disposition
	if disposition == dispositionBlocked {
		disposition = syncproto.DispositionTransfer
	}
	return syncproto.PlanDisposition{
		Path:         rel,
		Disposition:  disposition,
		Blake3Hex:    hex.EncodeToString(entry.blake3),
		CopyFromPath: entry.copyFromPath,
		KeptAs:       entry.keptAs,
	}
}

func (r *peerSyncRouter) classifyAll(ctx context.Context, sess *peerSession, entries []syncproto.IndexEntry) error {
	self, err := r.srv.store.GetSelfNode(ctx)
	if err != nil {
		return fmt.Errorf("look up self node: %w", err)
	}
	if err := validateContentSizes(entries); err != nil {
		return err
	}
	for _, e := range entries {
		entry, err := newSessionEntry(e)
		if err == nil {
			err = validateEntryOrigin(e, self.Name, sess.receiverRunID)
		}
		if err != nil {
			return fmt.Errorf("path %q: %w", e.Path, err)
		}
		if entry.disposition, err = r.classify(ctx, sess, e.Path, entry); err != nil {
			return fmt.Errorf("classify %q: %w", e.Path, err)
		}
		sess.dispositions[e.Path] = entry
	}
	return nil
}

func newSessionEntry(e syncproto.IndexEntry) (*sessionEntry, error) {
	if err := validateRelPath(e.Path); err != nil {
		return nil, err
	}
	digest, err := hex.DecodeString(e.Blake3Hex)
	if err != nil || len(digest) != 32 {
		return nil, fmt.Errorf("invalid blake3 hex %q", e.Blake3Hex)
	}
	agreed, err := hex.DecodeString(e.Agreed)
	if err != nil || len(agreed) != 32 && len(agreed) != 0 {
		return nil, fmt.Errorf("invalid blake3 hex %q of the agreed version", e.Agreed)
	}
	return &sessionEntry{
		blake3: digest, size: e.SizeBytes, mtimeNs: e.MtimeNs, agreed: agreed, agreedDeleted: e.AgreedDeleted,
		originNode: e.OriginNode, originRun: e.OriginRun,
	}, nil
}

// validateContentSizes refuses a plan that declares one digest at two
// sizes. Equal digests are equal bytes, and an upload is bounded by the
// one size its digest was declared at.
func validateContentSizes(entries []syncproto.IndexEntry) error {
	type declared struct {
		path string
		size int64
	}
	seen := make(map[string]declared, len(entries))
	for _, e := range entries {
		key := strings.ToLower(e.Blake3Hex)
		prior, ok := seen[key]
		if !ok {
			seen[key] = declared{path: e.Path, size: e.SizeBytes}
			continue
		}
		if prior.size != e.SizeBytes {
			return fmt.Errorf("content %s is declared as %d bytes at %q and %d bytes at %q",
				e.Blake3Hex, prior.size, prior.path, e.SizeBytes, e.Path)
		}
	}
	return nil
}

// handlePlanFolders implements POST /v1/sync/plan-folders: look up the
// receiver's folder rows for each requested path and return the
// (shallow, deep, direct children) tuple. The endpoint is the
// per-level building block of the initiator's Merkle walk; sessions
// negotiated below ProtocolVersionMerkleWalk should never reach it
// (the initiator wouldn't issue the request).
//
// validateRelPath isn't reused here because folder paths include the
// volume root "", which validateRelPath rejects. The folder-path
// rules are simpler — reject any traversal segment — and any path the
// receiver doesn't have surfaces via Present=false rather than as an
// error, so a stale initiator's request for a removed subtree doesn't
// abort the whole walk.
func (r *peerSyncRouter) handlePlanFolders(w http.ResponseWriter, req *http.Request) {
	var body syncproto.PlanFoldersRequest
	if err := decodeJSON(w, req, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sess, ok, err := r.enterSession(body.ReceiverRunID, callerNodeName(req))
	if err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "no session for receiver_run_id")
		return
	}
	defer r.leaveSession(sess)
	for _, p := range body.Paths {
		if err := validateFolderPath(p); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("path %q: %v", p, err))
			return
		}
	}
	resp, err := r.planFoldersSession(req.Context(), sess, body.Paths)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// planFoldersSession assembles the per-folder digest response for the
// requested paths. The response preserves request order so the
// initiator can positionally zip the two slices instead of rebuilding
// a map keyed by path.
func (r *peerSyncRouter) planFoldersSession(ctx context.Context, sess *peerSession, paths []string) (syncproto.PlanFoldersResponse, error) {
	out := syncproto.PlanFoldersResponse{Folders: make([]syncproto.FolderDigest, 0, len(paths))}
	for _, p := range paths {
		fd, err := r.folderDigest(ctx, sess.volumeID, p)
		if err != nil {
			return syncproto.PlanFoldersResponse{}, fmt.Errorf("folder %q: %w", p, err)
		}
		out.Folders = append(out.Folders, fd)
	}
	return out, nil
}

// folderDigest builds one FolderDigest for path. A path the receiver
// doesn't have (no subtree yet, or a subtree the receiver removed
// out-of-band) returns Present=false; the initiator's walk treats
// that as "every file under here needs /plan classification" without
// a special error case.
func (r *peerSyncRouter) folderDigest(ctx context.Context, volumeID int64, path string) (syncproto.FolderDigest, error) {
	folder, err := r.srv.store.GetFolderByPath(ctx, volumeID, path)
	if err != nil {
		if store.IsNotFound(err) {
			return syncproto.FolderDigest{Path: path, Present: false}, nil
		}
		return syncproto.FolderDigest{}, err
	}
	children, err := r.srv.store.ListChildFolders(ctx, folder.ID)
	if err != nil {
		return syncproto.FolderDigest{}, err
	}
	childDigests := make([]syncproto.ChildDigest, 0, len(children))
	for _, c := range children {
		childDigests = append(childDigests, syncproto.ChildDigest{
			Name:    c.Name(),
			DeepHex: hex.EncodeToString(c.DeepBlake3),
		})
	}
	return syncproto.FolderDigest{
		Path:       path,
		Present:    true,
		ShallowHex: hex.EncodeToString(folder.ShallowBlake3),
		DeepHex:    hex.EncodeToString(folder.DeepBlake3),
		Children:   childDigests,
	}, nil
}

// validateFolderPath is the looser sibling of validateRelPath:
// folder paths include the volume root (empty string), don't need to
// be nonempty, but still must not traverse outside the volume or
// land under a reserved subtree.
func validateFolderPath(p string) error {
	if strings.ContainsRune(p, 0) {
		return errors.New("path must not contain a NUL byte")
	}
	if p == "" {
		return nil
	}
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return errors.New("path must be relative")
	}
	cleaned := filepath.ToSlash(filepath.Clean(p))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return errors.New("path escapes the volume root")
	}
	if isReservedSyncDir(cleaned) {
		return errors.New("path is under a reserved sync directory")
	}
	return nil
}

// validateRelPath rejects wire paths that would escape the volume
// root once joined with filepath.Join (a malicious peer could
// otherwise have the receiver mv files into /etc or overwrite host
// files), or that would land under a reserved sync directory the
// receiver owns. The cleaner-and-prefix-check pattern catches
// "../escape", "a/../b/../etc/passwd", "//etc/passwd",
// and similar variants that filepath.Join itself would resolve to
// outside the root.
func validateRelPath(p string) error {
	if p == "" {
		return errors.New("path must not be empty")
	}
	if strings.ContainsRune(p, 0) {
		return errors.New("path must not contain a NUL byte")
	}
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return errors.New("path must be relative")
	}
	cleaned := filepath.ToSlash(filepath.Clean(p))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return errors.New("path escapes the volume root")
	}
	if isReservedSyncDir(cleaned) {
		return errors.New("path is under a reserved sync directory")
	}
	return nil
}

// isReservedSyncDir reports whether a cleaned, slash-separated path is
// one of the five reserved sync directories or lives under one. The
// allow-list matches the initiator-side filter
// (sync.isReservedSyncPath / isReservedFolderPath) so the receiver
// can't be made to write where the initiator would never publish —
// including .squirrel-restore-history, whose contents are the
// receiver's only pre-restore backup.
func isReservedSyncDir(cleaned string) bool {
	for _, dir := range []string{HistoryDirName, ConflictsDirName, RestoreHistoryDirName, IndexDirName, StagingDirName} {
		if cleaned == dir || strings.HasPrefix(cleaned, dir+"/") {
			return true
		}
	}
	return false
}

// validateEntryOrigin rejects malformed or self-attributed content-origin
// declarations at /plan so they never reach the /close commit: the pair
// must be set together, the run id must be a positive origin-space id, and
// the name must satisfy the node-name rule (it becomes a local nodes row
// on commit). An entry with neither field is a pre-origin-exchange
// initiator and is accepted.
//
// An origin naming the receiver's own self node is refused: a peer is
// never authoritative about the receiver's own introductions, so it must
// re-introduce locally with a NULL origin. selfRunCeiling bounds a
// self-named run to the receiver's latest allocated local run id (the
// run committing this session): a legitimate self introduction is a prior
// local run, so a self-named run beyond the ceiling is a forged
// origin-space coordinate that would poison the self component of the
// durability vector. Mirrors GetOrCreatePeerNode's self-name refusal.
func validateEntryOrigin(e syncproto.IndexEntry, selfName string, selfRunCeiling int64) error {
	if e.OriginNode == "" && e.OriginRun == 0 {
		return nil
	}
	if e.OriginNode == "" || e.OriginRun <= 0 {
		return fmt.Errorf("origin_node %q and origin_run %d must be set together with a positive run id", e.OriginNode, e.OriginRun)
	}
	if !store.ValidNodeName(e.OriginNode) {
		return fmt.Errorf("origin_node %q is not a valid node name", e.OriginNode)
	}
	if e.OriginNode == selfName {
		if e.OriginRun > selfRunCeiling {
			return fmt.Errorf("origin_run %d for the receiver's own node %q exceeds the latest local run id %d", e.OriginRun, selfName, selfRunCeiling)
		}
		return fmt.Errorf("origin_node %q is the receiver's own node; a peer must re-introduce locally with a NULL origin", selfName)
	}
	return nil
}

// preStageCopyFromExisting materialises every CopyFromExisting path
// locally by copying bytes from the entry's source path (the same
// volume, found by classify via a blake3-wide lookup). Each
// destination is written through a sibling tempfile + atomic rename
// so a crash mid pre-stage leaves no half-written live path.
//
// Hardlinks were deliberately rejected: an io.Copy yields an
// independent inode, so an editor (or web app) that later modifies one
// path does not propagate through shared metadata to the other. The
// trade-off — paying local write I/O once per deduped file — is the
// price of preserving the index's "paths are independent observations
// of content" invariant.
//
// When the source path is gone from disk or has other content (drift between the
// index observation and the sync) the entry is silently downgraded to
// Transfer: the response builder later picks up the corrected
// disposition, and the initiator uploads the bytes in the same
// /plan→/verify cycle.
func (r *peerSyncRouter) preStageCopyFromExisting(ctx context.Context, sess *peerSession, entries map[string]*sessionEntry) error {
	for relPath, entry := range entries {
		if entry.disposition != syncproto.DispositionCopyFromExisting {
			continue
		}
		srcAbs := filepath.Join(sess.volume.Path, entry.copyFromPath)
		dstAbs := filepath.Join(sess.volume.Path, relPath)
		// If an out-of-band file exists at dstAbs (no index row, so
		// classify decided CopyFromExisting in good faith), move it to
		// history before copyFileToPath's atomic os.Rename overwrites
		// the bytes silently. Mirrors preMoveSupersedes' contract: the
		// receiver owns the history move.
		if _, err := os.Lstat(dstAbs); err == nil {
			histDst, err := sess.freeHistoryPath(relPath)
			if err != nil {
				return fmt.Errorf("mkdir history for %s: %w", relPath, err)
			}
			// A concurrent unlink of dstAbs between Lstat and Rename leaves
			// nothing to preserve.
			if err := os.Rename(dstAbs, histDst); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("preserve out-of-band %s → %s: %w", relPath, histDst, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat dst %s: %w", relPath, err)
		}
		if err := copyFileToPath(srcAbs, dstAbs, sess.incomingDir(), entry.mtimeNs, entry.blake3, r.placeAt(ctx, sess, relPath)); err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, errSourceChanged) {
				entry.disposition = syncproto.DispositionTransfer
				entry.copyFromPath = ""
				continue
			}
			return fmt.Errorf("copy %s → %s: %w", entry.copyFromPath, relPath, err)
		}
	}
	return nil
}

// errSourceChanged marks a copy whose source has other content than asked for.
var errSourceChanged = errors.New("the source has other content by now")

// copyFileToPath copies srcAbs to dstAbs via a tempfile in the incoming
// folder + atomic rename. The destination inherits the source's file mode so a
// dedup'd file isn't surprisingly less readable than the original
// (os.CreateTemp produces 0o600, which would silently downgrade a
// 0o644 user file). The mtime is set to mtimeNs (the initiator's
// claim, zero means "don't touch") so a subsequent `squirrel index`
// run on the receiver doesn't trip its mtime heuristic and rehash the
// file for no reason. Returns os.ErrNotExist when srcAbs is missing
// so the caller can downgrade the disposition to Transfer, and errSourceChanged
// when the bytes read differ from a given want.
func copyFileToPath(srcAbs, dstAbs, incoming string, mtimeNs int64, want []byte, place placement) error {
	src, err := os.Open(srcAbs)
	if err != nil {
		return err
	}
	defer src.Close()
	srcInfo, err := src.Stat()
	if err != nil {
		return fmt.Errorf("stat source: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dstAbs), 0o755); err != nil {
		return fmt.Errorf("mkdir dest dir: %w", err)
	}
	tmp, err := createTemp(incoming, filepath.Dir(dstAbs), ".squirrel-copy-*")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	hasher := blake3.New()
	if _, err := io.Copy(io.MultiWriter(tmp, hasher), src); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("copy bytes: %w", err)
	}
	if want != nil && !bytesEqual(hasher.Sum(nil), want) {
		_ = tmp.Close()
		cleanup()
		return errSourceChanged
	}
	// Apply mode bits on the open fd before fsync so the inode-metadata
	// flush picks them up. chmod-after-close would persist a value the
	// fsync didn't cover; a crash after rename could then leave the
	// destination at CreateTemp's 0o600 instead of the source's mode.
	if err := tmp.Chmod(srcInfo.Mode().Perm()); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("chmod temp: %w", err)
	}
	// fsync before close+rename: a crash between os.Rename and the
	// kernel flushing data and inode pages would otherwise leave a
	// zero-byte file (or one with default metadata) at dstAbs even
	// though the rename succeeded.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("sync temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close temp: %w", err)
	}
	// mtime is set after close because stdlib has no Chtimes on an open
	// *os.File. A crash before the kernel persists the timestamp leaves
	// the file with the default mtime — the next `squirrel index` rehashes
	// it (acceptable cost), so we treat mtime as soft metadata here.
	if mtimeNs != 0 {
		t := time.Unix(0, mtimeNs)
		if err := os.Chtimes(tmpPath, t, t); err != nil {
			cleanup()
			return fmt.Errorf("set mtime: %w", err)
		}
	}
	if err := publishTemp(tmpPath, dstAbs, mtimeNs, place); err != nil {
		cleanup()
		return err
	}
	return nil
}

// preMoveSupersedes moves what this machine has at the path of every superseded
// entry to the history. It reads each file first: one edited here since the last
// index run is listed as it is now and becomes a conflict.
func (r *peerSyncRouter) preMoveSupersedes(ctx context.Context, sess *peerSession, entries map[string]*sessionEntry) error {
	ctx = context.WithoutCancel(ctx)
	for path, entry := range entries {
		if entry.disposition != syncproto.DispositionSupersede {
			continue
		}
		found, err := readSource(filepath.Join(sess.volume.Path, path), entry.priorRow.Blake3)
		if err != nil {
			return fmt.Errorf("re-hash %s: %w", path, err)
		}
		if !found.drifted || entry.priorRow.DamagedInto(found.digest, found.size, found.mtimeNs) {
			if _, err := r.moveToHistory(ctx, sess, path, found); err != nil {
				return err
			}
			continue
		}
		if err := r.srv.store.RecordArrival(ctx, sess.foundRow(path, found), nil); err != nil {
			return fmt.Errorf("list the edit of %s: %w", path, err)
		}
		entry.disposition = syncproto.DispositionConflict
		if bytesEqual(found.digest, entry.blake3) {
			entry.disposition = syncproto.DispositionAlreadyCorrect
		}
	}
	return nil
}

// unlistAndMove takes path out of the index's live set and then moves its file
// to dstAbs; a file that has left the disk counts as moved. The index goes
// first so that, however a sync ends, it lists no file that is gone: a later
// sync of the same content would take such a row as already correct. A file
// whose move fails is listed again.
func (r *peerSyncRouter) unlistAndMove(ctx context.Context, sess *peerSession, path, dstAbs string) error {
	listed, lookup := r.srv.store.GetByPath(ctx, sess.volumeID, path)
	if lookup != nil && !store.IsNotFound(lookup) {
		return fmt.Errorf("look up %s: %w", path, lookup)
	}
	if err := r.srv.store.SupersedeLivePath(ctx, sess.volumeID, sess.receiverRunID, path); err != nil {
		return fmt.Errorf("take %s out of the index: %w", path, err)
	}
	srcAbs := filepath.Join(sess.volume.Path, path)
	err := os.Rename(srcAbs, dstAbs)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if lookup == nil {
		listed.LastSeenRunID = sess.receiverRunID
		if failed := r.srv.store.RecordArrival(ctx, listed, nil); failed != nil {
			return fmt.Errorf("list %s again: %w", path, failed)
		}
	}
	return fmt.Errorf("rename %s → %s: %w", srcAbs, dstAbs, err)
}

// preStageTransfers preserves out-of-band bytes that an upload is about
// to replace at a Transfer destination. classify chose Transfer because
// the receiver has no live (present) index row at the path, yet a
// regular file can still exist there (dropped in by a web app, scp, or
// created since the last index). Without this move the upload's rename
// would destroy those bytes with no history. The guard mirrors the one
// preStageCopyFromExisting applies to its own destinations: Lstat,
// then move any regular file into .squirrel-history/run-<receiverRunID>/.
//
// This is a move-only pass: the initiator uploads the bytes after /plan
// returns. Files already moved stay under run-<id>/, recoverable by the
// operator.
func (r *peerSyncRouter) preStageTransfers(_ context.Context, sess *peerSession, entries map[string]*sessionEntry) error {
	for relPath, entry := range entries {
		if entry.disposition != syncproto.DispositionTransfer {
			continue
		}
		dstAbs := filepath.Join(sess.volume.Path, relPath)
		info, err := os.Lstat(dstAbs)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("stat transfer dst %s: %w", relPath, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		histDst, err := sess.freeHistoryPath(relPath)
		if err != nil {
			return fmt.Errorf("mkdir history for %s: %w", relPath, err)
		}
		if err := os.Rename(dstAbs, histDst); err != nil {
			// Tolerate a concurrent unlink between Lstat and Rename: the
			// file we wanted to preserve is gone, so the Transfer can
			// proceed against the now-empty destination. Mirrors the same
			// race handling in preStageCopyFromExisting and preMoveSupersedes.
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("preserve out-of-band %s → %s: %w", relPath, histDst, err)
		}
	}
	return nil
}

// handleVerify implements POST /v1/sync/verify.
func (r *peerSyncRouter) handleVerify(w http.ResponseWriter, req *http.Request) {
	var body syncproto.VerifyRequest
	if err := decodeJSON(w, req, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sess, ok, err := r.enterSession(body.ReceiverRunID, callerNodeName(req))
	if err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "no session for receiver_run_id")
		return
	}
	defer r.leaveSession(sess)
	resp, err := r.verifySession(sess, body.Paths)
	if err == nil {
		failing := slices.Clone(resp.Missing)
		for _, m := range resp.Mismatched {
			failing = append(failing, m.Path)
		}
		err = r.settle(context.WithoutCancel(req.Context()), sess, failing)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// verifySession re-hashes every path the receiver expects bytes at
// post-pre-stage (transfer + supersede + copy-from-existing)
// and returns the reconciliation report. When scope is nil/empty the
// full set is checked; non-empty narrows to those paths (used by
// initiator-driven retry).
func (r *peerSyncRouter) verifySession(sess *peerSession, scope []string) (syncproto.VerifyResponse, error) {
	resp := syncproto.VerifyResponse{}
	paths := scope
	if len(paths) == 0 {
		for p, e := range sess.dispositions {
			if materializesAtPath(e.disposition) {
				paths = append(paths, p)
			}
		}
	}
	for _, p := range paths {
		entry, ok := sess.dispositions[p]
		if !ok {
			resp.Unexpected = append(resp.Unexpected, p)
			continue
		}
		abs := filepath.Join(sess.volume.Path, p)
		actual, err := hashOnDisk(abs)
		if err != nil || entry.blocked != nil {
			if entry.blocked != nil || errors.Is(err, os.ErrNotExist) {
				resp.Missing = append(resp.Missing, p)
				continue
			}
			return syncproto.VerifyResponse{}, fmt.Errorf("hash %s: %w", p, err)
		}
		if bytesEqual(actual, entry.blake3) {
			resp.Matched = append(resp.Matched, p)
			continue
		}
		resp.Mismatched = append(resp.Mismatched, syncproto.VerifyMismatch{
			Path:        p,
			ExpectedHex: hex.EncodeToString(entry.blake3),
			ActualHex:   hex.EncodeToString(actual),
		})
	}
	return resp, nil
}

// hashOnDisk is the BLAKE3 of the file at abs.
func hashOnDisk(abs string) ([]byte, error) {
	found, err := readFound(abs)
	return found.digest, err
}

// foundFile is what stands at a path of the volume right now.
type foundFile struct {
	digest  []byte
	size    int64
	mtimeNs int64
	// missing means that nothing is there, and drifted that the content is
	// another than the index has.
	missing bool
	drifted bool
}

// readFound reads the file at abs once. Its size is that of the bytes read.
func readFound(abs string) (foundFile, error) {
	f, err := os.Open(abs)
	if err != nil {
		return foundFile{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return foundFile{}, err
	}
	h := blake3.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return foundFile{}, err
	}
	return foundFile{digest: h.Sum(nil), size: n, mtimeNs: info.ModTime().UnixNano()}, nil
}

// readSource is readFound for a file about to be moved, whose content the index
// has as expected.
func readSource(abs string, expected []byte) (foundFile, error) {
	found, err := readFound(abs)
	if errors.Is(err, os.ErrNotExist) {
		return foundFile{missing: true}, nil
	}
	found.drifted = !bytesEqual(found.digest, expected)
	return found, err
}

// handleClose implements POST /v1/sync/close.
func (r *peerSyncRouter) handleClose(w http.ResponseWriter, req *http.Request) {
	var body syncproto.CloseRequest
	if err := decodeJSON(w, req, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sess, ok, err := r.takeSession(body.ReceiverRunID, callerNodeName(req))
	if err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "no session for receiver_run_id")
		return
	}
	defer r.release(sess)
	sess.calls.Wait()

	ctx := context.WithoutCancel(req.Context())
	committed, err := r.closeSession(ctx, sess, body.Status, body.FailedPaths)
	if err != nil {
		r.finalizeFailedClose(ctx, sess.receiverRunID, committed, err)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, syncproto.CloseResponse{
		ReceiverRunID: sess.receiverRunID,
		Committed:     committed,
	})
}

// finalizeFailedClose records the receiver-side failure when
// closeSession returns an error. closeSession may have already moved
// the run row to a terminal status before failing on a later step (its
// FinishRun commits, then peer_sync_state advance fails); in that case
// FinishRun here returns ErrAlreadyFinished and we log only, leaving the
// first terminal write — the true audit record — intact rather than
// rewriting it. Any other FinishRun error is logged too: the close is
// already failing, and the run row's stuck-'running' state is the worse
// outcome the caller surfaces, so there's nothing to return through.
func (r *peerSyncRouter) finalizeFailedClose(ctx context.Context, runID int64, committed int, cause error) {
	err := r.srv.store.FinishRunChanged(ctx, runID, store.RunStatusFailed, cause.Error(),
		int64(committed), int64(committed))
	if err == nil {
		return
	}
	if errors.Is(err, store.ErrAlreadyFinished) {
		r.srv.cfg.Logger.Info("sync.close.already_finished",
			"run_id", runID, "cause", cause.Error())
		return
	}
	r.srv.cfg.Logger.Error("sync.close.finish_failed",
		"run_id", runID, "err", err.Error(), "cause", cause.Error())
}

// closeSession settles the files which arrived, all of them for a failed
// session and else those the sender names as failed, advances the watermark on
// success, and finalises the receiver-side runs row. It returns the number of
// files which arrived and are listed as sent.
func (r *peerSyncRouter) closeSession(ctx context.Context, sess *peerSession, status string, failedPaths []string) (int, error) {
	if status == store.RunStatusFailed {
		failedPaths = slices.Collect(maps.Keys(sess.landed))
	}
	err := r.settle(ctx, sess, failedPaths)
	committed := len(sess.landed)
	r.fillFolderHashes(ctx, sess.volumeID, sess.receiverRunID)
	if err != nil {
		return committed, err
	}
	finishStatus := status
	if finishStatus != store.RunStatusSuccess && finishStatus != store.RunStatusPartial && finishStatus != store.RunStatusFailed {
		finishStatus = store.RunStatusPartial
	}
	// committed is both counts on the receiver side: every file counted is a
	// path whose content this session changed locally, so a session that
	// delivered and deleted nothing reads as the no-op it is (#182).
	changed := int64(committed + sess.deletions)
	if err := r.srv.store.FinishRunChanged(ctx, sess.receiverRunID, finishStatus, sess.endReason, changed, changed); err != nil {
		return committed, fmt.Errorf("finish run: %w", err)
	}
	if status == store.RunStatusSuccess {
		if err := r.srv.store.UpsertPeerSyncState(ctx, sess.volumeID, sess.peerNodeID, sess.correlatedRunID); err != nil {
			return committed, fmt.Errorf("advance peer_sync_state: %w", err)
		}
	}
	return committed, nil
}

// decodeJSON parses the request body with strict field handling so
// initiator typos surface as 400 rather than as a silently-ignored
// field. The body is wrapped in http.MaxBytesReader at maxPlanBodyBytes
// so a token-holding peer can't OOM the agent with one huge body
// (#110c); a body over the cap surfaces as a decode error the handler
// returns as 400.
func decodeJSON(w http.ResponseWriter, req *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxPlanBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("decode body: %w", err)
	}
	return nil
}

// materializesAtPath reports whether the receiver expects bytes at the
// path once pre-stage finishes: uploaded by the initiator for
// transfer/supersede, copied locally for copy-from-existing.
// Verify uses it to pick which paths to re-hash, close to pick which
// paths warrant a new live row, and the content endpoint to pick which
// paths an upload may satisfy — copy-from-existing included, so a retry
// can repair a local copy that failed or vanished.
func materializesAtPath(disposition string) bool {
	switch disposition {
	case syncproto.DispositionTransfer,
		syncproto.DispositionSupersede,
		syncproto.DispositionCopyFromExisting,
		dispositionBlocked:
		return true
	}
	return false
}

// bytesEqual is bytes.Equal in disguise; declaring it locally lets the
// package avoid the extra import in a file that does little else with
// raw bytes.
func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
