package status

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/sqlitefiles"
	"github.com/mbertschler/squirrel/store"
)

// Counts is what status says about a volume that takes reading all its files.
// A dashboard counts apart from the report and hands the counts to the next
// ones.
type Counts struct {
	offload OffloadReadiness
	// selfMax is the highest run of this node's own content among the present
	// files.
	selfMax int64
	// known is the highest run per origin node the volume has ever had a file of,
	// above which a place reads as ahead.
	known map[int64]int64
	// missing and freed count per place the present and the freed files it lacks.
	missing, freed map[string]int
	// holdsFreed is set for each destination with a check that has a freed file.
	holdsFreed map[string]bool
	// history counts per destination the contents only the folder's history has
	// that are not on it. missing includes them.
	history map[string]int
	// unheld, accepted and unheldFirst are as on VolumeStatus.
	unheld, accepted int
	unheldFirst      string
	// waiting are the deletions that wait, by the machine they are for.
	waiting map[string]WaitingDeletions
	// old counts the files that wait in the folder's history.
	old OldVersions
	// changed is as on VolumeStatus.
	changed deletions.Changes
	// pending is set without a current count.
	pending bool
}

// Count reads the files of every indexed volume of the config, keyed by name.
func Count(ctx context.Context, s *store.Store, cfg *config.Config) (map[string]Counts, error) {
	_, refusal, err := buildKeys(ctx, s, cfg, time.Now())
	if err != nil {
		return nil, err
	}
	out := make(map[string]Counts, len(cfg.Volumes))
	for name, vol := range cfg.Volumes {
		dbVol, err := s.GetVolumeByName(ctx, name)
		if store.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("look up volume %q: %w", name, err)
		}
		ev, err := readFleetEvidence(ctx, s, dbVol.ID)
		if err != nil {
			return nil, err
		}
		if out[name], err = countVolume(ctx, s, cfg, vol, dbVol.ID, ev, refusal); err != nil {
			return nil, fmt.Errorf("count the files of %q: %w", name, err)
		}
	}
	return out, nil
}

// pendingCounts stands in for a volume without a current count.
func pendingCounts(vol *config.Volume) Counts {
	applicable := len(vol.OffloadRequires) > 0
	return Counts{pending: true, offload: OffloadReadiness{Applicable: applicable, Pending: applicable}}
}

func countVolume(ctx context.Context, s *store.Store, cfg *config.Config, vol *config.Volume, volID int64, ev fleetEvidence, refusal offload.KeyRefusal) (Counts, error) {
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		return Counts{}, err
	}
	idx, err := offload.LoadIndex(ctx, s, volID)
	if err != nil {
		return Counts{}, err
	}
	var c Counts
	if c.offload, err = countOffloadable(ctx, s, cfg, vol, volID, refusal, idx); err != nil {
		return Counts{}, err
	}
	places, err := countedPlaces(ctx, s, cfg, vol, volID, ev)
	if err != nil {
		return Counts{}, err
	}
	freed := c.countRows(idx, places, self.ID, cfg.Destinations)
	if err := c.countFreed(ctx, s, cfg, vol, volID, idx, places, freed); err != nil {
		return Counts{}, err
	}
	if err := c.countHistory(ctx, s, cfg, vol, idx); err != nil {
		return Counts{}, err
	}
	if err := c.countUnheld(ctx, s, cfg, volID, refusal, idx); err != nil {
		return Counts{}, err
	}
	if c.old, err = oldVersions(ctx, s, vol, volID); err != nil {
		return Counts{}, err
	}
	if c.changed, err = deletions.Changed(ctx, s, vol.Path, volID, vol.Ignored); err != nil {
		return Counts{}, err
	}
	c.waiting, err = waitingDeletions(ctx, s, cfg, vol, volID)
	return c, err
}

