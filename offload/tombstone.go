package offload

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/mbertschler/squirrel/store"
)

// Traced is an offloaded file that nothing is proven to hold, with where the
// index has it besides.
type Traced struct {
	UnheldFile
	// LostAt are the places whose copy was found lost, and MaybeAt the ones that
	// may still have one, each in name order.
	LostAt  []string
	MaybeAt []MaybePlace
	// InFolder is set when a file is at its path in its own folder.
	InFolder bool
	// TombstonedAtNs is when the latest tombstone of the file was placed, where
	// one counts, and zero otherwise.
	TombstonedAtNs int64
}

// Gone reports that the file has a tombstone which counts.
func (t Traced) Gone() bool { return t.TombstonedAtNs != 0 }

// Unclear reports that something may still have a copy of the file.
func (t Traced) Unclear() bool { return len(t.MaybeAt) > 0 || len(t.AwayIn) > 0 || t.InFolder }

// MaybePlace is a destination or machine that may still have a file.
type MaybePlace struct {
	Name string
	// ReportedBy is the machine whose report alone says so, and empty where this
	// machine has a record of its own.
	ReportedBy string
}

// Survey is what stands of a volume's offloaded files under the selected paths.
type Survey struct {
	// Unheld are the files nothing is proven to hold, in path order.
	Unheld []Traced
	// Past are the tombstoned files that are something else than unheld now.
	Past []store.Tombstone
	// Safe are the paths under which every offloaded file is safe.
	Safe []string
}

