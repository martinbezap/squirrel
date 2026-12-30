package offload

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
)

// UnheldOptions selects the volume Unheld walks and what may hold its files.
type UnheldOptions struct {
	VolumeID int64
	// Index is the volume's rows when the caller has read them already.
	Index *Index
	// Destinations are the destinations configured on this machine.
	Destinations map[string]*config.Destination
	// Without names the destination whose copies don't count.
	Without string
	// Machines are the peer nodes that also count, by the coverage this machine
	// recorded there.
	Machines []string
	// KeyRefusal is as in Options.
	KeyRefusal KeyRefusal
}

// UnheldFile is an offloaded file that nothing is proven to hold.
type UnheldFile struct {
	store.FileRow
	// KeyRefused are the destinations with a verified record of the file that
	// keys keep from counting.
	KeyRefused []KeyRefused
	// TombstonedAtNs is when the latest tombstone that counts for the file was
	// placed, and zero without one.
	TombstonedAtNs int64
}

// KeyRefused is why the verified record a destination has of a file doesn't
// count, and what to do about it.
type KeyRefused struct {
	Destination, Summary, Advice string
}

// Unheld returns the volume's offloaded files that nothing is proven to hold,
// in path order. A file is held when a file on this machine has its content and
// is on disk as indexed, unless it waits in a history to be removed, when one of
// the destinations other than Without that can gate an offload has a verified
// record of it that counts for offload, or when one of the Machines covers it.
func Unheld(ctx context.Context, s *store.Store, opts UnheldOptions) ([]UnheldFile, error) {
	idx := opts.Index
	if idx == nil {
		var err error
		if idx, err = LoadIndex(ctx, s, opts.VolumeID); err != nil {
			return nil, err
		}
	}
	freed, contents := freedRows(idx)
	if len(freed) == 0 {
		return nil, nil
	}
	held, err := loadHolders(ctx, s, opts, freed, contents)
	if err != nil {
		return nil, err
	}
	var out []UnheldFile
	for _, row := range freed {
		node, run := idx.Origin(row)
		if held.machine(node, run, row) {
			continue
		}
		if holds, refused := held.destination(row.ContentID); !holds {
			out = append(out, UnheldFile{FileRow: row, KeyRefused: refused})
		}
	}
	out, err = withoutCopiesOnDisk(ctx, s, out)
	if err != nil || len(out) == 0 {
		return out, err
	}
	tombstoned, err := s.ListTombstoned(ctx, opts.VolumeID)
	for i := range out {
		out[i].TombstonedAtNs = tombstoned[store.FreedKey{Path: out[i].Path, ContentID: out[i].ContentID}]
	}
	return out, err
}

// Named returns the files that paths select, which match as the paths of an
// offload do. A path that selects none of files is an error.
func Named(files []store.FileRow, paths []string) ([]store.FileRow, error) {
	selectors, err := pathselect.Clean(paths)
	if err != nil {
		return nil, err
	}
	if len(selectors) == 0 {
		return nil, nil
	}
	selection := pathselect.Select(selectors)
	named := slices.DeleteFunc(slices.Clone(files), func(f store.FileRow) bool { return !selection.Takes(f.Path) })
	if missed := selection.Missed(); len(missed) > 0 {
		return nil, fmt.Errorf("no offloaded file without a proven copy is at %s, so nothing was changed", missed[0])
	}
	return named, nil
}

// freedRows returns the offloaded rows in path order, and their contents.
func freedRows(idx *Index) (rows []store.FileRow, contents []int64) {
	for _, path := range slices.Sorted(maps.Keys(idx.Rows)) {
		if row := idx.Rows[path]; row.Status == store.StatusOffloaded {
			rows, contents = append(rows, row), append(contents, row.ContentID)
		}
	}
	return rows, contents
}

// holders is what may hold the freed files besides a folder of this machine.
type holders struct {
	opts         UnheldOptions
	destinations []string
	// proofs are the keys of the verified records, per destination and content.
	proofs   map[string]map[int64][][]string
	machines []Coverage
}