// countedPlaces is the coverage of every place a fleet row can describe.
func countedPlaces(ctx context.Context, s *store.Store, cfg *config.Config, vol *config.Volume, volID int64, ev fleetEvidence) (map[string]offload.Coverage, error) {
	names := map[string]bool{}
	for _, name := range orderedTargets(vol) {
		names[name] = true
	}
	for name := range ev.comps {
		names[name] = true
	}
	for name := range ev.peers {
		names[name] = true
	}
	places := make(map[string]offload.Coverage, len(names))
	for name := range names {
		var err error
		if places[name], err = placeCoverage(ctx, s, cfg, vol, volID, ev, name); err != nil {
			return nil, err
		}
	}
	return places, nil
}

func placeCoverage(ctx context.Context, s *store.Store, cfg *config.Config, vol *config.Volume, volID int64, ev fleetEvidence, name string) (offload.Coverage, error) {
	kind := targetKind(cfg, name)
	c := coverageOf(fleetComponents(ev.comps[name], kind))
	if contains(vol.SyncTo, name) {
		push, err := offload.LoadLastPush(ctx, s, volID, name, store.PushKindFor(kind == KindDestination))
		if err != nil {
			return offload.Coverage{}, err
		}
		c.Push = &push
	}
	var err error
	switch kind {
	case KindDestination:
		c.Lost, err = s.ContentsLostOn(ctx, name)
	case KindNode:
		c.Sent, err = s.ListInboundRuns(ctx, volID, name)
	}
	return c, err
}

func coverageOf(comps []store.DestinationRunID) offload.Coverage {
	c := offload.Coverage{Runs: make(map[int64]int64, len(comps))}
	for _, comp := range comps {
		c.Runs[comp.OriginNodeID] = comp.OriginRunID
	}
	return c
}

// countRows walks every row of the volume once and returns the freed ones. The
// reserved subtrees never travel, so they count nowhere. The side files of
// databases go to destinations only.
func (c *Counts) countRows(idx *offload.Index, places map[string]offload.Coverage, selfID int64, dests map[string]*config.Destination) (freed []store.FileRow) {
	c.known, c.missing = map[int64]int64{}, make(map[string]int, len(places))
	for name := range places {
		c.missing[name] = 0
	}
	for _, row := range idx.Superseded {
		if !offload.UnderReservedSubtree(row.Path) {
			c.see(idx.Origin(row))
		}
	}
	for path, row := range idx.Rows {
		if offload.UnderReservedSubtree(path) {
			continue
		}
		node, run := idx.Origin(row)
		c.see(node, run)
		if row.Status == store.StatusOffloaded {
			freed = append(freed, row)
		}
		if row.Status != store.StatusPresent {
			continue
		}
		side := sqlitefiles.SideFile(path, idx.Rows)
		if node == selfID && !side {
			c.selfMax = max(c.selfMax, run)
		}
		for name, coverage := range places {
			if !coverage.Holds(node, run, row) && (!side || dests[name] != nil) {
				c.missing[name]++
			}
		}
	}
	return freed
}

// countFreed counts per destination and target the freed files it lacks. A
// destination that keeps a record per file answers by its records, any other
// place by its coverage.
func (c *Counts) countFreed(ctx context.Context, s *store.Store, cfg *config.Config, vol *config.Volume, volID int64, idx *offload.Index, places map[string]offload.Coverage, freed []store.FileRow) error {
	c.freed, c.holdsFreed = map[string]int{}, map[string]bool{}
	if len(freed) == 0 {
		return nil
	}
	contents := make([]int64, len(freed))
	for i, row := range freed {
		contents[i] = row.ContentID
	}
	targets := orderedTargets(vol)
	for name, coverage := range places {
		d := cfg.Destinations[name]
		if d == nil && !contains(targets, name) {
			continue
		}
		var recorded map[int64]bool
		byRecords := d != nil
		if byRecords {
			var err error
			if recorded, err = s.ContentsRecordedOn(ctx, name, contents); err != nil {
				return err
			}
		} else if err := coverage.LoadPushed(ctx, s, volID, name, store.PushKindFor(d != nil), freed); err != nil {
			return err
		}
		for _, row := range freed {
			held := recorded[row.ContentID]
			if !byRecords {
				node, run := idx.Origin(row)
				held = coverage.HoldsFreed(node, run, row)
			}
			if !held {
				c.freed[name]++
			}
		}
		c.holdsFreed[name] = byRecords && c.freed[name] < len(freed)
	}
	return nil
}

