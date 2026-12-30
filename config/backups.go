package config

import "fmt"

// Backups is the resolved `[backups]` configuration: after a successful sync,
// squirrel takes a VACUUM INTO snapshot of the index to a local folder and, for
// destination syncs, rides a copy along to the destination so the catalog has
// the same redundancy as the data it describes. The keys say where and how many
// copies are kept.
type Backups struct {
	// Dir is the local snapshot directory. Empty means the consumer
	// resolves it to "<dirname(db)>/backups" (the same sibling directory
	// the pre-migration and `db backup` snapshots use); the dependency on
	// the resolved DB path is why the default is applied at the call site
	// rather than here.
	Dir string
	// Keep bounds the local snapshot directory: after writing, the oldest
	// index-* snapshots are rotated away until at most Keep remain. Zero
	// means no rotation. Pre-migration snapshots in the same directory are
	// exempt from this sync-time rotation — only an explicit `db backup
	// --keep` retention removes them.
	Keep int
	// CloudKeep bounds each destination's per-volume .squirrel-index/
	// directory. Zero means no rotation.
	CloudKeep int
}

// DefaultBackups returns the zero-config defaults: seven snapshots kept on each
// tier, local directory resolved by the consumer.
func DefaultBackups() Backups {
	return Backups{Keep: 7, CloudKeep: 7}
}

// rawBackups is the on-disk shape of the `[backups]` table. The counts are
// pointers so resolveBackups can tell "key omitted" from "key set to zero".
type rawBackups struct {
	Dir       string `toml:"dir"`
	Keep      *int   `toml:"keep"`
	CloudKeep *int   `toml:"cloud_keep"`
}

// resolveBackups folds an optional `[backups]` table over the defaults. A
// nil raw (no table) yields DefaultBackups unchanged. Present keys
// override; Keep and CloudKeep must be non-negative.
func resolveBackups(raw *rawBackups) (Backups, error) {
	b := DefaultBackups()
	if raw == nil {
		return b, nil
	}
	if raw.Dir != "" {
		dir, err := expandPath(raw.Dir)
		if err != nil {
			return Backups{}, fmt.Errorf("dir: %w", err)
		}
		b.Dir = dir
	}
	if raw.Keep != nil {
		if *raw.Keep < 0 {
			return Backups{}, fmt.Errorf("keep must be non-negative, got %d", *raw.Keep)
		}
		b.Keep = *raw.Keep
	}
	if raw.CloudKeep != nil {
		if *raw.CloudKeep < 0 {
			return Backups{}, fmt.Errorf("cloud_keep must be non-negative, got %d", *raw.CloudKeep)
		}
		b.CloudKeep = *raw.CloudKeep
	}
	return b, nil
}
