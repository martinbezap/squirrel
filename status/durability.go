package status

import (
	"context"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// buildDurability computes the durability of a volume on one target.
// Durability is tracked when the target is offload-required or when a vector
// component for it already exists; a non-required target with no recorded
// evidence returns nil (nothing to report).
func buildDurability(ctx context.Context, s *store.Store, in indexedVolume, vol *config.Volume, name string, kind TargetKind, now time.Time) (*Durability, error) {
	unpushed, err := canNeverFree(ctx, s, in.id, vol, name, kind)
	if err != nil {
		return nil, err
	}
	if unpushed {
		return neverPushedDurability(), nil
	}
	comp, hasComp, err := selfComponent(ctx, s, in.id, name, in.selfID)
	if err != nil {
		return nil, err
	}
	required := contains(vol.OffloadRequires, name)
	hasComp = hasComp && comp.CountsAsProof(kind == KindDestination)
	if !required && !hasComp {
		return nil, nil
	}
	d := &Durability{
		LocalContent:   in.counts.selfMax > 0,
		MaxEvidenceAge: vol.OffloadMaxEvidenceAge,
	}
	if in.counts.pending {
		d.LocalContent = hasComp
	}
	if hasComp {
		d.Method = comp.VerifyMethod
		d.EvidenceAge = evidenceAge(comp.VerifiedAtNs, now)
	}
	d.Stale = d.LocalContent && evidenceStale(d)
	if required {
		d.Durable = in.counts.offload.durableOn(name)
		if in.counts.history[name] > 0 {
			d.Durable = DurableNo
		}
		d.Level = requiredLevel(d.Durable)
	} else {
		d.Durable = in.counts.coveredOn(name, d.LocalContent, comp)
		d.Level = unrequiredLevel(d)
	}
	return d, nil
}

// evidenceStale reports whether a max-evidence-age policy is set and the
// covering component's verification is older than it. It is fail-closed: no
// component, and so no evidence age, counts as stale.
func evidenceStale(d *Durability) bool {
	if d.MaxEvidenceAge <= 0 {
		return false
	}
	if d.EvidenceAge == nil {
		return true
	}
	return *d.EvidenceAge > d.MaxEvidenceAge
}

func requiredLevel(answer Durable) Level {
	switch answer {
	case DurableYes:
		return LevelOK
	case DurableNo:
		return LevelWarn
	}
	return LevelNeutral
}

// coveredOn answers for a target offload never asks, by the files it lacks and
// the component of this node's own content there.
func (c Counts) coveredOn(name string, localContent bool, comp store.DestinationRunID) Durable {
	switch {
	case c.pending:
		return DurableUnknown
	case c.missing[name] > 0:
		return DurableNo
	case !localContent:
		return DurableNotApplicable
	case comp.OriginRunID >= c.selfMax:
		return DurableYes
	}
	return DurableNo
}

// offload never asks an unrequired target, so it never turns amber.
func unrequiredLevel(d *Durability) Level {
	if d.Durable == DurableYes && !d.Stale {
		return LevelOK
	}
	return LevelNeutral
}

// selfComponent returns the target's durability-vector component for this
// node's own origin — the coverage of locally-introduced content. The bool is
// false when the target has no component for the self node.
func selfComponent(ctx context.Context, s *store.Store, volID int64, name string, selfID int64) (store.DestinationRunID, bool, error) {
	comps, err := s.ListDestinationRunIDs(ctx, volID, name)
	if err != nil {
		return store.DestinationRunID{}, false, err
	}
	for _, c := range comps {
		if c.OriginNodeID == selfID {
			return c, true, nil
		}
	}
	return store.DestinationRunID{}, false, nil
}
