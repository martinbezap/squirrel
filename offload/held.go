package offload

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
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
	// Nodes are the names of the peers configured on this machine.
	Nodes []string
	// Destinations are the destinations configured on this machine.
	Destinations map[string]*config.Destination
	// Without names the destination whose copies don't count.
	Without string
}

// Unheld returns the volume's offloaded files that nothing is proven to hold,
// in path order. A file is held when a file on this machine has its content and
// is on disk as indexed, when a destination other than Without that can gate an
// offload has a verified record of it, or when a required peer was checked by the offload that freed
// the file, still passes the gate, and has no upload record of it.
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
	// gate requires the targets of the policy that are configured peers.
	gate *gate
	// checked lists, per offload run, the targets its gate checked.
	checked map[int64][]string
}

func loadHolders(ctx context.Context, s *store.Store, opts UnheldOptions) (*holders, error) {
	h := &holders{store: s, checked: map[int64][]string{}}
	for name, d := range opts.Destinations {
		if gates, _ := d.CanEverGateOffload(); gates && name != opts.Without {
			h.destinations = append(h.destinations, name)
		}
	}
	var peers []string
	for _, name := range opts.Require {
		if slices.Contains(opts.Nodes, name) {
			peers = append(peers, name)
		}
	}
	var err error
	h.gate, err = loadGate(ctx, s, opts.VolumeID, peers, nil, nil, store.NowNs(), 0)
	return h, err
}

func (h *holders) holds(ctx context.Context, row store.FileRow) (bool, error) {
	observations, err := h.store.GetByBlake3(ctx, row.Blake3)
	if err != nil {
		return false, err
	}
	for _, o := range observations {
		if o.File.Status == store.StatusPresent && onDisk(o) {
			return true, nil
		}
	}
	for _, name := range h.destinations {
		verified, err := h.store.ContentFingerprintVerified(ctx, row.ContentID, name)
		if err != nil || verified {
			return verified, err
		}
	}
	return h.peerHolds(ctx, row)
}

// onDisk reports whether a regular file with the row's size and modification
// time is at the row's path.
func onDisk(o store.FileWithVolume) bool {
	fi, err := os.Lstat(filepath.Join(o.Volume.Path, o.File.Path))
	return err == nil && fi.Mode().IsRegular() &&
		fi.Size() == o.File.SizeBytes && fi.ModTime().UnixNano() == o.File.MtimeNs
}

// peerHolds reports whether a peer the offload of the row checked still
// passes the gate. The row's status_changed_run_id names that offload run, and
// the run proved freshness against what came before it, so the gate reads the
// row without it. A peer sync writes no upload records, so records under a
// peer's name belong to a destination that had the name before.
func (h *holders) peerHolds(ctx context.Context, row store.FileRow) (bool, error) {
	checked, err := h.checkedBy(ctx, row.StatusChangedRunID.Int64)
	if err != nil {
		return false, err
	}
	row.StatusChangedRunID = sql.NullInt64{}
	failures, err := h.gate.check(ctx, row)
	if err != nil {
		return false, err
	}
	for _, peer := range h.gate.require {
		if !slices.Contains(checked, peer) || slices.ContainsFunc(failures, func(f Failure) bool { return f.Target == peer }) {
			continue
		}
		recorded, err := h.store.DestinationRecordsContent(ctx, row.ContentID, peer)
		if err != nil || !recorded {
			return err == nil, err
		}
	}
	return false, nil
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
