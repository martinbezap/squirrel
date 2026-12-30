package sync

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// nodeSyncRetries is the upper bound on per-run retry attempts after a
// verify mismatch, per the design (PR 3 issue): "two fast retries
// scoped to the failing paths". After this many attempts we accept
// "partial" and let the next sync re-plan from scratch.
const nodeSyncRetries = 2

// SyncNode runs one (volume, node) pair via the five-phase peer-sync
// flow described in issue #18. It mirrors Sync's shape — same Report,
// same runs-row lifecycle, same prerequisite that the source volume
// is indexed — but instead of driving a transfer against a passive
// destination it negotiates a plan with the receiver agent and then streams
// each content object to it over the same authenticated connection,
// with no destination-side history to manage (the receiver pre-moves
// prior bytes itself).
func SyncNode(ctx context.Context, s *store.Store, vol *config.Volume, node *config.Node, opts Options) (rep Report, err error) {
	rep = Report{Volume: vol.Name, Destination: node.Name}
	if w := historyDirInSourceWarning(vol); w != "" {
		rep.Warnings = append(rep.Warnings, w)
	}
	volID, err := requireIndexedVolume(ctx, s, vol)
	if err != nil {
		return rep, err
	}
	if err := volmark.Validate(vol.Path, vol.Name); err != nil {
		return rep, fmt.Errorf("volume marker at %s: %w — see that its disk is mounted; `squirrel index %s` writes a lost marker back", vol.Path, err, vol.Name)
	}
	err = runNodeSession(ctx, s, vol, volID, node, opts, &rep)
	if !opts.DryRun {
		rep.Verification = peerVerification(&rep)
	}
	// runNodeSession's deferred finishRun has committed the run's
	// terminal state by now, so the snapshot reflects this run's own row.
	// Peer-sync takes the local snapshot only — there is no ride-along to
	// peer nodes (no shelf), and the Snapshotter no-ops on non-terminal
	// states and dry-run.
	opts.Snapshot.afterSync(ctx, &rep, nil)
	return rep, err
}

// runNodeSession runs the five-phase driver and owns the deferred
// terminal-state write. It is split out of SyncNode so the deferred
// finishRun commits before the snapshot-on-sync hook runs — the snapshot
// must reflect this run's own committed row.
func runNodeSession(ctx context.Context, s *store.Store, vol *config.Volume, volID int64, node *config.Node, opts Options, rep *Report) (err error) {
	rep.Status = store.RunStatusFailed
	defer func() {
		// Re-derive on the way out: when we never made it past Begin we
		// stay 'failed'; verifySession promotes 'success' / 'partial'.
		if rep.RunID != 0 {
			rep.Status = terminalStatus(ctx, rep.Status, err)
			finishStatus := rep.Status
			if finishStatus == "" {
				finishStatus = store.RunStatusFailed
			}
			errMsg := rep.WhyPartial()
			if err != nil {
				errMsg = err.Error()
			}
			// The receiver-verified paths are both the file count and
			// the changed count for a peer sync: the Merkle walk never
			// sends an identical folder to /plan, so nothing that
			// matched already reaches the transfer. Recording it as
			// changed_count too states that explicitly rather than
			// leaving the fold to infer it (#182). A fetched file is a
			// change too.
			fileCount := int64(len(rep.NodeVerify.Matched))
			if !opts.DryRun {
				fileCount += int64(len(rep.Fetch.Taken))
			}
			if finishErr := s.FinishRunChanged(context.WithoutCancel(ctx), rep.RunID, finishStatus, errMsg, fileCount, fileCount); finishErr != nil {
				rep.FinishErr = finishErr
			}
		}
	}()

	client := newNodeClient(node)
	driver := &nodeSyncDriver{
		ctx:    ctx,
		store:  s,
		vol:    vol,
		volID:  volID,
		node:   node,
		client: client,
		opts:   opts,
		report: rep,
	}
	return driver.run()
}

// nodeSyncDriver drives the five-phase initiator-side flow. The
// fields are immutable post-construction; per-phase scratch state
// lands on the Report (so the deferred FinishRun has the latest
// view) and on local variables.
type nodeSyncDriver struct {
	ctx    context.Context
	store  *store.Store
	vol    *config.Volume
	volID  int64
	node   *config.Node
	client *nodeClient
	opts   Options
	report *Report
	// receiverRunID is filled in after the begin handshake; transfer,
	// verify, and close reference it.
	receiverRunID int64
	// peerNodeID is the local nodes-row id of the destination peer,
	// resolved at /begin. Recorded on any contested_paths latch this run
	// raises locally so the initiator's `squirrel conflicts` can name the
	// peer the freeze lives on.
	peerNodeID int64
	// protocolVersion is the plan-exchange version negotiated at
	// /begin. Defaults to ProtocolVersionFlat so a missing field in
	// the receiver's response (older agent) keeps today's behaviour.
	protocolVersion int
	// selfNodeName caches the self-row's name for origin
	// materialisation; filled lazily by selfName.
	selfNodeName string
	// originNodeNames caches local node id → name lookups so a plan
	// full of same-origin entries resolves each origin node once.
	originNodeNames map[int64]string
	// planned maps each volume-relative path sent to /plan to the content
	// this node claimed for it. The transfer phase groups uploads by it,
	// and the verify-retry path re-derives a failing subset from it
	// without re-running /plan.
	planned map[string]plannedContent
	// uploadFailures carries the error behind each path whose upload
	// failed, so the run's failed-file list says why a path the final
	// /verify still reports failing never landed.
	uploadFailures map[string]uploadFailure
	// gone names the files left out of the plan which are missing on disk and
	// which the last successful sync to the machine carried.
	gone []string
	// durabilityAdvance is the present-set origin maxima captured before
	// the transfer. phaseClose advances the peer's durability vector to
	// exactly this snapshot, so a row committed between enumeration and
	// close is never claimed durable — matching the mirror and packed
	// handlers.
	durabilityAdvance []store.OriginComponent
}

