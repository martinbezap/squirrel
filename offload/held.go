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

// Unheld returns the volume's offloaded files that nothing is proven to hold,
// in path order. A file is held when a file on this machine has its content and
// is on disk as indexed, or when one of the destinations other than without
// that can gate an offload has a verified record of it.
func Unheld(ctx context.Context, s *store.Store, volumeID int64, destinations map[string]*config.Destination, without string) ([]store.FileRow, error) {
	var holders []string
	for name, d := range destinations {
		if gates, _ := d.CanEverGateOffload(); gates && name != without {
			holders = append(holders, name)
		}
	}
	rows, err := s.LoadVolumeIndex(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	var out []store.FileRow
	for _, path := range slices.Sorted(maps.Keys(rows)) {
		row := rows[path]
		if row.Status != store.StatusOffloaded {
			continue
		}
		held, err := isHeld(ctx, s, holders, row)
		if err != nil {
			return nil, fmt.Errorf("find a holder of %s: %w", row.Path, err)
		}
		if !held {
			out = append(out, row)
		}
	}
	return out, nil
}

func isHeld(ctx context.Context, s *store.Store, destinations []string, row store.FileRow) (bool, error) {
	observations, err := s.GetByBlake3(ctx, row.Blake3)
	if err != nil {
		return false, err
	}
	for _, o := range observations {
		if o.File.Status == store.StatusPresent && onDisk(o) {
			return true, nil
		}
	}
	for _, name := range destinations {
		verified, err := s.ContentFingerprintVerified(ctx, row.ContentID, name)
		if err != nil || verified {
			return verified, err
		}
	}
	return false, nil
}

// onDisk reports whether a regular file with the row's size and modification
// time is at the row's path.
func onDisk(o store.FileWithVolume) bool {
	fi, err := os.Lstat(filepath.Join(o.Volume.Path, o.File.Path))
	return err == nil && fi.Mode().IsRegular() &&
		fi.Size() == o.File.SizeBytes && fi.ModTime().UnixNano() == o.File.MtimeNs
}
