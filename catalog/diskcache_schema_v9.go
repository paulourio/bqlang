package catalog

import (
	"context"
	"database/sql"
	"fmt"
)

// viewLineageDDL creates the view lineage tables. view_lineage holds each
// view's direct base tables; idx_view_lineage_base finds the views that read
// a table. view_lineage_state holds, per view, the hash of the SQL the
// lineage came from, whether it resolved (ok) or not (unknown: extraction
// failed or passed maxViewBaseTables), the derived base time that
// base_modified_ns mirrors on the listing and tables.get rows, and when the
// view's SQL was last read (read_at).
const viewLineageDDL = `
CREATE TABLE IF NOT EXISTS view_lineage (
	view_project_lower TEXT NOT NULL,
	view_dataset_lower TEXT NOT NULL,
	view_table_lower   TEXT NOT NULL,
	base_project_lower TEXT NOT NULL,
	base_dataset_lower TEXT NOT NULL,
	base_table_lower   TEXT NOT NULL,
	PRIMARY KEY (view_project_lower, view_dataset_lower, view_table_lower,
	             base_project_lower, base_dataset_lower, base_table_lower)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_view_lineage_base
	ON view_lineage (base_project_lower, base_dataset_lower, base_table_lower);
CREATE TABLE IF NOT EXISTS view_lineage_state (
	view_project_lower TEXT NOT NULL,
	view_dataset_lower TEXT NOT NULL,
	view_table_lower   TEXT NOT NULL,
	sql_hash           TEXT NOT NULL,
	status             TEXT NOT NULL,
	base_modified_ns   INTEGER NOT NULL DEFAULT 0,
	computed_at        INTEGER NOT NULL,
	read_at            INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (view_project_lower, view_dataset_lower, view_table_lower)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_view_lineage_state_computed
	ON view_lineage_state (computed_at);
`

// baseTimeColumnTables get base_modified_ns in schema v9.
var baseTimeColumnTables = []string{"table_cache", "table_list_entry_cache"}

func ensureCurrentV9Schema(ctx context.Context, db *sql.DB) error {
	if err := ensureCurrentV8Schema(ctx, db); err != nil {
		return err
	}

	return ensureV9Tables(ctx, db)
}

// ensureSchemaV9 adds the view lineage tables and base_modified_ns. It
// backfills nothing: lineage fills as views are fetched or refreshed.
func ensureSchemaV9(ctx context.Context, db *sql.DB) error {
	if err := ensureV9Tables(ctx, db); err != nil {
		return err
	}

	if _, err := db.ExecContext(ctx, `PRAGMA user_version = 9`); err != nil {
		return fmt.Errorf("set user_version = 9: %w", err)
	}

	return nil
}

func ensureV9Tables(ctx context.Context, db *sql.DB) error {
	for _, table := range baseTimeColumnTables {
		has, err := tableHasColumn(ctx, db, table, "base_modified_ns")
		if err != nil {
			return err
		}
		if has {
			continue
		}

		if _, err := db.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN base_modified_ns INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("add column %s.base_modified_ns: %w", table, err)
		}
	}

	if _, err := db.ExecContext(ctx, viewLineageDDL); err != nil {
		return fmt.Errorf("create view lineage tables: %w", err)
	}

	// Caches written by earlier builds of this schema (never released)
	// lack read_at and still hold external_table_times, which
	// stored_table_times replaced.
	has, err := tableHasColumn(ctx, db, "view_lineage_state", "read_at")
	if err != nil {
		return err
	}
	if !has {
		if _, err := db.ExecContext(ctx, `ALTER TABLE view_lineage_state ADD COLUMN read_at INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("add column view_lineage_state.read_at: %w", err)
		}
	}

	if _, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS external_table_times`); err != nil {
		return fmt.Errorf("drop external_table_times: %w", err)
	}

	return nil
}