func loadHolders(ctx context.Context, s *store.Store, opts UnheldOptions, freed []store.FileRow, contents []int64) (holders, error) {
	h := holders{opts: opts, proofs: map[string]map[int64][][]string{}}
	h.opts.KeyRefusal = orNoKeys(opts.KeyRefusal)
	for name, d := range opts.Destinations {
		if gates, _ := d.CanEverGateOffload(); gates && name != opts.Without {
			h.destinations = append(h.destinations, name)
		}
	}
	slices.Sort(h.destinations)
	for _, name := range h.destinations {
		var err error
		if h.proofs[name], err = s.ContentProofKeysOn(ctx, name, contents); err != nil {
			return holders{}, err
		}
	}
	for _, name := range opts.Machines {
		coverage, err := machineCoverage(ctx, s, opts.VolumeID, name, freed)
		if err != nil {
			return holders{}, err
		}
		h.machines = append(h.machines, coverage)
	}
	return h, nil
}

// machineCoverage is what this machine's own records say the peer node covers.
func machineCoverage(ctx context.Context, s *store.Store, volumeID int64, name string, freed []store.FileRow) (Coverage, error) {
	components, err := s.ListDestinationRunIDs(ctx, volumeID, name)
	if err != nil {
		return Coverage{}, fmt.Errorf("load durability vector for %q: %w", name, err)
	}
	coverage := Coverage{Runs: map[int64]int64{}}
	for _, c := range components {
		if c.CountsAsProof(false) {
			coverage.Runs[c.OriginNodeID] = c.OriginRunID
		}
	}
	err = coverage.LoadPushed(ctx, s, volumeID, name, store.PushToPeer, freed)
	return coverage, err
}

func (h holders) machine(node, run int64, row store.FileRow) bool {
	return slices.ContainsFunc(h.machines, func(c Coverage) bool { return c.HoldsFreed(node, run, row) })
}

// destination reports whether a destination holds the content and, when none
// does, which ones keys keep from counting.
func (h holders) destination(contentID int64) (bool, []KeyRefused) {
	var refused []KeyRefused
	for _, name := range h.destinations {
		records := judgeRecords(h.proofs[name][contentID], h.opts.Destinations[name].Encrypted(), h.opts.KeyRefusal)
		if records.counts {
			return true, nil
		}
		if records.summary != "" {
			refused = append(refused, KeyRefused{Destination: name, Summary: records.summary, Advice: records.advice})
		}
	}
	return false, refused
}

// withoutCopiesOnDisk drops the files whose content a folder of this machine
// still has. A file in the history of a folder that no machine syncs to waits to
// be removed, and counts for none.
func withoutCopiesOnDisk(ctx context.Context, s *store.Store, unheld []UnheldFile) ([]UnheldFile, error) {
	contents := make([]int64, len(unheld))
	for i, u := range unheld {
		contents[i] = u.ContentID
	}
	copies, err := s.ListPresentByContents(ctx, contents)
	if err != nil {
		return nil, err
	}
	onDisk := map[int64]bool{}
	for _, o := range copies {
		if store.InHistory(o.File.Path) {
			receives, err := s.ReceivesSyncs(ctx, o.File.VolumeID)
			if err != nil {
				return nil, err
			}
			if !receives {
				continue
			}
		}
		if !onDisk[o.File.ContentID] && OnDisk(o) {
			onDisk[o.File.ContentID] = true
		}
	}
	return slices.DeleteFunc(unheld, func(u UnheldFile) bool { return onDisk[u.ContentID] }), nil
}

// OnDisk reports whether a regular file with the row's size and modification
// time is at the row's path.
func OnDisk(o store.FileWithVolume) bool {
	fi, err := os.Lstat(filepath.Join(o.Volume.Path, o.File.Path))
	return err == nil && fi.Mode().IsRegular() &&
		fi.Size() == o.File.SizeBytes && fi.ModTime().UnixNano() == o.File.MtimeNs
}