// countHistory counts, for each destination this node pushes the volume to, the
// contents of its history that the destination lacks.
func (c *Counts) countHistory(ctx context.Context, s *store.Store, cfg *config.Config, vol *config.Volume, idx *offload.Index) error {
	only := historyOnly(idx)
	if len(only) == 0 {
		return nil
	}
	c.history = map[string]int{}
	for _, name := range vol.SyncTo {
		if cfg.Destinations[name] == nil {
			continue
		}
		recorded, err := s.ContentsRecordedOn(ctx, name, only)
		if err != nil {
			return err
		}
		c.history[name] = len(only) - len(recorded)
		c.missing[name] += c.history[name]
	}
	return nil
}

// historyOnly lists the contents of present files in the history that no present
// file of the folder has.
func historyOnly(idx *offload.Index) []int64 {
	counted := map[int64]bool{}
	for path, row := range idx.Rows {
		if row.Status == store.StatusPresent && !offload.UnderReservedSubtree(path) {
			counted[row.ContentID] = true
		}
	}
	var only []int64
	for path, row := range idx.Rows {
		if row.Status == store.StatusPresent && store.InHistory(path) && !counted[row.ContentID] {
			counted[row.ContentID] = true
			only = append(only, row.ContentID)
		}
	}
	return only
}

func (c *Counts) see(node, run int64) {
	c.known[node] = max(c.known[node], run)
}

// countUnheld counts the freed files that no configured destination or machine
// is proven to hold, apart from those with a tombstone.
func (c *Counts) countUnheld(ctx context.Context, s *store.Store, cfg *config.Config, volID int64, refusal offload.KeyRefusal, idx *offload.Index) error {
	unheld, err := offload.Unheld(ctx, s, offload.UnheldOptions{
		VolumeID:     volID,
		Index:        idx,
		Destinations: cfg.Destinations,
		Machines:     slices.Sorted(maps.Keys(cfg.Nodes)),
		KeyRefusal:   refusal,
	})
	if err != nil {
		return fmt.Errorf("find the offloaded files nothing holds: %w", err)
	}
	for _, u := range unheld {
		if u.TombstonedAtNs != 0 {
			c.accepted++
			continue
		}
		if c.unheld == 0 {
			c.unheldFirst = u.Path
		}
		c.unheld++
	}
	return nil
}

func countOffloadable(ctx context.Context, s *store.Store, cfg *config.Config, vol *config.Volume, volID int64, refusal offload.KeyRefusal, idx *offload.Index) (OffloadReadiness, error) {
	r, err := offload.Readiness(ctx, s, offload.ReadinessOptions{
		VolumeID:       volID,
		Index:          idx,
		Require:        vol.OffloadRequires,
		RequireDests:   cfg.Destinations,
		Nodes:          cfg.Nodes,
		KeyRefusal:     refusal,
		MaxEvidenceAge: vol.OffloadMaxEvidenceAge,
		MinAge:         vol.OffloadMinAge,
	})
	if err != nil {
		return OffloadReadiness{}, fmt.Errorf("offload readiness for %q: %w", vol.Name, err)
	}
	return OffloadReadiness{
		Applicable:       r.Applicable,
		OffloadableFiles: r.OffloadableFiles,
		OffloadableBytes: r.OffloadableBytes,
		PresentFiles:     r.PresentFiles,
		PresentBytes:     r.PresentBytes,
		RefusedFiles:     r.RefusedFiles,
	}, nil
}
