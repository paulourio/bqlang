package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

// tableTimeRow is one table's times from INFORMATION_SCHEMA.TABLE_STORAGE or
// dataset.__TABLES__, in stored form.
type tableTimeRow struct {
	dataset, table string
	times          objectTimes
}

// datasetTimeRow is one dataset's times from INFORMATION_SCHEMA.SCHEMATA.
type datasetTimeRow struct {
	dataset string
	times   objectTimes
}

// applyTableTimes stores rows in stored_table_times and merges them into the
// table listing entries of project that already exist, with the rule of
// mergeStoredTimes. A row for a table the cache has not listed yet stays
// stored, and the listing write that adds the table picks it up, so a time
// is not lost when the watermark moves past it. table_cache mirrors
// tables.get and is left alone.
func (c *diskCache) applyTableTimes(project string, rows []tableTimeRow, now time.Time) bool {
	projLower := strings.ToLower(strings.TrimSpace(project))

	queries := []string{
		`INSERT INTO stored_table_times (project_lower, dataset_lower, table_lower, creation_ns, modified_ns)
		 VALUES (?3, ?4, ?5, ?1, ?2)
		 ON CONFLICT (project_lower, dataset_lower, table_lower) DO UPDATE SET ` +
			storedTimesMergeSQL("stored_table_times", "excluded.creation_ns", "excluded.modified_ns"),
		`UPDATE table_list_entry_cache SET ` + storedTimesMergeSQL("table_list_entry_cache", "?1", "?2") + `
		  WHERE project_lower = ?3 AND dataset_lower = ?4 AND table_lower = ?5`,
	}

	for chunk := range slices.Chunk(rows, maxBulkWriteChunkRows) {
		ok := c.runDiskWriteChunk(now, false, func(ctx context.Context, db *sql.DB) error {
			return execTimesChunk(ctx, db, queries, len(chunk), func(i int) []any {
				r := chunk[i]

				return []any{r.times.created, r.times.modified, projLower, strings.ToLower(r.dataset), strings.ToLower(r.table)}
			})
		})
		if !ok {
			return false
		}
	}

	return c.enforceStoredTimesCap(storedTableTimesCap, now)
}

// applyDatasetTimes stores rows in stored_dataset_times and merges them into
// the dataset listing entries of project, as applyTableTimes does for
// tables.
func (c *diskCache) applyDatasetTimes(project string, rows []datasetTimeRow, now time.Time) bool {
	projLower := strings.ToLower(strings.TrimSpace(project))

	queries := []string{
		`INSERT INTO stored_dataset_times (project_lower, dataset_lower, creation_ns, modified_ns)
		 VALUES (?3, ?4, ?1, ?2)
		 ON CONFLICT (project_lower, dataset_lower) DO UPDATE SET ` +
			storedTimesMergeSQL("stored_dataset_times", "excluded.creation_ns", "excluded.modified_ns"),
		`UPDATE dataset_list_entry_cache SET ` + storedTimesMergeSQL("dataset_list_entry_cache", "?1", "?2") + `
		  WHERE project_lower = ?3 AND dataset_lower = ?4`,
	}

	for chunk := range slices.Chunk(rows, maxBulkWriteChunkRows) {
		ok := c.runDiskWriteChunk(now, false, func(ctx context.Context, db *sql.DB) error {
			return execTimesChunk(ctx, db, queries, len(chunk), func(i int) []any {
				r := chunk[i]

				return []any{r.times.created, r.times.modified, projLower, strings.ToLower(r.dataset)}
			})
		})
		if !ok {
			return false
		}
	}

	return c.enforceStoredTimesCap(storedDatasetTimesCap, now)
}

