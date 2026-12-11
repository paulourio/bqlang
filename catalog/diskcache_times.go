package catalog

import (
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

// applyTableTimes merges rows into the table listing entries of project that
// already exist, with the rule of mergeStoredTimes. It never creates an
// entry: a time row for a table the cache has not listed, or one deleted
// since, changes nothing. table_cache mirrors tables.get and is left alone.
func (c *diskCache) applyTableTimes(project string, rows []tableTimeRow, now time.Time) bool {
	projLower := strings.ToLower(strings.TrimSpace(project))

	query := `UPDATE table_list_entry_cache SET ` + storedTimesMergeSQL("table_list_entry_cache", "?1", "?2") + `
	           WHERE project_lower = ?3 AND dataset_lower = ?4 AND table_lower = ?5`

	for chunk := range slices.Chunk(rows, maxBulkWriteChunkRows) {
		ok := c.runDiskWriteChunk(now, false, func(ctx context.Context, db *sql.DB) error {
			return execTimesChunk(ctx, db, query, len(chunk), func(i int) []any {
				r := chunk[i]

				return []any{r.times.created, r.times.modified, projLower, strings.ToLower(r.dataset), strings.ToLower(r.table)}
			})
		})
		if !ok {
			return false
		}
	}

	return true
}

// applyDatasetTimes merges rows into the dataset listing entries of project
// that already exist, as applyTableTimes does for tables.
func (c *diskCache) applyDatasetTimes(project string, rows []datasetTimeRow, now time.Time) bool {
	projLower := strings.ToLower(strings.TrimSpace(project))

	query := `UPDATE dataset_list_entry_cache SET ` + storedTimesMergeSQL("dataset_list_entry_cache", "?1", "?2") + `
	           WHERE project_lower = ?3 AND dataset_lower = ?4`

	for chunk := range slices.Chunk(rows, maxBulkWriteChunkRows) {
		ok := c.runDiskWriteChunk(now, false, func(ctx context.Context, db *sql.DB) error {
			return execTimesChunk(ctx, db, query, len(chunk), func(i int) []any {
				r := chunk[i]

				return []any{r.times.created, r.times.modified, projLower, strings.ToLower(r.dataset)}
			})
		})
		if !ok {
			return false
		}
	}

	return true
}

// execTimesChunk runs one prepared statement n times in one transaction.
func execTimesChunk(ctx context.Context, db *sql.DB, query string, n int, args func(i int) []any) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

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

	return tx.Commit()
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

// maxExternalTableTimes caps external_table_times (about 60 bytes a row).
// Past it, the rows with the oldest modification times go first: they
// matter least to a time window.
const maxExternalTableTimes = 200_000

// copyTimeRow is one table's latest modification time from a PARTITIONS
// copy.
type copyTimeRow struct {
	ref      TableRef
	modified int64
}

func (c *diskCache) externalTableTimesCap() int {
	if c.maxExternalTimes > 0 {
		return c.maxExternalTimes
	}

	return maxExternalTableTimes
}

// applyCopyTimes stores rows in external_table_times and raises the
// modification time of the same tables' listing and tables.get rows. A
// copy carries no creation time, so it only ever raises modified_ns.
func (c *diskCache) applyCopyTimes(rows []copyTimeRow, now time.Time) bool {
	const (
		upsert = `INSERT INTO external_table_times (project_lower, dataset_lower, table_lower, modified_ns)
		          VALUES (?1, ?2, ?3, ?4)
		          ON CONFLICT (project_lower, dataset_lower, table_lower)
		          DO UPDATE SET modified_ns = max(external_table_times.modified_ns, excluded.modified_ns)`
		updateList = `UPDATE table_list_entry_cache SET modified_ns = max(modified_ns, ?4)
		               WHERE project_lower = ?1 AND dataset_lower = ?2 AND table_lower = ?3`
		updateTable = `UPDATE table_cache SET modified_ns = max(modified_ns, ?4)
		                WHERE project_lower = ?1 AND dataset_lower = ?2 AND table_lower = ?3`
	)

	for chunk := range slices.Chunk(rows, maxBulkWriteChunkRows) {
		args := func(i int) []any {
			r := chunk[i]

			return []any{strings.ToLower(r.ref.Project), strings.ToLower(r.ref.Dataset), strings.ToLower(r.ref.Table), r.modified}
		}

		ok := c.runDiskWriteChunk(now, false, func(ctx context.Context, db *sql.DB) error {
			for _, q := range []string{upsert, updateList, updateTable} {
				if err := execTimesChunk(ctx, db, q, len(chunk), args); err != nil {
					return err
				}
			}

			return nil
		})
		if !ok {
			return false
		}
	}

	return c.enforceExternalTableTimesCap(now)
}

// enforceExternalTableTimesCap deletes the oldest rows past the cap.
func (c *diskCache) enforceExternalTableTimesCap(now time.Time) bool {
	limit := c.externalTableTimesCap()

	var evicted int64

	ok := c.runDiskWriteChunk(now, false, func(ctx context.Context, db *sql.DB) error {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM external_table_times`).Scan(&n); err != nil {
			return err
		}
		if n <= limit {
			return nil
		}

		res, err := db.ExecContext(ctx, `DELETE FROM external_table_times
		  WHERE (project_lower, dataset_lower, table_lower) IN (
		        SELECT project_lower, dataset_lower, table_lower FROM external_table_times
		         ORDER BY modified_ns ASC LIMIT ?)`, n-limit)
		if err != nil {
			return err
		}
		evicted, _ = res.RowsAffected()

		return nil
	})

	if evicted > 0 {
		c.logger.Warn("PARTITIONS copy times exceed their cap; the oldest were dropped",
			slog.Int("max_external_table_times", limit), slog.Int64("dropped", evicted))
	}

	return ok
}

// pickUpExternalTableTimesTx raises the modification times of a dataset's
// listing rows to the copy times stored for them, so a table the copy named
// before it was listed still gets its time.
func pickUpExternalTableTimesTx(ctx context.Context, tx *sql.Tx, projLower, dsLower string) error {
	_, err := tx.ExecContext(ctx, `UPDATE table_list_entry_cache
	    SET modified_ns = x.modified_ns
	   FROM external_table_times x
	  WHERE x.project_lower = table_list_entry_cache.project_lower
	    AND x.dataset_lower = table_list_entry_cache.dataset_lower
	    AND x.table_lower = table_list_entry_cache.table_lower
	    AND table_list_entry_cache.project_lower = ?
	    AND table_list_entry_cache.dataset_lower = ?
	    AND x.modified_ns > table_list_entry_cache.modified_ns`, projLower, dsLower)
	if err != nil {
		return fmt.Errorf("pick up PARTITIONS copy times: %w", err)
	}

	return nil
}
