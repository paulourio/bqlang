package catalog

import (
	"context"
	"database/sql"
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