// execTimesChunk runs each prepared statement of queries n times, in one
// transaction, with the arguments of row i.
func execTimesChunk(ctx context.Context, db *sql.DB, queries []string, n int, args func(i int) []any) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, q := range queries {
		if err := execPrepared(ctx, tx, q, n, args); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func execPrepared(ctx context.Context, tx *sql.Tx, query string, n int, args func(i int) []any) error {
	stmt, err := tx.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for i := range n {
		if _, err := stmt.ExecContext(ctx, args(i)...); err != nil {
			return err
		}
	}

	return nil
}

// deleteIndexMetaScope removes every index_meta row of scopeKind for
// project, in memory and in cache.db.
func (c *diskCache) deleteIndexMetaScope(scopeKind, project string) {
	projLower := strings.ToLower(strings.TrimSpace(project))

	c.memIndexMetaMu.Lock()
	for k := range c.memIndexMeta {
		if k.scopeKind == scopeKind && k.projectLower == projLower {
			delete(c.memIndexMeta, k)
		}
	}
	c.memIndexMetaMu.Unlock()

	c.withExistingDB(func(ctx context.Context, db *sql.DB) {
		_, _ = db.ExecContext(ctx, `DELETE FROM index_meta WHERE scope_kind = ? AND project_lower = ?`, scopeKind, projLower)
	})
}

// Caps of the stored object times (about 60 bytes a row). Past a cap, the
// rows with the oldest modification times go first: they matter least to a
// time window.
const (
	maxStoredTableTimes   = 200_000
	maxStoredDatasetTimes = 50_000
)

// storedTimesTable names one store of object times and its cap.
type storedTimesTable struct {
	table, keys string
	cap         func(c *diskCache) int
}

var (
	storedTableTimesCap = storedTimesTable{
		table: "stored_table_times",
		keys:  "project_lower, dataset_lower, table_lower",
		cap: func(c *diskCache) int {
			return cmp.Or(c.maxStoredTableTimes, maxStoredTableTimes)
		},
	}
	storedDatasetTimesCap = storedTimesTable{
		table: "stored_dataset_times",
		keys:  "project_lower, dataset_lower",
		cap: func(c *diskCache) int {
			return cmp.Or(c.maxStoredDatasetTimes, maxStoredDatasetTimes)
		},
	}
)

// copyTimeRow is one table's latest modification time from a PARTITIONS
// copy.
type copyTimeRow struct {
	ref      TableRef
	modified int64
}

// applyCopyTimes stores rows in stored_table_times and raises the
// modification time of the same tables' listing and tables.get rows. A
// copy carries no creation time, so it only ever raises modified_ns.
func (c *diskCache) applyCopyTimes(rows []copyTimeRow, now time.Time) bool {
	queries := []string{
		`INSERT INTO stored_table_times (project_lower, dataset_lower, table_lower, modified_ns)
		 VALUES (?1, ?2, ?3, ?4)
		 ON CONFLICT (project_lower, dataset_lower, table_lower)
		 DO UPDATE SET modified_ns = max(stored_table_times.modified_ns, excluded.modified_ns)`,
		`UPDATE table_list_entry_cache SET modified_ns = max(modified_ns, ?4)
		  WHERE project_lower = ?1 AND dataset_lower = ?2 AND table_lower = ?3`,
		`UPDATE table_cache SET modified_ns = max(modified_ns, ?4)
		  WHERE project_lower = ?1 AND dataset_lower = ?2 AND table_lower = ?3`,
	}

	for chunk := range slices.Chunk(rows, maxBulkWriteChunkRows) {
		ok := c.runDiskWriteChunk(now, false, func(ctx context.Context, db *sql.DB) error {
			return execTimesChunk(ctx, db, queries, len(chunk), func(i int) []any {
				r := chunk[i]

				return []any{strings.ToLower(r.ref.Project), strings.ToLower(r.ref.Dataset), strings.ToLower(r.ref.Table), r.modified}
			})
		})
		if !ok {
			return false
		}
	}

	return c.enforceStoredTimesCap(storedTableTimesCap, now)
}

// enforceStoredTimesCap deletes the oldest rows of t past its cap, oldest by
// modified_ns (its index). A row with only a creation time (modified_ns 0,
// such as a new empty table) therefore goes first even when it is recent:
// with no modification known it matters least to a window, and its
// creation time comes back with the table listing anyway.
func (c *diskCache) enforceStoredTimesCap(t storedTimesTable, now time.Time) bool {
	limit := t.cap(c)

	var evicted int64

	ok := c.runDiskWriteChunk(now, false, func(ctx context.Context, db *sql.DB) error {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM `+t.table).Scan(&n); err != nil {
			return err
		}
		if n <= limit {
			return nil
		}

		//nolint:gosec // t names one of two constant tables
		res, err := db.ExecContext(ctx, `DELETE FROM `+t.table+` WHERE (`+t.keys+`) IN (
		        SELECT `+t.keys+` FROM `+t.table+` ORDER BY modified_ns ASC LIMIT ?)`, n-limit)
		if err != nil {
			return err
		}
		evicted, _ = res.RowsAffected()

		return nil
	})

	if evicted > 0 {
		c.logger.Warn("stored object times exceed their cap; the oldest were dropped",
			slog.String("table", t.table), slog.Int("max_rows", limit), slog.Int64("dropped", evicted))
	}

	return ok
}

// pickUpStoredTableTimesTx merges the stored times of a dataset's tables
// into its freshly written listing rows, so a table whose time arrived
// before it was listed gets it. A stored creation time that differs from the
// listing's belongs to an earlier incarnation of the table and is ignored.
func pickUpStoredTableTimesTx(ctx context.Context, tx *sql.Tx, projLower, dsLower string) error {
	_, err := tx.ExecContext(ctx, `UPDATE table_list_entry_cache
	    SET modified_ns = max(table_list_entry_cache.modified_ns, x.modified_ns),
	        creation_ns = CASE WHEN table_list_entry_cache.creation_ns = 0 THEN x.creation_ns
	                           ELSE table_list_entry_cache.creation_ns END
	   FROM stored_table_times x
	  WHERE x.project_lower = table_list_entry_cache.project_lower
	    AND x.dataset_lower = table_list_entry_cache.dataset_lower
	    AND x.table_lower = table_list_entry_cache.table_lower
	    AND table_list_entry_cache.project_lower = ?
	    AND table_list_entry_cache.dataset_lower = ?
	    AND (x.creation_ns = 0 OR table_list_entry_cache.creation_ns = 0
	         OR x.creation_ns = table_list_entry_cache.creation_ns)
	    AND (x.modified_ns > table_list_entry_cache.modified_ns
	         OR (table_list_entry_cache.creation_ns = 0 AND x.creation_ns != 0))`, projLower, dsLower)
	if err != nil {
		return fmt.Errorf("pick up stored table times: %w", err)
	}

	return nil
}

// pickUpStoredDatasetTimesTx does for a project's dataset listing what
// pickUpStoredTableTimesTx does for a dataset's tables.
func pickUpStoredDatasetTimesTx(ctx context.Context, tx *sql.Tx, projLower string) error {
	_, err := tx.ExecContext(ctx, `UPDATE dataset_list_entry_cache
	    SET modified_ns = max(dataset_list_entry_cache.modified_ns, x.modified_ns),
	        creation_ns = CASE WHEN dataset_list_entry_cache.creation_ns = 0 THEN x.creation_ns
	                           ELSE dataset_list_entry_cache.creation_ns END
	   FROM stored_dataset_times x
	  WHERE x.project_lower = dataset_list_entry_cache.project_lower
	    AND x.dataset_lower = dataset_list_entry_cache.dataset_lower
	    AND dataset_list_entry_cache.project_lower = ?
	    AND (x.creation_ns = 0 OR dataset_list_entry_cache.creation_ns = 0
	         OR x.creation_ns = dataset_list_entry_cache.creation_ns)
	    AND (x.modified_ns > dataset_list_entry_cache.modified_ns
	         OR (dataset_list_entry_cache.creation_ns = 0 AND x.creation_ns != 0))`, projLower)
	if err != nil {
		return fmt.Errorf("pick up stored dataset times: %w", err)
	}

	return nil
}
