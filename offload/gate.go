package offload

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// component is one durability-vector entry this node recorded itself: the
// highest origin run covered for an origin node, the verification method that
// advanced it, and the wall-clock of the last write that carried a verify
// method or advanced the run (NULL when unknown), which the time-based
// staleness policy reads.
type component struct {
	coveredRun int64
	method     string
	verifiedAt sql.NullInt64
}

// gate is the offline durability evidence for one invocation: the self
// node (the coordinate content with NULL origin counts under) and, per
// required target, the durability vector and the last successful
// whole-volume push of this node, loaded once up front. All of it comes from
// this node's own pushes and verify passes; the gate makes no network calls.
type gate struct {
	store    *store.Store
	volumeID int64
	self     store.Node
	require  []string
	vectors  map[string]map[int64]component // target → origin node id → component
	lastPush map[string]store.Run           // target → last whole-volume push run
	// recentEnds holds the end, unset while there is none, of every run that
	// had not ended before the oldest of those pushes started.
	recentEnds map[int64]sql.NullInt64
	nodeNames  map[int64]string
	// dests are the destinations the config declares; any other target is a
	// peer node. encrypted names the required ones it declares encrypted.
	dests      map[string]*config.Destination
	encrypted  map[string]bool
	keyRefusal KeyRefusal
	// introductionRun and readProofKeys read what check needs of one content:
	// from the store, so offload sees it right before it deletes, or from the
	// bulk read of readInBulk.
	introductionRun func(ctx context.Context, contentID int64) (int64, error)
	readProofKeys   func(ctx context.Context, contentID int64, target string) ([][]string, error)
	// nowNs is the invocation's wall-clock, captured once so every
	// candidate's staleness is judged against one instant and tests can
	// inject a fixed time.
	nowNs int64
	// maxEvidenceAge, when positive, refuses a component whose
	// verified_at_ns is older than nowNs − maxEvidenceAge.
	// Zero disables the time-based policy — the opt-in default, so the
	// version-vector gate behaves exactly as before.
	maxEvidenceAge time.Duration
}

func loadGate(ctx context.Context, s *store.Store, volumeID int64, require []string, dests map[string]*config.Destination, refusal KeyRefusal, nowNs int64, maxEvidenceAge time.Duration) (*gate, error) {
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		return nil, fmt.Errorf("lookup self node: %w", err)
	}
	g := &gate{
		store:          s,
		volumeID:       volumeID,
		self:           self,
		require:        require,
		dests:          dests,
		vectors:        make(map[string]map[int64]component, len(require)),
		lastPush:       make(map[string]store.Run, len(require)),
		nodeNames:      map[int64]string{self.ID: self.Name},
		encrypted:      make(map[string]bool, len(require)),
		keyRefusal:     orNoKeys(refusal),
		readProofKeys:  s.ContentProofKeys,
		nowNs:          nowNs,
		maxEvidenceAge: maxEvidenceAge,
	}
	g.introductionRun = func(ctx context.Context, contentID int64) (int64, error) {
		return s.ContentIntroductionRunID(ctx, volumeID, contentID)
	}
	for _, target := range require {
		g.encrypted[target] = dests[target] != nil && dests[target].Encrypted
		components, err := s.ListDestinationRunIDs(ctx, volumeID, target)
		if err != nil {
			return nil, fmt.Errorf("load durability vector for %q: %w", target, err)
		}
		vector := make(map[int64]component, len(components))
		for _, c := range components {
			if !c.CountsAsProof(dests[target] != nil) {
				continue
			}
			vector[c.OriginNodeID] = component{coveredRun: c.OriginRunID, method: c.VerifyMethod, verifiedAt: c.VerifiedAtNs}
		}
		g.vectors[target] = vector

		push, err := s.LatestSuccessfulSyncRun(ctx, volumeID, target, store.PushKindFor(dests[target] != nil))
		if err != nil && !store.IsNotFound(err) {
			return nil, fmt.Errorf("load last push to %q: %w", target, err)
		}
		g.lastPush[target] = push
	}
	return g, g.loadRecentEnds(ctx)
}

