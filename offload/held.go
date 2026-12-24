package offload

import (
	"cmp"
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
// or when a required target that is not a destination configured here passes
// the offload gate on evidence from before the file was offloaded.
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
	for _, row := range rows {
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
	slices.SortFunc(out, func(a, b store.FileRow) int { return cmp.Compare(a.Path, b.Path) })
	return out, nil
}

// holders is what may hold the offloaded files of one volume.
type holders struct {
	store        *store.Store
	volumeID     int64
	destinations []string
	targets      []*requiredTarget
}

// requiredTarget is a required target that is not a destination configured
// here: a peer, or a target only a peer reaches.
type requiredTarget struct {
	name string
	gate *gate
	// pushes are the successful pushes from this node to the target, oldest
	// first, and advances every change of its durability vector.
	pushes   []int64
	advances []store.DestinationRunIDHistory
}

func loadHolders(ctx context.Context, s *store.Store, opts UnheldOptions) (*holders, error) {
	h := &holders{store: s, volumeID: opts.VolumeID}
	for _, name := range slices.Sorted(maps.Keys(opts.Destinations)) {
		if name != opts.Without && opts.Destinations[name].Verifiable() {
			h.destinations = append(h.destinations, name)
		}
	}
	for _, name := range opts.Require {
		if _, configured := opts.Destinations[name]; configured || name == opts.Without {
			continue
		}
		t, err := loadRequiredTarget(ctx, s, opts.VolumeID, name)
		if err != nil {
			return nil, err
		}
		h.targets = append(h.targets, t)
	}
	return h, nil
}

func loadRequiredTarget(ctx context.Context, s *store.Store, volumeID int64, name string) (*requiredTarget, error) {
	g, err := loadGate(ctx, s, volumeID, []string{name}, store.NowNs(), 0)
	if err != nil {
		return nil, err
	}
	pushes, err := s.ListSuccessfulPushRunIDs(ctx, volumeID, name)
	if err != nil {
		return nil, fmt.Errorf("list pushes to %q: %w", name, err)
	}
	advances, err := s.ListDestinationRunIDHistory(ctx, volumeID, name)
	if err != nil {
		return nil, fmt.Errorf("list durability advances of %q: %w", name, err)
	}
	return &requiredTarget{name: name, gate: g, pushes: pushes, advances: advances}, nil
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
	for _, t := range h.targets {
		held, err := h.targetHolds(ctx, t, row)
		if err != nil || held {
			return held, err
		}
	}
	return false, nil
}

// targetHolds runs the offload gate, which is written for present files, on an
// offloaded row as of its offload run. For a target this node pushes to, a
// push has to fall between the file's appearance and that run: pushes send
// present files only, while the vector of a later push covers the file's run
// all the same. For any other target the vector has to have covered the file
// before the offload run started.
func (h *holders) targetHolds(ctx context.Context, t *requiredTarget, row store.FileRow) (bool, error) {
	if !row.StatusChangedRunID.Valid {
		return false, nil
	}
	offloadRun := row.StatusChangedRunID.Int64
	t.gate.lastPush[t.name] = 0
	if len(t.pushes) > 0 {
		before, _ := slices.BinarySearch(t.pushes, offloadRun)
		if before == 0 {
			return false, nil
		}
		appeared, err := h.appearedRunID(ctx, row)
		if err != nil {
			return false, err
		}
		t.gate.lastPush[t.name] = t.pushes[before-1]
		row.StatusChangedRunID.Int64 = appeared
	} else {
		covered, err := h.coveredBefore(ctx, t, row, offloadRun)
		if err != nil || !covered {
			return false, err
		}
	}
	failures, err := t.gate.check(ctx, row)
	return err == nil && len(failures) == 0, err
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

// coveredBefore reports whether the target's vector reached the row's content
// before the offload run started.
func (h *holders) coveredBefore(ctx context.Context, t *requiredTarget, row store.FileRow, offloadRun int64) (bool, error) {
	originNode, originRun, err := t.gate.origin(ctx, row)
	if err != nil {
		return false, err
	}
	run, err := h.store.GetRun(ctx, offloadRun)
	if err != nil {
		return false, fmt.Errorf("lookup offload run %d: %w", offloadRun, err)
	}
	return slices.ContainsFunc(t.advances, func(a store.DestinationRunIDHistory) bool {
		return a.OriginNodeID == originNode && a.OriginRunID >= originRun && a.AtNs < run.StartedAtNs
	}), nil
}
