package store

import (
	"context"
	"fmt"
)

// HeldShallowHash is ComputeShallowHash over the present and the offloaded files
// directly in the volume's folder at path: the shallow digest of the same folder
// on a machine which has all of them. A folder the volume doesn't have holds no
// files.
func (s *Store) HeldShallowHash(ctx context.Context, volumeID int64, path string) ([]byte, error) {
	entries, err := queryRows(ctx, s.db, `
		SELECT f.name, c.blake3 FROM `+fileFromJoin+`
		WHERE fo.volume_id = ? AND fo.path = ? AND f.status IN ('present', 'offloaded')
		ORDER BY f.name`,
		func(row rowScanner) (ShallowEntry, error) {
			var e ShallowEntry
			err := row.Scan(&e.Name, &e.Blake3)
			return e, err
		}, volumeID, path)
	if err != nil {
		return nil, fmt.Errorf("hash the files of folder %q: %w", path, err)
	}
	return ComputeShallowHash(entries), nil
}