// selfName returns this node's name — the identity locally-introduced
// content travels under. Cached after the first lookup.
func (d *nodeSyncDriver) selfName() (string, error) {
	if d.selfNodeName != "" {
		return d.selfNodeName, nil
	}
	self, err := d.store.GetSelfNode(d.ctx)
	if err != nil {
		return "", fmt.Errorf("look up self node: %w", err)
	}
	d.selfNodeName = self.Name
	return d.selfNodeName, nil
}

// entryOrigin materialises one row's content-origin coordinate for the
// wire. Content with a recorded origin forwards it verbatim — origin
// node id resolved to its name (names are the cross-node identity;
// local ids differ per node), run id untranslated. Locally-introduced
// content (origin NULLs, or the degraded partial-NULL state) is
// materialised as (this node's name, the content's introduction run in
// this volume).
func (d *nodeSyncDriver) entryOrigin(row store.FileRow) (string, int64, error) {
	if !row.OriginNodeID.Valid || !row.OriginRunID.Valid {
		name, err := d.selfName()
		if err != nil {
			return "", 0, err
		}
		intro, err := d.store.ContentIntroductionRunID(d.ctx, d.volID, row.ContentID)
		if err != nil {
			return "", 0, fmt.Errorf("introduction run for %s: %w", row.Path, err)
		}
		return name, intro, nil
	}
	name, err := d.originNodeName(row.OriginNodeID.Int64)
	if err != nil {
		return "", 0, err
	}
	return name, row.OriginRunID.Int64, nil
}

func (d *nodeSyncDriver) originNodeName(nodeID int64) (string, error) {
	if name, ok := d.originNodeNames[nodeID]; ok {
		return name, nil
	}
	node, err := d.store.GetNodeByID(d.ctx, nodeID)
	if err != nil {
		return "", fmt.Errorf("resolve origin node %d: %w", nodeID, err)
	}
	if d.originNodeNames == nil {
		d.originNodeNames = make(map[int64]string)
	}
	d.originNodeNames[nodeID] = node.Name
	return node.Name, nil
}

// indexEntryForRow converts one local index row to its wire form,
// attaching the materialised content origin.
func (d *nodeSyncDriver) indexEntryForRow(row store.FileRow) (syncproto.IndexEntry, error) {
	originNode, originRun, err := d.entryOrigin(row)
	if err != nil {
		return syncproto.IndexEntry{}, err
	}
	return syncproto.IndexEntry{
		Path:       row.Path,
		Blake3Hex:  hex.EncodeToString(row.Blake3),
		SizeBytes:  row.SizeBytes,
		MtimeNs:    row.MtimeNs,
		OriginNode: originNode,
		OriginRun:  originRun,
	}, nil
}

func (d *nodeSyncDriver) run() error {
	if err := d.beginRun(); err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	d.fetchNew()
	if err := d.phaseBegin(); err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	if err := d.requireProtocol(); err != nil {
		return d.abortWithError("negotiate", err)
	}
	plan, err := d.phasePlan()
	if err != nil {
		return d.abortWithError("plan", err)
	}
	// Conflicts flow through the transfer path: the receiver has
	// already pre-staged each loser under .squirrel-conflicts/ and
	// the original path is empty, so the upload lands like a fresh
	// transfer. Contested paths are frozen: the receiver refused
	// them, no bytes move, and the initiator only surfaces the freeze.
	d.report.NodeConflicts = plan.Conflicts
	d.report.NodeContested = plan.Contested
	d.report.NodeBehind = pathsBehind(plan)
	d.recordAlreadyCorrect(plan)
	// Mirror the freeze into this node's own contested_paths latch as
	// soon as /plan has classified it, deferred so it still runs when a
	// later phase (transfer, verify, close) fails. The receiver already
	// pre-staged the loser and raised its own latch during /plan, so the
	// conflict is real regardless of whether our bytes land — recording
	// only after a successful close would hide the badge on the losing
	// edge exactly when a sync failed mid-flight (#158, F27).
	defer d.recordContestedLocally()
	if !d.opts.DryRun {
		advance, err := captureDurabilityAdvance(d.ctx, d.store, d.volID)
		if err != nil {
			return d.abortWithError("capture durability advance", err)
		}
		d.durabilityAdvance = advance
	}
	if err := d.phaseTransfer(plan); err != nil {
		return d.abortWithError("transfer", err)
	}
	if err := d.phaseVerify(); err != nil {
		return d.abortWithError("verify", err)
	}
	if err := d.phaseClose(); err != nil {
		d.report.Status = store.RunStatusFailed
		return fmt.Errorf("close: %w", err)
	}
	return nil
}

