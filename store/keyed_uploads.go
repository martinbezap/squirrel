package store

import (
	"context"
	"fmt"
)

// KeyedUploads counts the object and pack records of one destination that
// name the same keys.
type KeyedUploads struct {
	Destination  string
	Fingerprints []string
	Records      int
}

// CountKeyedUploads counts the upload records that name keys, per destination
// and set of keys.
func (s *Store) CountKeyedUploads(ctx context.Context) ([]KeyedUploads, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT destination, key_fingerprints, COUNT(*) FROM (
			SELECT destination, key_fingerprints FROM remote_objects
			UNION ALL
			SELECT destination, key_fingerprints FROM remote_packs
		)
		WHERE key_fingerprints IS NOT NULL
		GROUP BY destination, key_fingerprints
	`)
	if err != nil {
		return nil, fmt.Errorf("count the uploads that need keys: %w", err)
	}
	defer rows.Close()
	var out []KeyedUploads
	for rows.Next() {
		var u KeyedUploads
		var fingerprints string
		if err := rows.Scan(&u.Destination, &fingerprints, &u.Records); err != nil {
			return nil, fmt.Errorf("scan keyed uploads: %w", err)
		}
		u.Fingerprints = decodeFingerprints(fingerprints)
		out = append(out, u)
	}
	return out, rows.Err()
}
