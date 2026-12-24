package offload

import (
	"context"
	"database/sql"
	"encoding/json"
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
// or when a required target that is not a destination configured here was
// checked by the offload that freed the file and still passes the gate.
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
	destinations []string
	// gate requires the targets of the policy that are not destinations
	// configured here: peers, and targets only a peer reaches.
	gate *gate
	// checked lists, per offload run, the targets its gate checked.
	checked map[int64][]string
}

func loadHolders(ctx context.Context, s *store.Store, opts UnheldOptions) (*holders, error) {
	h := &holders{store: s, checked: map[int64][]string{}}
	for name := range opts.Destinations {
		if name != opts.Without {
			h.destinations = append(h.destinations, name)
		}
	}
	var targets []string
	for _, name := range opts.Require {
		if _, configured := opts.Destinations[name]; !configured {
			targets = append(targets, name)
		}
	}
	var err error
	h.gate, err = loadGate(ctx, s, opts.VolumeID, targets, store.NowNs(), 0)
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
	return h.targetHolds(ctx, row)
}

// targetHolds reports whether a target the offload of the row checked still
// passes the gate. The row's status_changed_run_id names that offload run, and
// the run proved freshness against what came before it, so the gate reads the
// row without it.
func (h *holders) targetHolds(ctx context.Context, row store.FileRow) (bool, error) {
	checked, err := h.checkedBy(ctx, row.StatusChangedRunID.Int64)
	if err != nil {
		return false, err
	}
	row.StatusChangedRunID = sql.NullInt64{}
	failures, err := h.gate.check(ctx, row)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(h.gate.require, func(target string) bool {
		return slices.Contains(checked, target) &&
			!slices.ContainsFunc(failures, func(f Failure) bool { return f.Target == target })
	}), nil
}

// checkedBy returns the targets the gate of an offload run checked. A run
// whose line is absent or unreadable checked none.
func (h *holders) checkedBy(ctx context.Context, runID int64) ([]string, error) {
	if names, ok := h.checked[runID]; ok {
		return names, nil
	}
	audit, err := h.store.ListRunAudit(ctx, runID)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, a := range audit {
		if a.Transition == store.TransitionOffloadTargets && json.Unmarshal([]byte(a.Note.String), &names) != nil {
			names = nil
		}
	}
	h.checked[runID] = names
	return names, nil
}