// recordContestedLocally mirrors the receiver-reported conflicts and
// contested refusals into this node's own contested_paths latch, so the
// losing/edge machine answers "am I safe?" from its local index — a badge
// in its TUI and a row in its `squirrel conflicts`, not just a line on the
// hub (#158, F27). Both a conflict (this node's bytes won live, the prior
// version was preserved) and a contested refusal (a frozen path declined
// this node's divergent bytes) leave the household master contested until
// a human resolves it, so both raise a marker. Raises are idempotent and
// best-effort: a failure here is logged into the report's warnings and
// never flips the sync's status — the authoritative freeze already lives
// on the receiver.
func (d *nodeSyncDriver) recordContestedLocally() {
	if d.opts.DryRun {
		return
	}
	for _, c := range d.report.NodeConflicts {
		d.raiseContestedMarker(c.Path, c.InitiatorBlake3Hex, c.ReceiverBlake3Hex, c.PreservedAtPath)
	}
	for _, c := range d.report.NodeContested {
		d.raiseContestedMarker(c.Path, c.LiveBlake3Hex, c.PreservedBlake3Hex, c.PreservedAtPath)
	}
}

// raiseContestedMarker records one local freeze. liveHex is the winning
// version (this node's own bytes for a conflict, the frozen winner for a
// contested refusal) and preservedHex the loser; a bad hex digest is
// dropped to nil so a marker is still recorded rather than lost. Errors
// are surfaced as a report warning, never fatal.
func (d *nodeSyncDriver) raiseContestedMarker(path, liveHex, preservedHex, preservedAt string) {
	err := d.store.RaiseContested(d.ctx, store.ContestedPath{
		VolumeID:        d.volID,
		Path:            path,
		LiveBlake3:      decodeHexOrNil(liveHex),
		PreservedBlake3: decodeHexOrNil(preservedHex),
		PreservedAtPath: preservedAt,
		PeerNodeID:      d.peerNodeID,
		RaisedRunID:     d.report.RunID,
	})
	if err != nil {
		d.report.Warnings = append(d.report.Warnings,
			fmt.Sprintf("record contested %s locally: %v", path, err))
	}
}

// decodeHexOrNil decodes a 64-char lowercase-hex digest to raw bytes,
// returning nil for an empty or malformed value so the caller records a
// marker with an unknown-digest field rather than dropping the freeze.
func decodeHexOrNil(hexStr string) []byte {
	if hexStr == "" {
		return nil
	}
	b, err := hex.DecodeString(hexStr)
	if err != nil || len(b) != 32 {
		return nil
	}
	return b
}

// recordAlreadyCorrect derives the count of paths the receiver already
// held correctly for the summary (F7). Under the Merkle walk only
// differing folders reach /plan, so the identical-folder files never
// appear as dispositions; already-correct is therefore present-total
// minus the paths the sync acted on (every non-already-correct
// disposition). Best-effort: a count error leaves the field zero rather
// than failing the sync over a cosmetic number.
func (d *nodeSyncDriver) recordAlreadyCorrect(plan syncproto.PlanResponse) {
	actionable := 0
	for _, disp := range plan.Dispositions {
		if disp.Disposition != syncproto.DispositionAlreadyCorrect {
			actionable++
		}
	}
	present, err := d.store.CountPresentFilesInVolume(d.ctx, d.volID)
	if err != nil {
		return
	}
	if ac := present - int64(actionable) - d.report.Transfer.Errors - int64(len(d.gone)); ac > 0 {
		d.report.AlreadyCorrect = ac
	}
}

