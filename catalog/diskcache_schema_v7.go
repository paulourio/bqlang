package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// timeColumnTables lists the tables that schema v7 gives creation_ns and
// modified_ns columns.
var timeColumnTables = []string{
	"table_cache",
	"table_list_entry_cache",
	"dataset_list_entry_cache",
	"routine_list_entry_cache",
	"model_list_entry_cache",
}

type timeColumnDDL struct {
	table, column, ddl string
}

func timeColumnDDLs() []timeColumnDDL {
	out := make([]timeColumnDDL, 0, 2*len(timeColumnTables))
	for _, table := range timeColumnTables {
		out = append(out,
			timeColumnDDL{table, "creation_ns", `ALTER TABLE ` + table + ` ADD COLUMN creation_ns INTEGER NOT NULL DEFAULT 0`},
			timeColumnDDL{table, "modified_ns", `ALTER TABLE ` + table + ` ADD COLUMN modified_ns INTEGER NOT NULL DEFAULT 0`},
		)
	}

	return out
}

func ensureCurrentV7Schema(ctx context.Context, db *sql.DB) error {
	if err := ensureCurrentV6Schema(ctx, db); err != nil {
		return err
	}

	return ensureV7TimeColumns(ctx, db)
}

// ensureSchemaV7 adds the object time columns, fills table_cache times from
// the stored tables.get payloads, and clears the ETags of cached table
// listings so the next scheduled tables.list reads list bodies (and their
// creation times) instead of answering 304. List entry rows are not
// backfilled: they gain times when next listed. An interrupted run leaves
// user_version at 6 and resumes on the next open; rows already filled are
// skipped.
func ensureSchemaV7(ctx context.Context, db *sql.DB) error {
	if err := ensureV7TimeColumns(ctx, db); err != nil {
		return err
	}

	if err := backfillTableCacheTimes(ctx, db); err != nil {
		return err
	}

	if _, err := db.ExecContext(ctx, `UPDATE index_meta SET etag = '' WHERE scope_kind = 'dataset' AND etag != ''`); err != nil {
		return fmt.Errorf("clear table list etags: %w", err)
	}

	if _, err := db.ExecContext(ctx, `PRAGMA user_version = 7`); err != nil {
		return fmt.Errorf("set user_version = 7: %w", err)
	}

	return nil
}

// ensureV7TimeColumns adds any missing time column.
func ensureV7TimeColumns(ctx context.Context, db *sql.DB) error {
	for _, c := range timeColumnDDLs() {
		has, err := tableHasColumn(ctx, db, c.table, c.column)
		if err != nil {
			return err
		}
		if has {
			continue
		}

		if _, err := db.ExecContext(ctx, c.ddl); err != nil {
			return fmt.Errorf("add column %s.%s: %w", c.table, c.column, err)
		}
	}

	return nil
}

type tableCacheTimesUpdate struct {
	rowID int64
	times objectTimes
}

// backfillTableCacheTimes reads table_cache payloads in rowid chunks of
// maxBulkWriteChunkRows and writes their creation and modification times.
func backfillTableCacheTimes(ctx context.Context, db *sql.DB) error {
	var lastRowID int64
	updates := make([]tableCacheTimesUpdate, 0, maxBulkWriteChunkRows)

	for {
		fetched, next, err := readTableCacheTimesChunk(ctx, db, lastRowID, &updates)
		if err != nil {
			return err
		}
		if fetched == 0 {
			return nil
		}
		lastRowID = next

		if len(updates) > 0 {
			if err := writeTableCacheTimesChunk(ctx, db, updates); err != nil {
				return err
			}
		}

		if fetched < maxBulkWriteChunkRows {
			return nil
		}
	}
}

func readTableCacheTimesChunk(
	ctx context.Context,
	db *sql.DB,
	afterRowID int64,
	updates *[]tableCacheTimesUpdate,
) (fetched int, lastRowID int64, err error) {
	rows, err := db.QueryContext(ctx,
		`SELECT rowid, payload FROM table_cache
		  WHERE rowid > ? AND creation_ns = 0 AND modified_ns = 0
		  ORDER BY rowid ASC LIMIT ?`,
		afterRowID, maxBulkWriteChunkRows)
	if err != nil {
		return 0, afterRowID, fmt.Errorf("query table_cache for times backfill: %w", err)
	}
	defer func() { _ = rows.Close() }()

	*updates = (*updates)[:0]
	lastRowID = afterRowID

	for rows.Next() {
		var (
			rowID   int64
			payload []byte
		)
		if scanErr := rows.Scan(&rowID, &payload); scanErr != nil {
			continue
		}
		fetched++
		lastRowID = rowID

		raw, decErr := decompressPayload(payload)
		if decErr != nil {
			continue
		}
		var wire struct {
			CreationTime     FlexInt64 `json:"creationTime"`
			LastModifiedTime FlexInt64 `json:"lastModifiedTime"`
		}
		if json.Unmarshal(raw, &wire) != nil {
			continue
		}
		t := objectTimes{created: msToNS(wire.CreationTime.Int64()), modified: msToNS(wire.LastModifiedTime.Int64())}
		if t.known() {
			*updates = append(*updates, tableCacheTimesUpdate{rowID: rowID, times: t})
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return fetched, lastRowID, fmt.Errorf("iterate table_cache for times backfill: %w", rowsErr)
	}

	return fetched, lastRowID, nil
}

func writeTableCacheTimesChunk(ctx context.Context, db *sql.DB, updates []tableCacheTimesUpdate) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin table_cache times backfill tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `UPDATE table_cache SET creation_ns = ?, modified_ns = ? WHERE rowid = ?`)
	if err != nil {
		return fmt.Errorf("prepare table_cache times backfill: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, u := range updates {
		if _, err := stmt.ExecContext(ctx, u.times.created, u.times.modified, u.rowID); err != nil {
			return fmt.Errorf("update table_cache times: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit table_cache times backfill tx: %w", err)
	}

	return nil
}
