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
		SELECT pair.destination, pair.key_fingerprints,
			(SELECT COUNT(*) FROM remote_objects o
			 WHERE o.destination = pair.destination AND o.key_fingerprints = pair.key_fingerprints)
			+ (SELECT COUNT(*) FROM remote_packs p
			   WHERE p.destination = pair.destination AND p.key_fingerprints = pair.key_fingerprints)
		FROM (
			SELECT DISTINCT destination, key_fingerprints FROM (
				SELECT destination, key_fingerprints FROM remote_objects
				UNION ALL
				SELECT destination, key_fingerprints FROM remote_packs
			)
			WHERE key_fingerprints IS NOT NULL
		) pair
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
