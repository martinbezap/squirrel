package sync

import (
	"context"
	"errors"
	"fmt"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// maxOriginNodesPerPull bounds how many distinct origin-node names one
// durability pull will resolve (and so, for novel names, create as local
// nodes rows). A real volume's content originates on a handful of nodes;
// the cap is deliberately generous and exists only to convert a runaway
// peer into a loud refusal rather than to police a legitimate topology.
const maxOriginNodesPerPull = 256

// DurabilityPullReport summarises one durability metadata pull from a
// peer: how many entries (vector components and freshness coordinates)
// were fetched, how many landed locally (advanced or re-confirmed), and
// which components were refused as rewinds. A fetched entry the pull leaves
// out counts under neither.
type DurabilityPullReport struct {
	Volume  string
	Peer    string
	Fetched int
	Applied int
	Rewinds []DurabilityRewind
}

// DurabilityRewind is one component the pull refused because the peer
// reported a value below the locally recorded one. The local value
// stays; re-running with the allow-rewind opt-in accepts the peer's.
type DurabilityRewind struct {
	Destination string
	OriginNode  string
	Current     int64
	Attempted   int64
}

func (r DurabilityRewind) String() string {
	return fmt.Sprintf("destination %s origin %s: recorded %d, peer reports %d",
		r.Destination, r.OriginNode, r.Current, r.Attempted)
}

// PullDurability fetches the peer's destination durability vectors for
// the volume and merges them into the local destination_run_ids under
// the same destination names — peers and destinations share one flat target
// namespace, so a component about a destination only the peer can see
// lands as locally cached evidence that status shows offline; the offload
// gate reads this node's own records alone. The merge is metadata-only and
// monotonic: each component routes through the watermark store, refused
// rewinds are reported on the result (not applied), and allowRewind is the
// explicit recovery override.
//
// A destination that bears this node's own name is left out. So are the
// components of a destination this node has a successful whole-volume push
// to, which come from this node's own pushes and verify passes alone.
//
// The standalone `peer-sync pull-durability` command and the automatic
// post-close pull share this implementation.
func PullDurability(ctx context.Context, s *store.Store, vol *config.Volume, node *config.Node, allowRewind bool) (DurabilityPullReport, error) {
	v, err := s.GetVolumeByName(ctx, vol.Name)
	if err != nil {
		if store.IsNotFound(err) {
			return DurabilityPullReport{}, fmt.Errorf("volume %q has no local index row; index it before pulling durability", vol.Name)
		}
		return DurabilityPullReport{}, fmt.Errorf("lookup volume %q: %w", vol.Name, err)
	}
	return pullDurability(ctx, s, newNodeClient(node), vol.Name, v.ID, node.Name, allowRewind)
}

// pullDurability is the transport-injected body of PullDurability,
// shared with the node-sync driver (which already holds a client).
func pullDurability(ctx context.Context, s *store.Store, client *nodeClient, volumeName string, volumeID int64, peerName string, allowRewind bool) (DurabilityPullReport, error) {
	rep := DurabilityPullReport{Volume: volumeName, Peer: peerName}
	resp, err := client.durability(ctx, syncproto.DurabilityRequest{Volume: volumeName})
	if err != nil {
		return rep, err
	}
	sourceNode, err := s.GetOrCreateOriginNode(ctx, peerName)
	if err != nil {
		return rep, fmt.Errorf("resolve source peer %q: %w", peerName, err)
	}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		return rep, fmt.Errorf("lookup self node: %w", err)
	}
	rep.Fetched = len(resp.Components) + len(resp.Freshness)
	originIDs := make(map[string]int64, 4)
	resolveOrigin := func(name string) (int64, error) {
		if id, ok := originIDs[name]; ok {
			return id, nil
		}
		// GetOrCreateOriginNode creates a local nodes row for any name
		// not seen before. Bound how many distinct origins one pull will
		// resolve so a peer bug (or hostile peer) flooding novel names
		// cannot grow the local nodes table without limit — a real
		// volume references only a handful of origins. Fails the pull
		// rather than truncating, so the cap is observable.
		if len(originIDs) >= maxOriginNodesPerPull {
			return 0, fmt.Errorf("durability pull names more than %d distinct origin nodes; refusing to create unbounded node rows from one pull", maxOriginNodesPerPull)
		}
		node, err := s.GetOrCreateOriginNode(ctx, name)
		if err != nil {
			return 0, fmt.Errorf("resolve origin node %q: %w", name, err)
		}
		originIDs[name] = node.ID
		return node.ID, nil
	}
	for _, c := range resp.Components {
		if err := validateComponent(c); err != nil {
			return rep, fmt.Errorf("component %+v: %w", c, err)
		}
		if c.Destination == self.Name {
			continue
		}
		pushed, err := pushedHere(ctx, s, volumeID, c.Destination)
		if err != nil {
			return rep, err
		}
		if pushed {
			continue
		}
		nodeID, err := resolveOrigin(c.OriginNode)
		if err != nil {
			return rep, err
		}
		err = s.UpsertDestinationRunIDPulled(ctx, volumeID, c.Destination, nodeID, c.OriginRun, relayedMethod(c), sourceNode.ID, c.VerifiedAtNs, allowRewind)
		var rewind *store.DestinationRewindError
		if errors.As(err, &rewind) {
			rep.Rewinds = append(rep.Rewinds, DurabilityRewind{
				Destination: c.Destination,
				OriginNode:  c.OriginNode,
				Current:     rewind.Current,
				Attempted:   rewind.Attempted,
			})
			continue
		}
		if err != nil {
			return rep, fmt.Errorf("apply component for destination %q origin %q: %w", c.Destination, c.OriginNode, err)
		}
		rep.Applied++
	}
	for _, f := range resp.Freshness {
		if err := validateFreshness(f); err != nil {
			return rep, fmt.Errorf("freshness %+v: %w", f, err)
		}
		if f.Destination == self.Name {
			continue
		}
		nodeID, err := resolveOrigin(f.OriginNode)
		if err != nil {
			return rep, err
		}
		if err := s.MergeDestinationPushFreshness(ctx, volumeID, f.Destination, nodeID, f.OriginRun); err != nil {
			return rep, fmt.Errorf("apply freshness for destination %q origin %q: %w", f.Destination, f.OriginNode, err)
		}
		rep.Applied++
	}
	return rep, nil
}

