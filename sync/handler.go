package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// Verification methods reported by the curated handlers on
// VerifyResult.Method. They alias the canonical identifiers in store so
// the durability vector's recorded method and the handler's reported
// method are the same strings — store owns them because the offload gate
// reads them to decide whether a component is content-verified.
const (
	// VerifyMethodPeer is the node-sync handshake's receiver-side
	// BLAKE3 re-hash of every delivered path.
	VerifyMethodPeer = store.VerifyMethodPeer
	// VerifyMethodPresenceSize is a push that confirmed what it landed
	// present at the expected size. That is weaker than a content check, so
	// results carrying it stay unverified until every artifact behind them
	// is fingerprinted.
	VerifyMethodPresenceSize = store.VerifyMethodPresenceSize
	// VerifyMethodFingerprint replaces presence+size once every object and
	// pack backing the (volume, destination) pair carries a confirmed
	// fingerprint.
	VerifyMethodFingerprint = store.VerifyMethodFingerprint
)

// VerifyResult is the typed durability report of one handler push: how
// the destination's copy was checked and what the push counted. Whether
// Method is strong enough to gate offload is store.ContentVerifiedMethod's
// judgement.
type VerifyResult struct {
	// Method names the comparison that backed this push.
	Method string
	// Files and Bytes are the counts of this push.
	Files int64
	Bytes int64
}

// Handler is the curated, type-determined driver for one (volume,
// target) pair. A handler owns the external tool invocation end to end
// — verb, safety flags, source/destination composition — so config can
// only supply declarative parameters, never alter the operation.
//
// The interface is sealed: every implementation lives in this package.
type Handler interface {
	// TargetName names the destination or node for run rows and output.
	TargetName() string
	// Push transfers the pair's volume to its target, verifies the
	// result, and records the runs row. The typed durability outcome
	// lands on Report.Verification.
	Push(ctx context.Context, opts Options) (Report, error)

	sealed()
}

// HandlerFor returns the curated handler for p, chosen by the target's
// declared type and layout.
func HandlerFor(s *store.Store, p Pair) (Handler, error) {
	switch {
	case p.IsNode():
		return &peerHandler{store: s, vol: p.Volume, node: p.Node}, nil
	case p.Destination == nil:
		return nil, errors.New("pair names no destination or node")
	case p.Destination.Layout == config.LayoutPacked:
		return &packedHandler{
			store: s, vol: p.Volume, dest: p.Destination,
			art: &artifactStore{destinationRoot: newDestinationRoot(s, p.Destination, p.Volume.Name)},
		}, nil
	default:
		return &mirrorHandler{destinationRoot: newDestinationRoot(s, p.Destination, p.Volume.Name), vol: p.Volume}, nil
	}
}

// openDestinationTransport opens a native destination's root: a directory
// on this machine, or on an sftp server.
func openDestinationTransport(ctx context.Context, dest *config.Destination) (transport, error) {
	if dest.Type == "sftp" {
		return dialSFTP(ctx, dest)
	}
	return openLocalTransport(dest.Root)
}

// openReadOnly opens a native destination's root for reading alone: the name
// guard, held by no run, refuses every move and removal, and every call is
// bounded by progress. It returns how the root names its artifacts. An
// encrypted root whose marker does not open is read all the same when the
// marker of one of volumes opens.
func openReadOnly(ctx context.Context, dest *config.Destination, volumes ...string) (transport, namer, error) {
	raw, err := openDestinationTransport(ctx, dest)
	if dest.Type == "local" && errors.Is(err, fs.ErrNotExist) {
		return nil, namer{}, fmt.Errorf("destination %q has no root at %s — the disk may not be mounted, or the root is wrong: %w", dest.Name, dest.Root, err)
	}
	if err != nil {
		return nil, namer{}, err
	}
	bounded := stallTransport{
		transport: guardedTransport{transport: raw},
		timeout:   DefaultStallTimeout,
		stalled:   stalledCounter(dest.Name),
	}
	opened, err := openRoot(ctx, dest, bounded)
	tr := opened.view(bounded, dest)
	if err == nil {
		err = opened.proveByVolumeMarker(ctx, dest, tr, volumes)
	}
	if err != nil {
		_ = raw.Close()
		return nil, namer{}, err
	}
	return tr, opened.names, nil
}

// peerHandler pushes to a peer node via the SyncNode handshake.
type peerHandler struct {
	store *store.Store
	vol   *config.Volume
	node  *config.Node
}

func (h *peerHandler) TargetName() string { return h.node.Name }

func (h *peerHandler) Push(ctx context.Context, opts Options) (Report, error) {
	return SyncNode(ctx, h.store, h.vol, h.node, opts)
}

func (h *peerHandler) sealed() {}

// finishHandlerRun writes a push's terminal state: a FinishRun failure
// lands on rep.FinishErr so the caller surfaces it next to the push
// outcome. The mirror and packed handlers share it; their file counts ride on
// rep.Verification.Files.
//
// A preflight refusal (runErr wrapping ErrRefused, such as a layout guard)
// overrides the derived status to 'refused' via terminalStatus, and
// rep.Status is updated in place so the CLI summary and TUI show the refusal
// as its own condition rather than a generic failure (#157, F26).
//
// rep.Changed rides along as runs.changed_count where the handler set it
// (the mirror and packed pushes count their manifest delta).
func finishHandlerRun(ctx context.Context, s *store.Store, rep *Report, runErr error) {
	if rep.RunID == 0 {
		return
	}
	rep.Status = terminalStatus(ctx, rep.Status, runErr)
	errMsg := ""
	if runErr != nil {
		errMsg = runErr.Error()
	}
	end := context.WithoutCancel(ctx)
	if canStillWrite := stalledCounter(rep.Destination).Load() > 0; canStillWrite {
		end = ctx // A write under a cancelled ctx fails, which leaves the run running.
	}
	if err := finishRunRow(end, s, rep.RunID, rep.Status, errMsg, rep.Verification.Files, rep.Changed); err != nil {
		rep.FinishErr = err
	}
}

// peerVerification derives the typed durability report for one node
// sync. Both ends hash every uploaded byte and the receiver re-hashes
// every delivered path with BLAKE3 during the handshake's verify phase.
func peerVerification(rep *Report) VerifyResult {
	return VerifyResult{
		Method: VerifyMethodPeer,
		Files:  int64(len(rep.NodeVerify.Matched)),
		Bytes:  rep.Transfer.Bytes,
	}
}
