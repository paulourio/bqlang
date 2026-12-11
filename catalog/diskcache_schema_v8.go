package catalog

import (
	"context"
	"database/sql"
	"fmt"
)

// storedTimesDDL creates the stores of every object time a refresh received:
// stored_table_times (INFORMATION_SCHEMA.TABLE_STORAGE, __TABLES__ and the
// PARTITIONS copy) and stored_dataset_times (SCHEMATA). They keep times for
// objects the cache has not listed yet, or never will (tables behind
// authorized views), and every listing write picks them up. Each is capped;
// the index on modified_ns serves the eviction of the oldest times.
const storedTimesDDL = `
CREATE TABLE IF NOT EXISTS stored_table_times (
	project_lower TEXT NOT NULL,
	dataset_lower TEXT NOT NULL,
	table_lower   TEXT NOT NULL,
	creation_ns   INTEGER NOT NULL DEFAULT 0,
	modified_ns   INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (project_lower, dataset_lower, table_lower)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_stored_table_times_modified
	ON stored_table_times (modified_ns);
CREATE TABLE IF NOT EXISTS stored_dataset_times (
	project_lower TEXT NOT NULL,
	dataset_lower TEXT NOT NULL,
	creation_ns   INTEGER NOT NULL DEFAULT 0,
	modified_ns   INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (project_lower, dataset_lower)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_stored_dataset_times_modified
	ON stored_dataset_times (modified_ns);
`

func ensureCurrentV8Schema(ctx context.Context, db *sql.DB) error {
	if err := ensureCurrentV7Schema(ctx, db); err != nil {
		return err
	}

	return ensureV8Tables(ctx, db)
}

// ensureSchemaV8 adds the stored object times. It backfills nothing.
func ensureSchemaV8(ctx context.Context, db *sql.DB) error {
	if err := ensureV8Tables(ctx, db); err != nil {
		return err
	}

	if _, err := db.ExecContext(ctx, `PRAGMA user_version = 8`); err != nil {
		return fmt.Errorf("set user_version = 8: %w", err)
	}

	return nil
}

func ensureV8Tables(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, storedTimesDDL); err != nil {
		return fmt.Errorf("create stored object times: %w", err)
	}

	return nil
}