// beginRun opens the sync's own run. The initiator's own
// runs row is inserted first so the (peer_node_id, correlated_run_id)
// pair lands the right way around: the receiver's id becomes our
// correlated id, not the other way around. The local insert goes
// through store.BeginSyncRunIfClear so two concurrent initiator
// invocations against the same (volume, peer) can't both proceed —
// the loser surfaces the same diagnostic a destination push does.
func (d *nodeSyncDriver) beginRun() error {
	peer, err := d.store.GetOrCreatePeerNode(d.ctx, d.node.Name, d.node.Endpoint.String(), true)
	if err != nil {
		return fmt.Errorf("record peer node: %w", err)
	}
	d.peerNodeID = peer.ID
	// correlated_run_id is filled in once we know the receiver's id.
	// Pass a zero NullInt64 here; SetCorrelatedRunID below stamps the
	// real value after /v1/sync/begin returns.
	runID, blocker, err := d.store.BeginSyncRunIfClear(d.ctx, store.SyncRunSpec{
		VolumeID:    d.volID,
		Destination: d.node.Name,
		PeerNodeID:  sql.NullInt64{Int64: peer.ID, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("begin local run: %w", err)
	}
	if blocker != nil {
		return alreadyRunningErr(d.vol.Name, d.node.Name, blocker)
	}
	d.report.RunID = runID
	if d.opts.OnRunID != nil && runID != 0 {
		d.opts.OnRunID(runID)
	}
	return nil
}

// phaseBegin opens a session with the receiver.
func (d *nodeSyncDriver) phaseBegin() error {
	self, err := d.selfName()
	if err != nil {
		return err
	}
	resp, err := d.client.begin(d.ctx, syncproto.BeginRequest{
		Volume:            d.vol.Name,
		InitiatorNodeName: self,
		InitiatorRunID:    d.report.RunID,
		DedupStrategy:     d.node.DedupStrategy,
		ProtocolVersion:   syncproto.ProtocolVersionFetch,
	})
	if err != nil {
		return err
	}
	d.receiverRunID = resp.ReceiverRunID
	if resp.ProtocolVersion <= 0 {
		d.protocolVersion = syncproto.ProtocolVersionFlat
	} else {
		d.protocolVersion = resp.ProtocolVersion
	}
	if err := d.store.SetCorrelatedRunID(d.ctx, d.report.RunID, resp.ReceiverRunID); err != nil {
		return fmt.Errorf("stamp correlated run id: %w", err)
	}
	d.report.NodeReceiverRunID = resp.ReceiverRunID
	d.report.NodePendingWarnings = resp.PendingWarnings
	return nil
}

// requireProtocol refuses a peer that speaks another protocol version, whose
// answers to the plan this one could misread.
func (d *nodeSyncDriver) requireProtocol() error {
	if d.protocolVersion == syncproto.ProtocolVersionFetch {
		return nil
	}
	return fmt.Errorf("node %q speaks peer-sync protocol v%d and this machine v%d: install the same version of squirrel on both",
		d.node.Name, d.protocolVersion, syncproto.ProtocolVersionFetch)
}

// phasePlan streams the initiator's index slice and parses the
// receiver's verdict. Under ProtocolVersionMerkleWalk the slice is
// scoped to files in folders the walk identified as differing; under
// ProtocolVersionFlat it is every present file in the volume.
func (d *nodeSyncDriver) phasePlan() (syncproto.PlanResponse, error) {
	entries, err := d.collectPlanEntries()
	if err != nil {
		return syncproto.PlanResponse{}, fmt.Errorf("collect index entries: %w", err)
	}
	carried := d.carriedBefore()
	entries = slices.DeleteFunc(entries, func(e syncproto.IndexEntry) bool { return d.leaveOut(e, carried) })
	d.warnLeftOut()
	d.planned = plannedContentByPath(entries)
	return d.client.plan(d.ctx, syncproto.PlanRequest{
		ReceiverRunID: d.receiverRunID,
		Entries:       entries,
	})
}

// warnLeftOut says once what to do about the files leaveOut kept back, and
// names those which it didn't list as failed.
func (d *nodeSyncDriver) warnLeftOut() {
	n := d.report.Transfer.Errors + int64(len(d.gone))
	if n == 0 {
		return
	}
	var gone string
	if len(d.gone) > 0 {
		gone = fmt.Sprintf(" (%d gone from this disk since a sync carried them, such as %s)", len(d.gone), firstNames(d.gone))
	}
	d.report.Warnings = append(d.report.Warnings, fmt.Sprintf("%d file(s) were not sent to %[3]s%[4]s: run `squirrel index %[2]s` if you changed or deleted them on purpose, "+
		"or `squirrel restore %[2]s --from %[3]s --in-place` if they should be there", n, d.vol.Name, d.node.Name, gone))
}

// carriedBefore returns a test for whether the last successful sync to this
// machine carried the indexed version at a path. It says no where that can't be
// read, and where the index has no proof about the machine, as after installing
// an older copy: the machine may then hold a newer version.
func (d *nodeSyncDriver) carriedBefore() func(rel string) bool {
	proof, proofErr := d.store.ListDestinationRunIDs(d.ctx, d.volID, d.node.Name)
	pushed, pushedErr := d.store.LastSuccessfulWholeVolumePushRunID(d.ctx, d.volID, d.node.Name, store.PushToPeer)
	unended, unendedErr := d.store.ListRunsUnendedAtStart(d.ctx, d.volID, pushed)
	proven := slices.ContainsFunc(proof, func(c store.DestinationRunID) bool { return c.CountsAsProof(false) })
	usable := errors.Join(proofErr, pushedErr, unendedErr) == nil && proven
	return func(rel string) bool {
		if !usable {
			return false
		}
		row, err := d.store.GetByPath(d.ctx, d.volID, rel)
		changed := cmp.Or(row.StatusChangedRunID.Int64, row.FirstSeenRunID)
		return err == nil && changed <= pushed && !unended[changed]
	}
}

// leaveOut reports whether this disk can't deliver e: no regular file there
// has the indexed size and time, or starts with the indexed bytes, where no
// bytes match an empty file alone. The receiver keeps what it holds at the path
// of such a file. A missing one which carried knows goes to gone; any other is
// named as failed.
func (d *nodeSyncDriver) leaveOut(e syncproto.IndexEntry, carried func(rel string) bool) bool {
	if d.ctx.Err() != nil {
		return true
	}
	abs := filepath.Join(d.vol.Path, e.Path)
	fi, err := os.Lstat(abs)
	if err == nil && fi.Mode().IsRegular() {
		if fi.Size() == e.SizeBytes && fi.ModTime().UnixNano() == e.MtimeNs {
			return false
		}
		if digest, err := hashLocalPrefix(abs, e.SizeBytes); err == nil && hex.EncodeToString(digest) == e.Blake3Hex && (e.SizeBytes > 0 || fi.Size() == 0) {
			return false
		}
	}
	if errors.Is(err, fs.ErrNotExist) && carried(e.Path) {
		d.gone = append(d.gone, e.Path)
		return true
	}
	recordRestoreFailure(d.report, e.Path, errors.New("not sent, this disk doesn't hold it as indexed"))
	return true
}

// collectPlanEntries chooses between the v2 walk and the v1 flat
// enumeration based on the negotiated protocol version, so phasePlan
// itself stays a thin wrapper around the wire call.
func (d *nodeSyncDriver) collectPlanEntries() ([]syncproto.IndexEntry, error) {
	if d.protocolVersion >= syncproto.ProtocolVersionMerkleWalk {
		return d.collectEntriesViaWalk()
	}
	return d.collectIndexEntries()
}

// collectEntriesViaWalk drives the Merkle walk: it asks the receiver
// for folder digests level by level, identifies which folders differ
// (so their files need /plan classification), and returns just those
// folders' files. The breadth-first order means one HTTP round-trip
// per tree depth regardless of how many folders share that depth.
// Folder paths reserved for sync internals (.squirrel-history/,
// .squirrel-conflicts/) are filtered before queueing so the walk
// never crosses into them.
func (d *nodeSyncDriver) collectEntriesViaWalk() ([]syncproto.IndexEntry, error) {
	queue := []string{""}
	var differingFolderIDs []int64
	for len(queue) > 0 {
		resp, err := d.client.planFolders(d.ctx, syncproto.PlanFoldersRequest{
			ReceiverRunID: d.receiverRunID,
			Paths:         queue,
		})
		if err != nil {
			return nil, fmt.Errorf("plan-folders walk: %w", err)
		}
		next, leaves, err := d.processWalkResponse(resp)
		if err != nil {
			return nil, err
		}
		differingFolderIDs = append(differingFolderIDs, leaves...)
		queue = next
	}
	return d.entriesFromFolders(differingFolderIDs)
}

// processWalkResponse zips the receiver's reply with the initiator's
// local view of each folder. It returns (a) the next-level paths to
// descend into and (b) the local folder IDs whose direct files must
// be sent to /plan. A folder where deep_blake3 matches contributes
// neither: the subtree is identical on both sides.
func (d *nodeSyncDriver) processWalkResponse(resp syncproto.PlanFoldersResponse) ([]string, []int64, error) {
	var next []string
	var differingIDs []int64
	for _, fd := range resp.Folders {
		local, err := d.store.GetFolderByPath(d.ctx, d.volID, fd.Path)
		if store.IsNotFound(err) {
			// Initiator queued this only when its own walk surfaced it,
			// so a missing local row would mean the DB was mutated
			// mid-sync. Skip gracefully — the divergence will resurface
			// on the next sync.
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("local folder %q: %w", fd.Path, err)
		}
		// Treat an empty digest on either side as "unknown" and force
		// descent — comparing two empty hex strings would otherwise
		// silently skip a real divergence (e.g. an as-yet-unhashed
		// folder seeded by the migration's second pass).
		localDeepHex := hex.EncodeToString(local.DeepBlake3)
		if fd.Present && localDeepHex != "" && fd.DeepHex != "" && fd.DeepHex == localDeepHex {
			continue
		}
		localShallowHex := hex.EncodeToString(local.ShallowBlake3)
		shallowDiffers := !fd.Present || localShallowHex == "" || fd.ShallowHex == "" || fd.ShallowHex != localShallowHex
		if shallowDiffers && !isReservedFolderPath(fd.Path) {
			differingIDs = append(differingIDs, local.ID)
		}
		// When the receiver has no folder at this path, the entire
		// local subtree is initiator-only — every descendant folder's
		// files belong in /plan. Collecting them locally saves N
		// round-trips that would just confirm "still absent" against
		// the receiver.
		if !fd.Present {
			descIDs, err := d.collectInitiatorOnlySubtree(local.ID)
			if err != nil {
				return nil, nil, err
			}
			differingIDs = append(differingIDs, descIDs...)
			continue
		}
		childNext, err := d.queueChildrenToDescend(local, fd)
		if err != nil {
			return nil, nil, err
		}
		next = append(next, childNext...)
	}
	return next, differingIDs, nil
}

// collectInitiatorOnlySubtree returns every descendant folder ID
// under parentID whose files should be sent to /plan as a single
// initiator-only subtree. Used when the receiver reported the parent
// as absent: rather than walking each level just to confirm "still
// absent", we resolve the whole subtree locally in O(subtree-size)
// store queries with no network round-trips. Reserved-folder
// descendants are filtered so .squirrel-history / .squirrel-conflicts
// subtrees never end up in /plan.
func (d *nodeSyncDriver) collectInitiatorOnlySubtree(parentID int64) ([]int64, error) {
	var out []int64
	queue := []int64{parentID}
	for len(queue) > 0 {
		var next []int64
		for _, id := range queue {
			kids, err := d.store.ListChildFolders(d.ctx, id)
			if err != nil {
				return nil, fmt.Errorf("list children of %d: %w", id, err)
			}
			for _, k := range kids {
				if isReservedFolderPath(k.Path) {
					continue
				}
				out = append(out, k.ID)
				next = append(next, k.ID)
			}
		}
		queue = next
	}
	return out, nil
}

// queueChildrenToDescend returns the local children of one folder
// whose deep_blake3 differs from the receiver's (or who exist only on
// the initiator). Reserved-name children are filtered so the walk
// never enters .squirrel-history/ or .squirrel-conflicts/. Receiver-
// only children are intentionally ignored: those subtrees hold files
// the initiator doesn't have, which the initiator can't push.
func (d *nodeSyncDriver) queueChildrenToDescend(local store.Folder, fd syncproto.FolderDigest) ([]string, error) {
	localKids, err := d.store.ListChildFolders(d.ctx, local.ID)
	if err != nil {
		return nil, fmt.Errorf("list child folders of %q: %w", local.Path, err)
	}
	recvDeepByName := make(map[string]string, len(fd.Children))
	for _, c := range fd.Children {
		recvDeepByName[c.Name] = c.DeepHex
	}
	var out []string
	for _, k := range localKids {
		if isReservedFolderPath(k.Path) {
			continue
		}
		localDeep := hex.EncodeToString(k.DeepBlake3)
		recvDeep, hasRecv := recvDeepByName[k.Name()]
		if hasRecv && localDeep != "" && recvDeep != "" && recvDeep == localDeep {
			continue
		}
		out = append(out, k.Path)
	}
	return out, nil
}

// entriesFromFolders flattens the per-folder file rows the walk
// surfaced into a /plan-shaped slice. Reserved-path rows are filtered
// here too (the walk already skips reserved folder paths, but a stray
// file directly at the reserved-name boundary still needs guarding).
func (d *nodeSyncDriver) entriesFromFolders(folderIDs []int64) ([]syncproto.IndexEntry, error) {
	var entries []syncproto.IndexEntry
	for _, fid := range folderIDs {
		files, err := d.store.ListPresentFilesInFolder(d.ctx, fid)
		if err != nil {
			return nil, fmt.Errorf("list files in folder %d: %w", fid, err)
		}
		for _, row := range files {
			if isReservedSyncPath(row.Path) {
				continue
			}
			entry, err := d.indexEntryForRow(row)
			if err != nil {
				return nil, err
			}
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// collectIndexEntries walks the present rows for this volume and
// builds the wire-format index slice. Only 'present' rows are
// considered — missing/superseded rows describe history, not what we
// want to push. Rows under reserved sync directories
// (.squirrel-history/, .squirrel-conflicts/) are filtered out so a
// node that received conflict preservation in a prior sync doesn't
// re-publish the loser's content to peers when it later acts as an
// initiator. The local DB row stays put — `squirrel query` against
// the prior blake3 still resolves — but the path is not on the wire.
func (d *nodeSyncDriver) collectIndexEntries() ([]syncproto.IndexEntry, error) {
	paths, err := d.store.ListPresentPathsUnder(d.ctx, d.volID)
	if err != nil {
		return nil, err
	}
	entries := make([]syncproto.IndexEntry, 0, len(paths))
	for p := range paths {
		if isReservedSyncPath(p) {
			continue
		}
		row, err := d.store.GetByPath(d.ctx, d.volID, p)
		if err != nil {
			return nil, fmt.Errorf("lookup %s: %w", p, err)
		}
		entry, err := d.indexEntryForRow(row)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// isReservedSyncPath reports whether p lives under one of the
// receiver-owned reserved subtrees. Kept here rather than in the
// store because the reserved-ness is a sync-layer concern: the DB
// happily stores rows under any path. Matches *files* under those
// subtrees — a file at the bare reserved-dir name is impossible.
// .squirrel-restore-history is local-side only (created by
// `restore --in-place`); the receiver doesn't write into it but a
// peer's index can contain rows pointing there, and those must not
// propagate via node sync.
func isReservedSyncPath(p string) bool {
	return strings.HasPrefix(p, HistoryDirName+"/") ||
		strings.HasPrefix(p, ConflictsDirName+"/") ||
		strings.HasPrefix(p, RestoreHistoryDirName+"/") ||
		strings.HasPrefix(p, IndexDirName+"/") ||
		strings.HasPrefix(p, StagingDirName+"/")
}

// isReservedFolderPath is the folder-path variant of
// isReservedSyncPath: a folder whose path is *exactly* the reserved
// directory name (e.g. ".squirrel-history") also qualifies. Folder
// paths carry no trailing slash, so the file-path predicate would
// miss the exact bare-name match and queue the reserved folder into
// the Merkle walk — which the receiver's validateFolderPath then
// rejects, aborting the whole walk.
func isReservedFolderPath(p string) bool {
	return p == HistoryDirName || p == ConflictsDirName || p == RestoreHistoryDirName ||
		p == IndexDirName || p == StagingDirName || isReservedSyncPath(p)
}

// phaseTransfer streams every content object the plan asked for to the
// receiver. Conflict paths are in scope because the receiver moved the
// prior bytes aside during pre-stage, so the original path is empty and
// the upload lands like a fresh transfer.
func (d *nodeSyncDriver) phaseTransfer(plan syncproto.PlanResponse) error {
	return d.uploadPaths(pathsInScope(plan))
}

// phaseVerify drives the verify endpoint plus up to nodeSyncRetries
// retry rounds scoped to the failing subset. Success at the first
// pass yields RunStatusSuccess; success after retries with no
// leftover delta also yields RunStatusSuccess; an unrecoverable
// remainder yields RunStatusPartial, and so do an old copy the receiver
// didn't take and a fetch that failed.
func (d *nodeSyncDriver) phaseVerify() error {
	resp, err := d.client.verify(d.ctx, syncproto.VerifyRequest{
		ReceiverRunID: d.receiverRunID,
	})
	if err != nil {
		return err
	}
	d.report.NodeVerify = resp

	for attempt := 0; attempt < nodeSyncRetries && verifyHasDelta(resp) && !d.opts.DryRun; attempt++ {
		failing := failingPaths(resp)
		retry := d.retryable(failing)
		if len(retry) == 0 {
			break
		}
		if err := d.uploadPaths(retry); err != nil {
			return fmt.Errorf("retry %d transfer: %w", attempt+1, err)
		}
		resp, err = d.client.verify(d.ctx, syncproto.VerifyRequest{
			ReceiverRunID: d.receiverRunID,
			Paths:         failing,
		})
		if err != nil {
			return err
		}
		d.report.NodeVerify = resp
	}
	if verifyHasDelta(resp) || d.report.Transfer.Errors > 0 {
		if !d.opts.DryRun {
			d.recordFailedPaths(resp)
		}
		d.report.Status = store.RunStatusPartial
		return nil
	}
	if len(d.report.NodeBehind) > 0 || len(d.report.Fetch.Failed) > 0 {
		d.report.Status = store.RunStatusPartial
		return nil
	}
	d.report.Status = store.RunStatusSuccess
	return nil
}

// phaseClose tells the receiver to commit. We always send the final
// verify report's failing paths as 'failed_paths' so the receiver
// skips them on commit — they'll be picked up by the next sync's
// /plan when their on-disk content reappears.
//
// A run whose plan refused a frozen path ends partial once the receiver
// has the close: this node's version of that path is not on the peer.
//
// On a verified successful close (status success acknowledged by the
// receiver; never dry-run) the initiator records the durability
// consequence: the peer is a destination in the flat target namespace,
// so the vector advances over the present-set origin maxima captured
// before the transfer (tagged peer-blake3 — the receiver re-hashed every
// delivered path). Pinning to that snapshot keeps a row committed between
// enumeration and close from being claimed durable, matching the other
// handlers. A failed advance fails the run — the bytes are on the peer
// but the evidence isn't recorded, and the next sync re-plans (everything
// already-correct) and re-advances cheaply. The durability pull that
// follows is metadata-only and merely warns on failure.
func (d *nodeSyncDriver) phaseClose() error {
	failed := failingPaths(d.report.NodeVerify)
	err := d.client.close(d.ctx, syncproto.CloseRequest{
		ReceiverRunID: d.receiverRunID,
		Status:        d.report.Status,
		FailedPaths:   failed,
	})
	if err != nil {
		return err
	}
	if d.opts.DryRun {
		return nil
	}
	if len(d.report.NodeContested) > 0 {
		d.report.Status = store.RunStatusPartial
	}
	if d.report.Status != store.RunStatusSuccess {
		return nil
	}
	if err := d.store.AdvanceDestinationVectorTo(d.ctx, d.volID, d.node.Name, store.VerifyMethodPeer, d.durabilityAdvance); err != nil {
		return fmt.Errorf("advance destination vector for %s: %w", d.node.Name, err)
	}
	d.pullPeerDurability()
	return nil
}

// pullPeerDurability fetches the peer's destination vectors and merges
// them into the local store. Failures and refused rewinds surface as report
// warnings rather than failing the run: the sync itself succeeded, and the next
// pull tries again.
func (d *nodeSyncDriver) pullPeerDurability() {
	rep, err := pullDurability(d.ctx, d.store, d.client, d.vol.Name, d.volID, d.node.Name)
	d.report.DurabilityPull = rep
	if err != nil {
		d.report.Warnings = append(d.report.Warnings,
			fmt.Sprintf("durability pull from %s: %v", d.node.Name, err))
		return
	}
	for _, rw := range rep.Rewinds {
		d.report.Warnings = append(d.report.Warnings,
			fmt.Sprintf("durability pull from %s refused rewind: %s", d.node.Name, rw))
	}
}

// abortWithError fails the run and tells the receiver, so it commits what
// landed and releases the volume. The /close is sent even when the run's
// own context is done, and bounded by the stall timeout: a receiver still
// finishing an abandoned upload answers only once that upload returns.
func (d *nodeSyncDriver) abortWithError(phase string, err error) error {
	d.report.Status = store.RunStatusFailed
	if d.receiverRunID != 0 {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(d.ctx), d.client.stallTimeout)
		defer cancel()
		_ = d.client.close(ctx, syncproto.CloseRequest{
			ReceiverRunID: d.receiverRunID,
			Status:        store.RunStatusFailed,
		})
	}
	return fmt.Errorf("%s: %w", phase, err)
}

// nodeClient wraps the HTTP transport against one peer node. The
// http.Client carries the optional TLS pin so the verifier sees the
// node-specific fingerprint without leaking it into request paths.
type nodeClient struct {
	node         *config.Node
	client       *http.Client
	stallTimeout time.Duration
}

func newNodeClient(n *config.Node) *nodeClient {
	cli := &http.Client{Transport: buildTransport(n)}
	return &nodeClient{node: n, client: cli, stallTimeout: peerUploadStallTimeout}
}

// url joins urlPath onto the node's configured endpoint path, so a node
// reachable under a prefix (https://nas.local:8443/squirrel/) keeps it.
func (c *nodeClient) url(urlPath string) string {
	full := *c.node.Endpoint
	full.Path = path.Join(c.node.Endpoint.Path, urlPath)
	return full.String()
}

// buildTransport returns an http.Transport tuned for the node. When
// the node carries a cert fingerprint, the transport's
// VerifyConnection callback enforces it (the standard chain
// verification is disabled in that path because self-signed certs
// are normal — pinning is the trust anchor).
func buildTransport(n *config.Node) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if n.CertFingerprint == "" {
		return tr
	}
	expected, _ := hex.DecodeString(stripFingerprintPrefix(n.CertFingerprint))
	tr.TLSClientConfig = &tls.Config{
		// We do our own verification below; skip the default chain
		// check because pin-trust is the contract for self-signed
		// LAN agents.
		InsecureSkipVerify: true, // #nosec G402 -- pinned via VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no peer certificate presented")
			}
			actual := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if !bytes.Equal(actual[:], expected) {
				return fmt.Errorf("peer cert fingerprint mismatch: got %s, want %s",
					hex.EncodeToString(actual[:]), n.CertFingerprint)
			}
			return nil
		},
	}
	return tr
}

func stripFingerprintPrefix(fp string) string {
	const prefix = "sha256:"
	if len(fp) > len(prefix) && fp[:len(prefix)] == prefix {
		return fp[len(prefix):]
	}
	return fp
}

func (c *nodeClient) begin(ctx context.Context, body syncproto.BeginRequest) (syncproto.BeginResponse, error) {
	var resp syncproto.BeginResponse
	return resp, c.do(ctx, "/v1/sync/begin", body, &resp)
}

func (c *nodeClient) plan(ctx context.Context, body syncproto.PlanRequest) (syncproto.PlanResponse, error) {
	var resp syncproto.PlanResponse
	return resp, c.do(ctx, "/v1/sync/plan", body, &resp)
}

func (c *nodeClient) planFolders(ctx context.Context, body syncproto.PlanFoldersRequest) (syncproto.PlanFoldersResponse, error) {
	var resp syncproto.PlanFoldersResponse
	return resp, c.do(ctx, "/v1/sync/plan-folders", body, &resp)
}

func (c *nodeClient) verify(ctx context.Context, body syncproto.VerifyRequest) (syncproto.VerifyResponse, error) {
	var resp syncproto.VerifyResponse
	return resp, c.do(ctx, "/v1/sync/verify", body, &resp)
}

func (c *nodeClient) close(ctx context.Context, body syncproto.CloseRequest) error {
	return c.do(ctx, "/v1/sync/close", body, nil)
}

func (c *nodeClient) durability(ctx context.Context, body syncproto.DurabilityRequest) (syncproto.DurabilityResponse, error) {
	var resp syncproto.DurabilityResponse
	return resp, c.do(ctx, "/v1/sync/durability", body, &resp)
}

// do is the shared "POST JSON, decode JSON" implementation. Non-2xx
// responses surface as errors carrying the receiver's `error` field when
// present.
func (c *nodeClient) do(ctx context.Context, urlPath string, body, out any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode %s: %w", urlPath, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url(urlPath), bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("new request %s: %w", urlPath, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.node.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("post %s: %w", urlPath, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s: %s", urlPath, responseError(resp))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// pathsInScope returns the relative paths from the plan whose
// disposition needs the initiator to deliver bytes — transfer,
// supersede, conflict. Already-correct paths are skipped (no bytes need
// move). Copy-from-existing paths are skipped too: the receiver has
// already materialised them locally during pre-stage, and the
// initiator's verify step picks them up via the receiver-side scope
// (which includes them) rather than via a redundant upload.
func pathsInScope(plan syncproto.PlanResponse) []string {
	out := make([]string, 0, len(plan.Dispositions))
	for _, d := range plan.Dispositions {
		switch d.Disposition {
		case syncproto.DispositionTransfer,
			syncproto.DispositionSupersede,
			syncproto.DispositionConflict:
			out = append(out, d.Path)
		}
	}
	return out
}

// pathsBehind names the files whose newer version the receiver has.
func pathsBehind(plan syncproto.PlanResponse) []string {
	var out []string
	for _, d := range plan.Dispositions {
		if d.Disposition == syncproto.DispositionBehind {
			out = append(out, d.Path)
		}
	}
	return out
}

// failingPaths flattens the verify response's mismatched + missing
// lists into a single retry scope. Unexpected paths aren't retried —
// they're an agent-side accounting issue, not something we can fix
// from the initiator.
func failingPaths(r syncproto.VerifyResponse) []string {
	out := make([]string, 0, len(r.Mismatched)+len(r.Missing))
	for _, m := range r.Mismatched {
		out = append(out, m.Path)
	}
	out = append(out, r.Missing...)
	return out
}

func verifyHasDelta(r syncproto.VerifyResponse) bool {
	return len(r.Mismatched) > 0 || len(r.Missing) > 0
}
