package status

import (
	"context"
	"fmt"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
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
	// missing counts per place the present files it lacks.
	missing map[string]int
	// holdsFreed is set for each destination with a check that has a freed file.
	holdsFreed map[string]bool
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
	c.countRows(idx, places, self.ID)
	c.holdsFreed, err = destinationsWithFreedFiles(ctx, s, cfg, volID)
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
	if kind != KindNode {
		return c, nil
	}
	var err error
	c.Sent, err = s.ListInboundRuns(ctx, volID, name)
	return c, err
}

func coverageOf(comps []store.DestinationRunID) offload.Coverage {
	c := offload.Coverage{Runs: make(map[int64]int64, len(comps))}
	for _, comp := range comps {
		c.Runs[comp.OriginNodeID] = comp.OriginRunID
	}
	return c
}

// countRows walks every row of the volume once. The reserved subtrees never
// travel, so they count nowhere.
func (c *Counts) countRows(idx *offload.Index, places map[string]offload.Coverage, selfID int64) {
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
		if row.Status != store.StatusPresent {
			continue
		}
		if node == selfID {
			c.selfMax = max(c.selfMax, run)
		}
		for name, coverage := range places {
			if !coverage.Holds(node, run, row) {
				c.missing[name]++
			}
		}
	}
}

func (c *Counts) see(node, run int64) {
	c.known[node] = max(c.known[node], run)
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

func destinationsWithFreedFiles(ctx context.Context, s *store.Store, cfg *config.Config, volID int64) (map[string]bool, error) {
	out := map[string]bool{}
	for name, d := range cfg.Destinations {
		if !d.Verifiable() {
			continue
		}
		holds, err := s.DestinationHoldsFreedFile(ctx, volID, name)
		if err != nil {
			return nil, err
		}
		out[name] = holds
	}
	return out, nil
}
