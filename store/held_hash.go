package store

import (
	"context"
	"fmt"
	"path"
)

// ListHeldInFolder lists the present and the offloaded files directly in the
// volume's folder, by name. A folder the volume doesn't have holds none.
func (s *Store) ListHeldInFolder(ctx context.Context, volumeID int64, folder string) ([]FileRow, error) {
	rows, err := queryRows(ctx, s.db, `
		SELECT `+fileSelectColumns+` FROM `+fileFromJoin+`
		WHERE fo.volume_id = ? AND fo.path = ? AND f.status IN ('present', 'offloaded')
		ORDER BY f.name`, scanFileRow, volumeID, folder)
	if err != nil {
		return nil, fmt.Errorf("list the files of folder %q: %w", folder, err)
	}
	return rows, nil
}

// HeldShallowHash is ComputeShallowHash over the present and the offloaded files
// directly in one folder: the shallow digest of the same folder on a machine
// which has all of them.
func HeldShallowHash(held []FileRow) []byte {
	entries := make([]ShallowEntry, len(held))
	for i, row := range held {
		entries[i] = ShallowEntry{Name: path.Base(row.Path), Blake3: row.Blake3}
	}
	return ComputeShallowHash(entries)
}