func (g *gate) loadRecentEnds(ctx context.Context) error {
	oldest := g.nowNs
	for _, push := range g.lastPush {
		if push.ID != 0 {
			oldest = min(oldest, push.StartedAtNs)
		}
	}
	ends, err := g.store.ListRunEndsSince(ctx, oldest)
	if err != nil {
		return fmt.Errorf("load recent run ends: %w", err)
	}
	g.recentEnds = ends
	return nil
}

// check evaluates the gate for one present row. A target counts only when
// this node has pushed the volume there itself. Content with origin (N, r) is
// then durable on it when all four conditions hold:
//
//   - origin vector: the target's component for N covers r;
//   - evidence age: when a max evidence age is configured, the
//     component's verified_at_ns is within it — defence-in-depth against
//     a destination that was once durable but has not had its coverage
//     re-confirmed in wall-clock time;
//   - freshness: a successful whole-volume push of this node covers the run
//     in which the path last became present, and started after that run
//     ended, so a path re-acquired after the last push, or while it ran, is
//     held until a fresh push covers it;
//   - method: that component is content-verified, or a verified fingerprint
//     backs the gated content (see methodVerified).
//
// A content whose file on the target needs a key must have each of its keys
// too (see keyFailure).
//
// The file passes only when every required target satisfies all of them.
// The returned failures carry one entry per failing target — at most one
// per target, the first condition that refused it — and an empty slice
// means the gate passed.
func (g *gate) check(ctx context.Context, row store.FileRow) ([]Failure, error) {
	originNode, originRun, err := g.origin(ctx, row)
	if err != nil {
		return nil, err
	}
	var failures []Failure
	for _, target := range g.require {
		if g.lastPush[target].ID == 0 {
			failures = append(failures, neverPushedFailure(target))
			continue
		}
		comp, ok := g.vectors[target][originNode]
		switch {
		case !ok:
			failures = append(failures, g.noEvidenceFailure(ctx, target, originNode, originRun))
			continue
		case comp.coveredRun < originRun:
			failures = append(failures, g.behindFailure(ctx, target, comp, originNode, originRun))
			continue
		}
		if f, refused := g.staleEvidenceFailure(target, comp); refused {
			failures = append(failures, f)
			continue
		}
		if f, refused := g.freshnessFailure(target, row); refused {
			failures = append(failures, f)
			continue
		}
		if f, refused := g.overlapFailure(target, row); refused {
			failures = append(failures, f)
			continue
		}
		proofs, err := g.proofKeys(ctx, row.ContentID, target)
		if err != nil {
			return nil, err
		}
		records := judgeRecords(proofs, g.encrypted[target], g.keyRefusal)
		if f, refused := keyFailure(target, records); refused {
			failures = append(failures, f)
			continue
		}
		if !g.methodVerified(target, comp, records.counts) {
			failures = append(failures, g.notVerifiedFailure(ctx, target, comp, originNode))
		}
	}
	return failures, nil
}

// refuse assembles one target's refusal: what is wrong (summary), what
// clears it (advice), and the vector coordinates behind the decision (detail).
func (g *gate) refuse(target string, kind FailureKind, summary, detail string) Failure {
	return Failure{
		Target:  target,
		Kind:    kind,
		Summary: summary,
		Advice:  localRoute(target, kind),
		Detail:  detail,
	}
}

// NeverPushed words the case of a required target that this node has no
// successful whole-volume push to: what is wrong, and what to do about it.
func NeverPushed(target string) (summary, advice string) {
	return fmt.Sprintf("this machine has never pushed the volume to %s itself", target),
		fmt.Sprintf("sync it there from this machine, or take %s out of offload_requires", target)
}

func neverPushedFailure(target string) Failure {
	summary, advice := NeverPushed(target)
	return Failure{
		Target:  target,
		Kind:    FailureNotPushed,
		Summary: summary,
		Advice:  advice,
		Detail:  "no successful whole-volume push of this volume is on record here",
	}
}

// notVerifiedSection is where the verification guide lists each way a file
// can lack proof, with its repair.
const notVerifiedSection = `"When nothing verified proves a file" in the verification guide`

// localRoute phrases the fix for a refusal over a target this node pushes to.
func localRoute(target string, kind FailureKind) string {
	switch kind {
	case FailureNotVerified:
		return "see " + notVerifiedSection
	case FailureNotPushed:
		return fmt.Sprintf("the next whole-volume sync to %s covers it", target)
	case FailureEvidenceStale:
		return fmt.Sprintf("a verify pass over %s with nothing `unchecked` re-stamps the evidence here", target)
	default:
		return fmt.Sprintf("a whole-volume sync to %s records the evidence here", target)
	}
}

