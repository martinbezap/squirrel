package offload

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// UnheldOptions selects the volume Unheld walks and what may hold its files.
type UnheldOptions struct {
	VolumeID int64
	// Require is the volume's offload_requires policy, empty for a volume
	// the config doesn't declare.
	Require []string
	// Destinations are the destinations configured on this machine.
	Destinations map[string]*config.Destination
	// Without names the destination whose copies don't count.
	Without string
}

// Unheld returns the volume's offloaded files that nothing is proven to hold,
// in path order. A file is held when a present file on this machine has its
// content, when a destination other than Without has a verified record of it,
// or when a required target that is not a destination configured here has
// content-verified evidence covering it, recorded while the path held it.
func Unheld(ctx context.Context, s *store.Store, opts UnheldOptions) ([]store.FileRow, error) {
	h, err := loadHolders(ctx, s, opts)
	if err != nil {
		return nil, err
	}
	rows, err := s.LoadVolumeIndex(ctx, opts.VolumeID)
	if err != nil {
		return nil, err
	}
	var out []store.FileRow
	for _, path := range slices.Sorted(maps.Keys(rows)) {
		row := rows[path]
		if row.Status != store.StatusOffloaded {
			continue
		}
		held, err := h.holds(ctx, row)
		if err != nil {
			return nil, fmt.Errorf("find a holder of %s: %w", row.Path, err)
		}
		if !held {
			out = append(out, row)
		}
	}
	return out, nil
}

// holders is what may hold the offloaded files of one volume.
type holders struct {
	store        *store.Store
	volumeID     int64
	destinations []string
	// targets are the required targets that are not destinations configured
	// here: peers, and targets only a peer reaches. gate holds their
	// durability vectors, and advances every applied write of each.
	targets  []string
	gate     *gate
	advances map[string][]store.DestinationRunIDHistory
}

func loadHolders(ctx context.Context, s *store.Store, opts UnheldOptions) (*holders, error) {
	h := &holders{store: s, volumeID: opts.VolumeID, advances: map[string][]store.DestinationRunIDHistory{}}
	for name := range opts.Destinations {
		if name != opts.Without {
			h.destinations = append(h.destinations, name)
		}
	}
	for _, name := range opts.Require {
		if _, configured := opts.Destinations[name]; configured {
			continue
		}
		advances, err := s.ListDestinationRunIDHistory(ctx, opts.VolumeID, name)
		if err != nil {
			return nil, fmt.Errorf("list durability advances of %q: %w", name, err)
		}
		h.targets = append(h.targets, name)
		h.advances[name] = advances
	}
	var err error
	h.gate, err = loadGate(ctx, s, opts.VolumeID, h.targets, store.NowNs(), 0)
	return h, err
}

func (h *holders) holds(ctx context.Context, row store.FileRow) (bool, error) {
	observations, err := h.store.GetByBlake3(ctx, row.Blake3)
	if err != nil {
		return false, err
	}
	for _, o := range observations {
		if o.File.Status == store.StatusPresent {
			return true, nil
		}
	}
	for _, name := range h.destinations {
		verified, err := h.store.ContentFingerprintVerified(ctx, row.ContentID, name)
		if err != nil || verified {
			return verified, err
		}
	}
	for _, target := range h.targets {
		held, err := h.targetHolds(ctx, target, row)
		if err != nil || held {
			return held, err
		}
	}
	return false, nil
}

// targetHolds reports whether a required target's vector covers the row's
// content, content-verified, and already did while the path held it: between
// the start of the run it appeared in and the start of the run that offloaded
// it. Pushes send present files only, so a later vector covers the run of a
// file the target never got.
func (h *holders) targetHolds(ctx context.Context, target string, row store.FileRow) (bool, error) {
	if !row.StatusChangedRunID.Valid {
		return false, nil
	}
	originNode, originRun, err := h.gate.origin(ctx, row)
	if err != nil {
		return false, err
	}
	comp, ok := h.gate.vectors[target][originNode]
	if !ok || comp.coveredRun < originRun {
		return false, nil
	}
	if verified, err := h.gate.methodVerified(ctx, target, comp, row); err != nil || !verified {
		return false, err
	}
	appeared, err := h.appearedRunID(ctx, row)
	if err != nil {
		return false, err
	}
	from, err := h.runStart(ctx, appeared)
	if err != nil {
		return false, err
	}
	until, err := h.runStart(ctx, row.StatusChangedRunID.Int64)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(h.advances[target], func(a store.DestinationRunIDHistory) bool {
		return a.OriginNodeID == originNode && a.OriginRunID >= originRun && a.AtNs > from && a.AtNs < until
	}), nil
}

func (h *holders) runStart(ctx context.Context, runID int64) (int64, error) {
	run, err := h.store.GetRun(ctx, runID)
	if err != nil {
		return 0, fmt.Errorf("lookup run %d: %w", runID, err)
	}
	return run.StartedAtNs, nil
}

// appearedRunID is the run since which the path holds the row's content: its
// first sighting, or the later run that replaced other content with it again.
func (h *holders) appearedRunID(ctx context.Context, row store.FileRow) (int64, error) {
	history, err := h.store.ListHistoryByPath(ctx, h.volumeID, row.Path)
	if err != nil {
		return 0, err
	}
	appeared := row.FirstSeenRunID
	for _, earlier := range history {
		if earlier.Status == store.StatusSuperseded && earlier.StatusChangedRunID.Valid {
			appeared = max(appeared, earlier.StatusChangedRunID.Int64)
		}
	}
	return appeared, nil
}
