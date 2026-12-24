package offload

import (
	"context"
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
	// Destinations are the destinations configured on this machine.
	Destinations map[string]*config.Destination
	// Without names the destination whose copies don't count.
	Without string
	// KeyRefusal is as in Options.
	KeyRefusal KeyRefusal
}

// UnheldFile is an offloaded file that nothing is proven to hold.
type UnheldFile struct {
	store.FileRow
	// KeyRefused are the destinations with a verified record of the file that
	// keys keep from counting.
	KeyRefused []KeyRefused
}

// KeyRefused is why the verified record a destination has of a file doesn't
// count, and what to do about it.
type KeyRefused struct {
	Destination, Summary, Advice string
}

// Unheld returns the volume's offloaded files that nothing is proven to hold,
// in path order. A file is held when a file on this machine has its content and
// is on disk as indexed, or when one of the destinations other than Without
// that can gate an offload has a verified record of it that counts for offload.
func Unheld(ctx context.Context, s *store.Store, opts UnheldOptions) ([]UnheldFile, error) {
	var holders []string
	for name, d := range opts.Destinations {
		if gates, _ := d.CanEverGateOffload(); gates && name != opts.Without {
			holders = append(holders, name)
		}
	}
	slices.Sort(holders)
	opts.KeyRefusal = orNoKeys(opts.KeyRefusal)
	rows, err := s.LoadVolumeIndex(ctx, opts.VolumeID)
	if err != nil {
		return nil, err
	}
	var out []UnheldFile
	for _, path := range slices.Sorted(maps.Keys(rows)) {
		row := rows[path]
		if row.Status != store.StatusOffloaded {
			continue
		}
		held, refused, err := findHolder(ctx, s, opts, holders, row)
		if err != nil {
			return nil, fmt.Errorf("find a holder of %s: %w", row.Path, err)
		}
		if !held {
			out = append(out, UnheldFile{FileRow: row, KeyRefused: refused})
		}
	}
	return out, nil
}

// findHolder reports whether something holds the row's content and, when
// nothing does, which destinations keys keep from counting.
func findHolder(ctx context.Context, s *store.Store, opts UnheldOptions, destinations []string, row store.FileRow) (bool, []KeyRefused, error) {
	observations, err := s.GetByBlake3(ctx, row.Blake3)
	if err != nil {
		return false, nil, err
	}
	for _, o := range observations {
		if o.File.Status == store.StatusPresent && onDisk(o) {
			return true, nil, nil
		}
	}
	var refused []KeyRefused
	for _, name := range destinations {
		proofs, err := s.ContentProofKeys(ctx, row.ContentID, name)
		if err != nil {
			return false, nil, err
		}
		records := judgeRecords(proofs, opts.Destinations[name].Encrypted, opts.KeyRefusal)
		if records.counts {
			return true, nil, nil
		}
		if records.summary != "" {
			refused = append(refused, KeyRefused{Destination: name, Summary: records.summary, Advice: records.advice})
		}
	}
	return false, refused, nil
}

// onDisk reports whether a regular file with the row's size and modification
// time is at the row's path.
func onDisk(o store.FileWithVolume) bool {
	fi, err := os.Lstat(filepath.Join(o.Volume.Path, o.File.Path))
	return err == nil && fi.Mode().IsRegular() &&
		fi.Size() == o.File.SizeBytes && fi.ModTime().UnixNano() == o.File.MtimeNs
}