// noEvidenceFailure refuses a target whose durability vector says nothing
// at all about the content's origin node — the commonest refusal, and the
// one the internal vocabulary rendered as "missing component for origin X
// (need N)".
func (g *gate) noEvidenceFailure(ctx context.Context, target string, originNode, originRun int64) Failure {
	origin := g.nodeName(ctx, originNode)
	return g.refuse(target, FailureNoEvidence,
		fmt.Sprintf("no durability evidence yet: nothing records that %s holds content that originated on %s", target, origin),
		fmt.Sprintf("durability vector has no component for origin %s; it must cover origin run %d", origin, originRun))
}

// behindFailure refuses a target whose component for the origin exists
// but stops short of the run this content was introduced in.
func (g *gate) behindFailure(ctx context.Context, target string, comp component, originNode, originRun int64) Failure {
	origin := g.nodeName(ctx, originNode)
	return g.refuse(target, FailureEvidenceBehind,
		fmt.Sprintf("evidence is behind: %s's coverage of content from %s stops short of this file", target, origin),
		fmt.Sprintf("component covers origin %s through run %d, this content needs run %d",
			origin, comp.coveredRun, originRun))
}

// notVerifiedFailure refuses a file whose bytes nothing proves the target
// holds: no verified fingerprint backs its content, and the component does
// not vouch for it by itself.
func (g *gate) notVerifiedFailure(ctx context.Context, target string, comp component, originNode int64) Failure {
	return g.refuse(target, FailureNotVerified,
		fmt.Sprintf("not content-verified: nothing proves %s holds this file's bytes (evidence %q)",
			target, displayMethod(comp.method)),
		fmt.Sprintf("component for origin %s covers run %d with method %q; a verified fingerprint must back this content before offload",
			g.nodeName(ctx, originNode), comp.coveredRun, displayMethod(comp.method)))
}

// staleEvidenceFailure refuses the target when a max evidence age is
// configured and the component's verification is older than that age in
// wall-clock time — the time-based staleness policy (issue #131), a
// complement to the version-vector coverage check above. loadGate keeps only
// components that carry a verification time. A zero maxEvidenceAge disables
// the policy entirely. The bool reports whether the target was refused.
func (g *gate) staleEvidenceFailure(target string, comp component) (Failure, bool) {
	if g.maxEvidenceAge <= 0 {
		return Failure{}, false
	}
	if comp.verifiedAt.Int64 < g.nowNs-int64(g.maxEvidenceAge) {
		age := time.Duration(g.nowNs - comp.verifiedAt.Int64)
		return g.refuse(target, FailureEvidenceStale,
			fmt.Sprintf("evidence is too old: %s's coverage has not been re-verified within this volume's %s limit", target, g.maxEvidenceAge),
			fmt.Sprintf("last verified %s ago, limit %s", age.Round(time.Second), g.maxEvidenceAge)), true
	}
	return Failure{}, false
}

// freshnessFailure refuses the target when no successful whole-volume push
// covers the run in which the path last became present, closing the
// re-acquisition hole: a path deleted, re-introduced, and re-indexed must
// not be claimed durable on the strength of an origin-vector component
// alone. The bool reports whether the target was refused.
func (g *gate) freshnessFailure(target string, row store.FileRow) (Failure, bool) {
	changed := becamePresentRunID(row)
	if g.lastPush[target].ID >= changed {
		return Failure{}, false
	}
	return g.refuse(target, FailureNotPushed,
		fmt.Sprintf("not pushed since this file appeared: the last whole-volume sync to %s predates the file's current presence here", target),
		fmt.Sprintf("last whole-volume push run %d is below the became-present run %d", g.lastPush[target].ID, changed)), true
}

