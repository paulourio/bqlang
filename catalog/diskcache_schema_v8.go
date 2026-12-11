package catalog

import (
	"context"
	"database/sql"
	"fmt"
)

// externalTableTimesDDL creates external_table_times: modification times
// read from a user's copy of INFORMATION_SCHEMA.PARTITIONS, kept for every
// table the copy names, cached or not (tables behind authorized views are
// never listed). It is capped at maxExternalTableTimes rows; the index on
// modified_ns serves the eviction of the oldest times.
const externalTableTimesDDL = `
CREATE TABLE IF NOT EXISTS external_table_times (
	project_lower TEXT NOT NULL,
	dataset_lower TEXT NOT NULL,
	table_lower   TEXT NOT NULL,
	modified_ns   INTEGER NOT NULL,
	PRIMARY KEY (project_lower, dataset_lower, table_lower)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_external_table_times_modified
	ON external_table_times (modified_ns);
`

func ensureCurrentV8Schema(ctx context.Context, db *sql.DB) error {
	if err := ensureCurrentV7Schema(ctx, db); err != nil {
		return err
	}

	return ensureV8Tables(ctx, db)
}

// ensureSchemaV8 adds external_table_times. It backfills nothing.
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
	if _, err := db.ExecContext(ctx, externalTableTimesDDL); err != nil {
		return fmt.Errorf("create external_table_times: %w", err)
	}

	return nil
}
