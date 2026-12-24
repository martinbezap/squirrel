package store

import (
	"context"
	"database/sql"
	"fmt"
)

// withdrawProofTx takes back what every record of destination proves, as a
// verify pass does for content it found gone: no record counts as verified,
// and a vector component this node advanced by fingerprint counts as
// presence+size. A verify pass gives both back.
func withdrawProofTx(ctx context.Context, tx *sql.Tx, destination string, atNs int64) error {
	const vouching = ` WHERE destination = ? AND verify_method = ? AND source_node_id IS NULL`
	for _, step := range []struct {
		query string
		args  []any
	}{
		{`UPDATE remote_objects SET verified_at_ns = NULL WHERE destination = ?`, []any{destination}},
		{`UPDATE remote_packs SET verified_at_ns = NULL WHERE destination = ?`, []any{destination}},
		{`UPDATE remote_paths SET verified_at_ns = NULL WHERE destination = ?`, []any{destination}},
		{`INSERT INTO destination_run_ids_history
			(volume_id, destination, origin_node_id, origin_run_id, at_ns, verify_method)
			SELECT volume_id, destination, origin_node_id, origin_run_id, ?, ? FROM destination_run_ids` + vouching,
			[]any{atNs, VerifyMethodPresenceSize, destination, VerifyMethodFingerprint}},
		{`UPDATE destination_run_ids SET verify_method = ?, updated_at_ns = ?` + vouching,
			[]any{VerifyMethodPresenceSize, atNs, destination, VerifyMethodFingerprint}},
	} {
		if _, err := tx.ExecContext(ctx, step.query, step.args...); err != nil {
			return fmt.Errorf("withdraw the proof of %q: %w", destination, err)
		}
	}
	return nil
}
