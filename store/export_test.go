package store

import (
	"context"
	"database/sql"
)

// BuildIndexAtVersion creates at path the database a binary at schema version
// left behind, with self as its own node, and returns it open for seeding.
func BuildIndexAtVersion(ctx context.Context, path, self string, version int) (*sql.DB, error) {
	db, err := openSQLite(buildDSN(path))
	if err != nil {
		return nil, err
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_version (version INTEGER NOT NULL PRIMARY KEY)`); err != nil {
		return nil, err
	}
	if err := applyV5(ctx, db); err != nil {
		return nil, err
	}
	var through []migration
	for _, m := range buildMigrations(migrationCtx{nodeName: self}) {
		if m.version <= version {
			through = append(through, m)
		}
	}
	_, err = runMigrations(ctx, db, 5, through)
	return db, err
}