// overlapFailure refuses the target unless the run in which the path last
// became present ended before the last push to the target started. A run
// commits its files any time before it ends, so a push that started earlier
// can have listed what to send without this one. The bool reports whether the
// target was refused.
func (g *gate) overlapFailure(target string, row store.FileRow) (Failure, bool) {
	push, changed := g.lastPush[target], becamePresentRunID(row)
	ended, recent := g.recentEnds[changed]
	switch {
	case !recent || ended.Valid && ended.Int64 < push.StartedAtNs:
		return Failure{}, false
	case !ended.Valid:
		f := g.refuse(target, FailureNotPushed,
			"not pushed since this file appeared: the run that brought it here has not ended",
			fmt.Sprintf("run %d has not ended", changed))
		f.Advice = fmt.Sprintf("once that run has ended, the next whole-volume sync to %s covers it", target)
		return f, true
	}
	return g.refuse(target, FailureNotPushed,
		fmt.Sprintf("not pushed since this file appeared: the last whole-volume sync to %s started before the run that brought it here had ended", target),
		fmt.Sprintf("last whole-volume push run %d started before run %d ended", push.ID, changed)), true
}

// becamePresentRunID is the run in which the path last became present. A row
// with no recorded status_changed_run_id (a pre-v18 row never re-stamped)
// counts as present since first_seen, the conservative floor.
func becamePresentRunID(row store.FileRow) int64 {
	if row.StatusChangedRunID.Valid {
		return row.StatusChangedRunID.Int64
	}
	return row.FirstSeenRunID
}

// proofKeys returns the keys of each verified fingerprint of the content on the
// target. Upload records belong to a destination; on a peer node, records under
// its name are those of a destination that had the name before.
func (g *gate) proofKeys(ctx context.Context, contentID int64, target string) ([][]string, error) {
	if g.dests[target] == nil {
		return nil, nil
	}
	proofs, err := g.readProofKeys(ctx, contentID, target)
	if err != nil {
		return nil, fmt.Errorf("load fingerprint for content %d on %q: %w", contentID, target, err)
	}
	return proofs, nil
}

// methodVerified reports whether the target's component for this row
// rests on genuine content verification. recordCounts is judgeRecords' answer
// for the row's content on the target.
//
// On a target the config declares encrypted, only such a record counts.
//
// A peer-blake3 component passes directly. A presence+size or
// fingerprint-verified one passes for a row only while a verified fingerprint
// backs that row's content on the target: a remote_objects row, a remote_packs
// row for the content's pack, or a mirror copy's remote_paths row. Any other
// method (a kopia-verify or size+mtime push, or an unknown/pre-v19 component)
// does not gate.
func (g *gate) methodVerified(target string, comp component, recordCounts bool) bool {
	if g.encrypted[target] {
		return recordCounts
	}
	switch comp.method {
	case store.VerifyMethodFingerprint, store.VerifyMethodPresenceSize:
	default:
		return store.ContentVerifiedMethod(comp.method)
	}
	return recordCounts
}

// displayMethod renders a possibly-empty method for a failure message.
func displayMethod(method string) string {
	if method == "" {
		return "unknown"
	}
	return method
}

// origin resolves the row's content to its origin coordinate (node,
// run). Content with a recorded origin uses it verbatim; content with
// NULL (or partially NULL) origin is locally introduced and counts
// under the self node at its introduction run — the content's earliest
// first_seen_run_id in the volume, the same coordinate
// AdvanceDestinationVector and the peer-sync sender use, so the gate
// compares against exactly what the vectors were advanced with.
func (g *gate) origin(ctx context.Context, row store.FileRow) (int64, int64, error) {
	if row.OriginNodeID.Valid && row.OriginRunID.Valid {
		return row.OriginNodeID.Int64, row.OriginRunID.Int64, nil
	}
	intro, err := g.introductionRun(ctx, row.ContentID)
	if err != nil {
		return 0, 0, fmt.Errorf("introduction run for content %d: %w", row.ContentID, err)
	}
	return g.self.ID, intro, nil
}

// nodeName resolves an origin node id to its name for the failure
// messages, cached per invocation. A lookup failure degrades to the
// numeric id — the gate decision is already made, naming is cosmetic.
func (g *gate) nodeName(ctx context.Context, nodeID int64) string {
	if name, ok := g.nodeNames[nodeID]; ok {
		return name
	}
	name := fmt.Sprintf("node-%d", nodeID)
	node, err := g.store.GetNodeByID(ctx, nodeID)
	if err == nil {
		name = node.Name
	} else if !errors.Is(err, sql.ErrNoRows) {
		return name
	}
	g.nodeNames[nodeID] = name
	return name
}