// relayedMethod is the verify method a pulled component is stored under.
// It is the responder's method verbatim, except a fingerprint-verified
// component is recorded as presence+size unless the responder relayed a
// positive verify cadence for the destination, which is what keeps that
// evidence re-confirmed (issue #155).
func relayedMethod(c syncproto.DurabilityComponent) string {
	if c.VerifyMethod == store.VerifyMethodFingerprint && c.VerifyEveryNs <= 0 {
		return store.VerifyMethodPresenceSize
	}
	return c.VerifyMethod
}

// pushedHere reports whether this node has pushed the volume to name, as
// either kind of target.
func pushedHere(ctx context.Context, s *store.Store, volumeID int64, name string) (bool, error) {
	for _, to := range []store.PushKind{store.PushToDestination, store.PushToPeer} {
		id, err := s.LastSuccessfulWholeVolumePushRunID(ctx, volumeID, name, to)
		if err != nil || id > 0 {
			return id > 0, err
		}
	}
	return false, nil
}

// validateComponent guards the wire-supplied component before it
// touches the local vector: destination and origin names are
// identities, the run id must be a positive origin-space id, and the
// verify method must be empty or a method this build recognises. The
// method check turns a peer bug or a version-skew method string into a
// loud error at the pull.
func validateComponent(c syncproto.DurabilityComponent) error {
	if c.Destination == "" {
		return errors.New("destination must be non-empty")
	}
	if !store.ValidNodeName(c.OriginNode) {
		return fmt.Errorf("origin_node %q is not a valid node name", c.OriginNode)
	}
	if c.OriginRun <= 0 {
		return fmt.Errorf("origin_run %d must be positive", c.OriginRun)
	}
	if c.VerifyMethod != "" && !store.KnownVerifyMethod(c.VerifyMethod) {
		return fmt.Errorf("verify_method %q is not a recognised verification method", c.VerifyMethod)
	}
	return nil
}

// validateFreshness guards a wire-supplied freshness coordinate before it
// merges into the local table: same identity and positive-run-id rules as
// validateComponent.
func validateFreshness(f syncproto.DurabilityFreshness) error {
	if f.Destination == "" {
		return errors.New("destination must be non-empty")
	}
	if !store.ValidNodeName(f.OriginNode) {
		return fmt.Errorf("origin_node %q is not a valid node name", f.OriginNode)
	}
	if f.OriginRun <= 0 {
		return fmt.Errorf("origin_run %d must be positive", f.OriginRun)
	}
	return nil
}