// DropTombstoned returns the unheld files of the volume without a tombstone
// which counts.
func DropTombstoned(ctx context.Context, s *store.Store, volumeID int64, unheld []UnheldFile) ([]UnheldFile, error) {
	if len(unheld) == 0 {
		return nil, nil
	}
	tombstones, err := s.ListTombstones(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	gone := map[store.FreedKey]bool{}
	for _, t := range tombstones {
		gone[store.FreedKey{Path: t.Path, ContentID: t.ContentID}] = t.Counts
	}
	return slices.DeleteFunc(slices.Clone(unheld), func(u UnheldFile) bool {
		return gone[store.FreedKey{Path: u.Path, ContentID: u.ContentID}]
	}), nil
}

// SurveyTombstones reads the volume's offloaded files under paths, all of them
// without paths. A path that matches no offloaded file is an error.
func SurveyTombstones(ctx context.Context, s *store.Store, volume store.Volume, paths []string, opts UnheldOptions) (Survey, error) {
	selectors, err := cleanSelectors(paths)
	if err != nil {
		return Survey{}, err
	}
	opts.VolumeID = volume.ID
	if opts.Index, err = LoadIndex(ctx, s, volume.ID); err != nil {
		return Survey{}, err
	}
	unheld, err := Unheld(ctx, s, opts)
	if err != nil {
		return Survey{}, err
	}
	traced, err := trace(ctx, s, volume, opts.Index, unheld)
	if err != nil {
		return Survey{}, err
	}
	tombstones, err := s.ListTombstones(ctx, volume.ID)
	if err != nil {
		return Survey{}, err
	}
	return selectSurvey(volume.Name, selectors, opts.Index, traced, tombstones)
}

func selectSurvey(volume string, selectors []string, idx *Index, traced []Traced, tombstones []store.Tombstone) (Survey, error) {
	selected := func(path string) bool {
		_, ok := matchSelector(path, selectors)
		return ok || len(selectors) == 0
	}
	var out Survey
	unheld := map[store.FreedKey]int{}
	for _, t := range traced {
		if selected(t.Path) {
			unheld[store.FreedKey{Path: t.Path, ContentID: t.ContentID}] = len(out.Unheld)
			out.Unheld = append(out.Unheld, t)
		}
	}
	for _, t := range tombstones {
		i, is := unheld[store.FreedKey{Path: t.Path, ContentID: t.ContentID}]
		switch {
		case is && t.Counts:
			out.Unheld[i].TombstonedAtNs = t.PlacedAtNs
		case selected(t.Path):
			out.Past = append(out.Past, t)
		}
	}
	freed, _ := freedRows(idx)
	for _, sel := range selectors {
		under := func(path string) bool { _, ok := matchSelector(path, []string{sel}); return ok }
		if !slices.ContainsFunc(freed, func(r store.FileRow) bool { return under(r.Path) }) {
			return Survey{}, fmt.Errorf("no offloaded file of volume %q is at %q, and nothing was changed", volume, sel)
		}
		if !slices.ContainsFunc(out.Unheld, func(t Traced) bool { return under(t.Path) }) {
			out.Safe = append(out.Safe, sel)
		}
	}
	return out, nil
}

// trace looks up where the index has each of the volume's unheld files.
func trace(ctx context.Context, s *store.Store, volume store.Volume, idx *Index, unheld []UnheldFile) ([]Traced, error) {
	if len(unheld) == 0 {
		return nil, nil
	}
	rows := make([]store.FileRow, len(unheld))
	contents := make([]int64, len(unheld))
	for i, u := range unheld {
		rows[i], contents[i] = u.FileRow, u.ContentID
	}
	records, err := s.ContentPlaces(ctx, contents)
	if err != nil {
		return nil, err
	}
	places, err := unrecordedPlaces(ctx, s, volume.ID, rows)
	if err != nil {
		return nil, err
	}
	out := make([]Traced, len(unheld))
	for i, u := range unheld {
		t := Traced{UnheldFile: u}
		info, err := os.Lstat(filepath.Join(volume.Path, u.Path))
		t.InFolder = err == nil && info.Mode().IsRegular()
		recorded := records[u.ContentID]
		for _, name := range slices.Sorted(maps.Keys(recorded)) {
			if recorded[name] {
				t.LostAt = append(t.LostAt, name)
			} else {
				t.MaybeAt = append(t.MaybeAt, MaybePlace{Name: name})
			}
		}
		node, run := idx.Origin(u.FileRow)
		for _, p := range places {
			if _, answered := recorded[p.name]; !answered {
				p.judge(node, run, &t)
			}
		}
		out[i] = t
	}
	return out, nil
}

// unrecordedPlace is a place as far as it answers without a record per file: by
// what was pushed there or came from there, whether a check has confirmed it or
// not.
type unrecordedPlace struct {
	name string
	// asMachine and asDestination read the same coverage against the pushes of
	// either kind, since a name can have left the config.
	asMachine, asDestination Coverage
	// reported has per origin node the highest run another machine says the
	// place covers, and reportedBy that machine.
	reported   map[int64]int64
	reportedBy string
}

func (p unrecordedPlace) judge(node, run int64, t *Traced) {
	switch {
	case p.asMachine.lostFreed(t.FileRow):
		t.LostAt = append(t.LostAt, p.name)
	case p.asMachine.HoldsFreed(node, run, t.FileRow) || p.asDestination.HoldsFreed(node, run, t.FileRow):
		t.MaybeAt = append(t.MaybeAt, MaybePlace{Name: p.name})
	case p.reported[node] >= run:
		t.MaybeAt = append(t.MaybeAt, MaybePlace{Name: p.name, ReportedBy: p.reportedBy})
	}
}

func unrecordedPlaces(ctx context.Context, s *store.Store, volumeID int64, freed []store.FileRow) ([]unrecordedPlace, error) {
	names, err := s.ListVolumePlaces(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	out := make([]unrecordedPlace, len(names))
	for i, name := range names {
		if out[i], err = loadUnrecordedPlace(ctx, s, volumeID, name, freed); err != nil {
			return nil, fmt.Errorf("look up what %q may have: %w", name, err)
		}
	}
	return out, nil
}

func loadUnrecordedPlace(ctx context.Context, s *store.Store, volumeID int64, name string, freed []store.FileRow) (unrecordedPlace, error) {
	p := unrecordedPlace{name: name, reported: map[int64]int64{}}
	components, err := s.ListDestinationRunIDs(ctx, volumeID, name)
	if err != nil {
		return p, err
	}
	runs := map[int64]int64{}
	for _, c := range components {
		runs[c.OriginNodeID] = max(runs[c.OriginNodeID], c.OriginRunID)
		if !c.SourceNodeID.Valid {
			continue
		}
		source, err := s.GetNodeByID(ctx, c.SourceNodeID.Int64)
		if err != nil {
			return p, err
		}
		p.reported[c.OriginNodeID], p.reportedBy = c.OriginRunID, source.Name
	}
	sent, err := s.ListInboundRuns(ctx, volumeID, name)
	if err != nil {
		return p, err
	}
	p.asMachine = Coverage{Runs: runs, Sent: sent}
	p.asDestination = p.asMachine
	if err := p.asMachine.LoadPushed(ctx, s, volumeID, name, store.PushToPeer, freed); err != nil {
		return p, err
	}
	err = p.asDestination.LoadPushed(ctx, s, volumeID, name, store.PushToDestination, freed)
	return p, err
}
