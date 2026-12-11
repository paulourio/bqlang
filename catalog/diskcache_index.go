package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

const (
	// catalogIndexV2SchemaVersion marks schema v2 (project_cache,
	// dataset_list_entry_cache, dataset_usage, index_meta, indexer_lease,
	// is_empty/is_partial flags, and shard_base_lower).
	catalogIndexV2SchemaVersion = 2

	// catalogIndexV3SchemaVersion marks schema v3 (partial idx_table_list_entry_shard
	// WHERE shard_base_lower != '', table_list_cache.entry_count, and removal of
	// redundant idx_table_list_entry_fetched).
	catalogIndexV3SchemaVersion = 3

	// catalogIndexV4SchemaVersion marks schema v4 (routine/model object_list_cache,
	// table_cache.shard_base_lower, and partial idx_table_cache_shard).
	catalogIndexV4SchemaVersion = 4

	// catalogIndexV5SchemaVersion marks schema v5 (object_label_cache and
	// idx_object_label_kv for dataset and table resource labels).
	catalogIndexV5SchemaVersion = 5

	// catalogIndexV6SchemaVersion marks schema v6 (Unicode-folded friendly_lower
	// columns on project_cache, dataset_list_entry_cache,
	// table_list_entry_cache, and table_cache).
	catalogIndexV6SchemaVersion = 6

	// catalogIndexV7SchemaVersion marks schema v7 (creation_ns and modified_ns
	// object times on table_cache and the table, dataset, routine and model
	// list entries).
	catalogIndexV7SchemaVersion = 7

	// catalogIndexV8SchemaVersion marks schema v8 (stored_table_times and
	// stored_dataset_times, every object time a refresh received).
	catalogIndexV8SchemaVersion = 8

	// catalogIndexSchemaVersion marks schema v9 (view lineage and
	// base_modified_ns, the latest time of a view's base tables).
	catalogIndexSchemaVersion = 9

	maxDiskCacheProjects         = 10_000
	maxDiskCacheIndexMeta        = 50_000
	maxIndexedDatasetsPerProject = 10_000
	maxBulkWriteChunkRows        = 500
	coverageRefreshInterval      = 5 * time.Second
	vpcBlockedTombstoneTTL       = time.Hour
)

// indexMetaRow maps a row in the structured index_meta table (M4).
type indexMetaRow struct {
	ScopeKind       string // 'projects', 'project', 'dataset', 'info_schema', 'vpc_blocked'
	BillingLower    string
	ProjectLower    string
	DatasetLower    string
	ETag            string
	ContentHash     string
	NewestTableNS   int64
	UnchangedStreak int
	Status          string // 'ok', 'empty', 'forbidden', 'vpc_blocked', 'partial'
	Reason          string
	FetchedAt       int64
	ExpiresAt       int64
}

// shardBaseOf returns the non-empty date-shard prefix (preserving original case)
// when tableType is TABLE (or empty) and tableName ends in a valid 8-digit
// YYYYMMDD calendar date preceded by a non-digit character.
func shardBaseOf(tableName string, tableType TableType) string {
	if len(tableName) <= 8 || tableName[len(tableName)-8] > '2' {
		return ""
	}

	return shardBaseSlow(tableName, tableType)
}

func shardBaseSlow(tableName string, tableType TableType) string {
	n := len(tableName)
	if n <= 8 || tableName[n-1]-'0' > 9 || (tableType != "" && tableType != TableTypeTable) || isASCIIDigit(tableName[n-9]) {
		return ""
	}

	s := tableName[n-8:]
	u := uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
		uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56
	d := u ^ 0x3030303030303030
	if (d|(d+0x0606060606060606))&0xf0f0f0f0f0f0f0f0 != 0 {
		return ""
	}

	year := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	month := int(s[4]-'0')*10 + int(s[5]-'0')
	day := int(s[6]-'0')*10 + int(s[7]-'0')
	if year < 1970 || year > 2199 || month < 1 || month > 12 || day < 1 || day > maxDaysInMonth(year, month) {
		return ""
	}

	return tableName[:n-8]
}

func maxDaysInMonth(year, month int) int {
	switch month {
	case 4, 6, 9, 11:
		return 30
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}

		return 28
	default:
		return 31
	}
}

func shardBaseLowerOf(tableName string, tableType TableType) string {
	base := shardBaseOf(tableName, tableType)
	if base == "" {
		return ""
	}

	return strings.ToLower(base)
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func (c *diskCache) setRetentionTTL(d time.Duration) {
	c.retentionNS.Store(int64(d))
}

func (c *diskCache) effectiveRetentionTTL() time.Duration {
	if c.policy.maxTTL() <= 0 {
		return 0
	}

	ret := time.Duration(c.retentionNS.Load())

	if ret <= 0 {
		return defaultIndexRetentionTTL
	}

	return ret
}

func (c *diskCache) indexRetentionTTL() time.Duration {
	return max(c.policy.basePruneTTL(), c.effectiveRetentionTTL())
}

func (c *diskCache) canPersistProjects() bool {
	return c.policy.maxTTL() > 0
}

func (c *diskCache) markCoverageDirty() {
	c.coverageMu.Lock()
	c.coverageDirty = true
	c.coverageGen++
	c.coverageMu.Unlock()
}

// ensureSchemaMigrations upgrades cache.db sequentially across PRAGMA
// user_version while preserving existing listings.
func (c *diskCache) ensureSchemaMigrations(ctx context.Context, db *sql.DB) error {
	var userVersion int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&userVersion); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}

	if userVersion >= catalogIndexSchemaVersion {
		return ensureCurrentV9Schema(ctx, db)
	}

	if userVersion >= catalogIndexV8SchemaVersion {
		if err := ensureCurrentV8Schema(ctx, db); err != nil {
			return err
		}

		return ensureSchemaV9(ctx, db)
	}

	if userVersion >= catalogIndexV7SchemaVersion {
		if err := ensureCurrentV7Schema(ctx, db); err != nil {
			return err
		}

		if err := ensureSchemaV8(ctx, db); err != nil {
			return err
		}

		return ensureSchemaV9(ctx, db)
	}

	if userVersion >= catalogIndexV6SchemaVersion {
		if err := ensureCurrentV6Schema(ctx, db); err != nil {
			return err
		}
	} else {
		if err := c.ensureLegacySchemas(ctx, db, userVersion); err != nil {
			return err
		}

		if err := ensureSchemaV6(ctx, db); err != nil {
			return err
		}
	}

	if err := ensureSchemaV7(ctx, db); err != nil {
		return err
	}

	if err := ensureSchemaV8(ctx, db); err != nil {
		return err
	}

	return ensureSchemaV9(ctx, db)
}

func (c *diskCache) ensureLegacySchemas(ctx context.Context, db *sql.DB, userVersion int) error {
	if userVersion < catalogIndexV2SchemaVersion {
		if err := ensureV2ColumnsAndIndexes(ctx, db); err != nil {
			return err
		}

		if userVersion < tableListEntrySchemaVersion {
			if err := c.ensureTableListEntryBackfill(ctx, db); err != nil {
				return err
			}
		}

		if err := c.ensureCatalogIndexBackfillV2(ctx, db); err != nil {
			return err
		}
	}

	if userVersion < catalogIndexV3SchemaVersion {
		if err := ensureSchemaV3(ctx, db); err != nil {
			return err
		}
	}

	if userVersion < catalogIndexV4SchemaVersion {
		if err := ensureSchemaV4(ctx, db); err != nil {
			return err
		}
	}

	if userVersion < catalogIndexV5SchemaVersion {
		if err := ensureSchemaV5(ctx, db); err != nil {
			return err
		}
	}

	return nil
}

type friendlyLowerTableSQL struct {
	name      string
	addColSQL string
	selectSQL string
	updateSQL string
	indexName string
	indexSQL  string
}

var friendlyLowerTables = []friendlyLowerTableSQL{
	{
		name:      "project_cache",
		addColSQL: `ALTER TABLE project_cache ADD COLUMN friendly_lower TEXT NOT NULL DEFAULT ''`,
		selectSQL: `SELECT rowid, friendly_name FROM project_cache WHERE rowid > ? AND friendly_name != '' AND friendly_lower = '' ORDER BY rowid ASC LIMIT ?`,
		updateSQL: `UPDATE project_cache SET friendly_lower = ? WHERE rowid = ?`,
	},
	{
		name:      "dataset_list_entry_cache",
		addColSQL: `ALTER TABLE dataset_list_entry_cache ADD COLUMN friendly_lower TEXT NOT NULL DEFAULT ''`,
		selectSQL: `SELECT rowid, friendly_name FROM dataset_list_entry_cache WHERE rowid > ? AND friendly_name != '' AND friendly_lower = '' ORDER BY rowid ASC LIMIT ?`,
		updateSQL: `UPDATE dataset_list_entry_cache SET friendly_lower = ? WHERE rowid = ?`,
	},
	{
		name:      "table_list_entry_cache",
		addColSQL: `ALTER TABLE table_list_entry_cache ADD COLUMN friendly_lower TEXT NOT NULL DEFAULT ''`,
		selectSQL: `SELECT rowid, friendly_name FROM table_list_entry_cache WHERE rowid > ? AND friendly_name != '' AND friendly_lower = '' ORDER BY rowid ASC LIMIT ?`,
		updateSQL: `UPDATE table_list_entry_cache SET friendly_lower = ? WHERE rowid = ?`,
		indexName: "idx_table_list_entry_friendly",
		indexSQL: `CREATE INDEX IF NOT EXISTS idx_table_list_entry_friendly
			   ON table_list_entry_cache (dataset_lower, friendly_lower, project_lower)
			   WHERE friendly_lower != ''`,
	},
	{
		name:      "table_cache",
		addColSQL: `ALTER TABLE table_cache ADD COLUMN friendly_lower TEXT NOT NULL DEFAULT ''`,
		selectSQL: `SELECT rowid, friendly_name FROM table_cache WHERE rowid > ? AND friendly_name != '' AND friendly_lower = '' ORDER BY rowid ASC LIMIT ?`,
		updateSQL: `UPDATE table_cache SET friendly_lower = ? WHERE rowid = ?`,
		indexName: "idx_table_cache_friendly",
		indexSQL: `CREATE INDEX IF NOT EXISTS idx_table_cache_friendly
			   ON table_cache (dataset_lower, friendly_lower, project_lower)
			   WHERE friendly_lower != ''`,
	},
}

func ensureCurrentV6Schema(ctx context.Context, db *sql.DB) error {
	if err := ensureCurrentV5Schema(ctx, db); err != nil {
		return err
	}

	return ensureV6FriendlyLowerSchema(ctx, db, false)
}

func ensureSchemaV6(ctx context.Context, db *sql.DB) error {
	if err := ensureV6FriendlyLowerSchema(ctx, db, true); err != nil {
		return err
	}

	if _, err := db.ExecContext(ctx, `PRAGMA user_version = 6`); err != nil {
		return fmt.Errorf("set user_version = 6: %w", err)
	}

	return nil
}

func ensureV6FriendlyLowerSchema(ctx context.Context, db *sql.DB, forceBackfill bool) error {
	for _, tbl := range friendlyLowerTables {
		has, err := tableHasColumn(ctx, db, tbl.name, "friendly_lower")
		if err != nil {
			return err
		}
		if !has {
			if _, err := db.ExecContext(ctx, tbl.addColSQL); err != nil {
				return fmt.Errorf("add column %s.friendly_lower: %w", tbl.name, err)
			}
		}
		if tbl.indexSQL != "" {
			if _, err := db.ExecContext(ctx, tbl.indexSQL); err != nil {
				return fmt.Errorf("create partial %s: %w", tbl.indexName, err)
			}
		}
		if !has || forceBackfill {
			if err := backfillFriendlyLower(ctx, db, tbl); err != nil {
				return err
			}
		}
	}

	return nil
}

type friendlyLowerRowUpdate struct {
	rowID int64
	lower string
}

func backfillFriendlyLower(ctx context.Context, db *sql.DB, tbl friendlyLowerTableSQL) error {
	var (
		lastRowID int64
		updates   = make([]friendlyLowerRowUpdate, 0, maxBulkWriteChunkRows)
	)

	for {
		fetched, nextRowID, err := readFriendlyLowerChunk(ctx, db, tbl, lastRowID, &updates)
		if err != nil {
			return err
		}
		if fetched == 0 {
			return nil
		}
		lastRowID = nextRowID

		if len(updates) > 0 {
			if err := writeFriendlyLowerChunk(ctx, db, tbl, updates); err != nil {
				return err
			}
		}

		if fetched < maxBulkWriteChunkRows {
			return nil
		}
	}
}

func readFriendlyLowerChunk(
	ctx context.Context,
	db *sql.DB,
	tbl friendlyLowerTableSQL,
	afterRowID int64,
	updates *[]friendlyLowerRowUpdate,
) (fetched int, lastRowID int64, err error) {
	rows, err := db.QueryContext(ctx, tbl.selectSQL, afterRowID, maxBulkWriteChunkRows)
	if err != nil {
		return 0, afterRowID, fmt.Errorf("query %s for friendly_lower backfill: %w", tbl.name, err)
	}
	defer func() { _ = rows.Close() }()

	*updates = (*updates)[:0]
	lastRowID = afterRowID

	for rows.Next() {
		var (
			rowID    int64
			friendly string
		)
		if scanErr := rows.Scan(&rowID, &friendly); scanErr != nil {
			continue
		}
		fetched++
		lastRowID = rowID
		if lower := strings.ToLower(friendly); lower != "" {
			*updates = append(*updates, friendlyLowerRowUpdate{rowID: rowID, lower: lower})
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return fetched, lastRowID, fmt.Errorf("iterate %s for friendly_lower backfill: %w", tbl.name, rowsErr)
	}

	return fetched, lastRowID, nil
}

func writeFriendlyLowerChunk(ctx context.Context, db *sql.DB, tbl friendlyLowerTableSQL, updates []friendlyLowerRowUpdate) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin %s friendly_lower backfill tx: %w", tbl.name, err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, tbl.updateSQL)
	if err != nil {
		return fmt.Errorf("prepare %s friendly_lower backfill: %w", tbl.name, err)
	}
	defer func() { _ = stmt.Close() }()

	for _, u := range updates {
		if _, err := stmt.ExecContext(ctx, u.lower, u.rowID); err != nil {
			return fmt.Errorf("update %s.friendly_lower: %w", tbl.name, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit %s friendly_lower backfill tx: %w", tbl.name, err)
	}

	return nil
}

func ensureCurrentV4Schema(ctx context.Context, db *sql.DB) error {
	hasShardBase, err := tableHasColumn(ctx, db, "table_cache", "shard_base_lower")
	if err != nil {
		return err
	}

	if hasShardBase {
		var hasIdx int
		_ = db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_table_cache_shard'`).Scan(&hasIdx)
		if hasIdx == 1 {
			return nil
		}
	}

	return ensureV4TableCacheShardSchema(ctx, db)
}

func ensureSchemaV4(ctx context.Context, db *sql.DB) error {
	if err := ensureV4TableCacheShardSchema(ctx, db); err != nil {
		return err
	}

	if _, err := db.ExecContext(ctx, `PRAGMA user_version = 4`); err != nil {
		return fmt.Errorf("set user_version = 4: %w", err)
	}

	return nil
}

func ensureV4TableCacheShardSchema(ctx context.Context, db *sql.DB) error {
	hasShardBase, err := tableHasColumn(ctx, db, "table_cache", "shard_base_lower")
	if err != nil {
		return err
	}

	if !hasShardBase {
		if _, err := db.ExecContext(
			ctx,
			`ALTER TABLE table_cache ADD COLUMN shard_base_lower TEXT NOT NULL DEFAULT ''`,
		); err != nil {
			return fmt.Errorf("add column table_cache.shard_base_lower: %w", err)
		}
	}

	if err := backfillTableCacheShardBasesV4(ctx, db); err != nil {
		return err
	}

	if _, err := db.ExecContext(
		ctx,
		`CREATE INDEX IF NOT EXISTS idx_table_cache_shard
		   ON table_cache (shard_base_lower, project_lower, dataset_lower)
		   WHERE shard_base_lower != ''`,
	); err != nil {
		return fmt.Errorf("create partial idx_table_cache_shard: %w", err)
	}

	return nil
}

func backfillTableCacheShardBasesV4(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(
		ctx,
		`SELECT rowid, table_name, table_type
		   FROM table_cache
		  WHERE shard_base_lower = ''
		    AND (table_type = '' OR table_type = 'TABLE')`,
	)
	if err != nil {
		return fmt.Errorf("query table_cache for shard backfill: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var updates []shardBackfillUpdate
	for rows.Next() {
		var (
			rowID int64
			name  string
			typ   string
		)
		if scanErr := rows.Scan(&rowID, &name, &typ); scanErr != nil {
			continue
		}

		if base := shardBaseLowerOf(name, TableType(typ)); base != "" {
			updates = append(updates, shardBackfillUpdate{rowID: rowID, shardBaseLower: base})
		}
	}

	if rowsErr := rows.Err(); rowsErr != nil {
		return fmt.Errorf("iterate table_cache for shard backfill: %w", rowsErr)
	}

	if len(updates) == 0 {
		return nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin table_cache shard backfill tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `UPDATE table_cache SET shard_base_lower = ? WHERE rowid = ?`)
	if err != nil {
		return fmt.Errorf("prepare table_cache shard backfill update: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, u := range updates {
		if _, err := stmt.ExecContext(ctx, u.shardBaseLower, u.rowID); err != nil {
			return fmt.Errorf("update table_cache.shard_base_lower: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit table_cache shard backfill tx: %w", err)
	}

	return nil
}

func ensureSchemaV3(ctx context.Context, db *sql.DB) error {
	hasEntryCount, err := tableHasColumn(ctx, db, "table_list_cache", "entry_count")
	if err != nil {
		return err
	}

	if !hasEntryCount {
		if _, err := db.ExecContext(
			ctx,
			`ALTER TABLE table_list_cache ADD COLUMN entry_count INTEGER NOT NULL DEFAULT 0`,
		); err != nil {
			return fmt.Errorf("add column table_list_cache.entry_count: %w", err)
		}
	}

	if _, err := db.ExecContext(
		ctx,
		`UPDATE table_list_cache
		    SET entry_count = (
		        SELECT COUNT(*)
		          FROM table_list_entry_cache e
		         WHERE e.project_lower = table_list_cache.project_lower
		           AND e.dataset_lower = table_list_cache.dataset_lower
		    )
		  WHERE entry_count = 0 AND is_empty = 0`,
	); err != nil {
		return fmt.Errorf("backfill table_list_cache.entry_count: %w", err)
	}

	// Replace full idx_table_list_entry_shard with a partial index so unsharded
	// rows (shard_base_lower = '') never pollute the shard index or invert plans (P0-1).
	if _, err := db.ExecContext(ctx, `DROP INDEX IF EXISTS idx_table_list_entry_shard`); err != nil {
		return fmt.Errorf("drop legacy idx_table_list_entry_shard: %w", err)
	}

	if _, err := db.ExecContext(
		ctx,
		`CREATE INDEX IF NOT EXISTS idx_table_list_entry_shard
		   ON table_list_entry_cache (shard_base_lower, project_lower, dataset_lower)
		   WHERE shard_base_lower != ''`,
	); err != nil {
		return fmt.Errorf("create partial idx_table_list_entry_shard: %w", err)
	}

	// Drop redundant idx_table_list_entry_fetched now that entry_count tracks
	// table totals and search queries avoid fetched_at scans (P2-5).
	if _, err := db.ExecContext(ctx, `DROP INDEX IF EXISTS idx_table_list_entry_fetched`); err != nil {
		return fmt.Errorf("drop idx_table_list_entry_fetched: %w", err)
	}

	if _, err := db.ExecContext(ctx, `PRAGMA user_version = 3`); err != nil {
		return fmt.Errorf("set user_version = 3: %w", err)
	}

	return nil
}

func ensureV2ColumnsAndIndexes(ctx context.Context, db *sql.DB) error {
	alters := []struct {
		table  string
		column string
		ddl    string
	}{
		{"dataset_list_cache", "is_empty", `ALTER TABLE dataset_list_cache ADD COLUMN is_empty INTEGER NOT NULL DEFAULT 0`},
		{"dataset_list_cache", "is_partial", `ALTER TABLE dataset_list_cache ADD COLUMN is_partial INTEGER NOT NULL DEFAULT 0`},
		{"table_list_cache", "is_empty", `ALTER TABLE table_list_cache ADD COLUMN is_empty INTEGER NOT NULL DEFAULT 0`},
		{"table_list_cache", "is_partial", `ALTER TABLE table_list_cache ADD COLUMN is_partial INTEGER NOT NULL DEFAULT 0`},
		{"table_list_entry_cache", "shard_base_lower", `ALTER TABLE table_list_entry_cache ADD COLUMN shard_base_lower TEXT NOT NULL DEFAULT ''`},
	}

	for _, a := range alters {
		has, err := tableHasColumn(ctx, db, a.table, a.column)
		if err != nil {
			return err
		}

		if has {
			continue
		}

		if _, err := db.ExecContext(ctx, a.ddl); err != nil {
			return fmt.Errorf("add column %s.%s: %w", a.table, a.column, err)
		}
	}

	if _, err := db.ExecContext(
		ctx,
		`CREATE INDEX IF NOT EXISTS idx_table_list_entry_shard
		   ON table_list_entry_cache (shard_base_lower, project_lower, dataset_lower)
		   WHERE shard_base_lower != ''`,
	); err != nil {
		return fmt.Errorf("create idx_table_list_entry_shard: %w", err)
	}

	return nil
}

func tableHasColumn(ctx context.Context, db *sql.DB, table, column string) (bool, error) {
	var query string
	switch table {
	case "table_cache":
		query = `PRAGMA table_info(table_cache)`
	case "project_cache":
		query = `PRAGMA table_info(project_cache)`
	case "dataset_list_cache":
		query = `PRAGMA table_info(dataset_list_cache)`
	case "dataset_list_entry_cache":
		query = `PRAGMA table_info(dataset_list_entry_cache)`
	case "table_list_cache":
		query = `PRAGMA table_info(table_list_cache)`
	case "table_list_entry_cache":
		query = `PRAGMA table_info(table_list_entry_cache)`
	case "routine_list_entry_cache":
		query = `PRAGMA table_info(routine_list_entry_cache)`
	case "model_list_entry_cache":
		query = `PRAGMA table_info(model_list_entry_cache)`
	case "view_lineage_state":
		query = `PRAGMA table_info(view_lineage_state)`
	default:
		return false, fmt.Errorf("unknown migration table %q", table)
	}

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return false, fmt.Errorf("inspect columns of %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if scanErr := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); scanErr != nil {
			continue
		}

		if strings.EqualFold(name, column) {
			return true, nil
		}
	}

	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate columns of %s: %w", table, err)
	}

	return false, nil
}

type datasetListBlobRow struct {
	project   string
	payload   []byte
	fetchedAt int64
}

func (c *diskCache) ensureCatalogIndexBackfillV2(ctx context.Context, db *sql.DB) error {
	if err := c.backfillDatasetListEntriesV2(ctx, db); err != nil {
		return err
	}

	if err := backfillTableShardBasesV2(ctx, db); err != nil {
		return err
	}

	if _, err := db.ExecContext(ctx, `PRAGMA user_version = 2`); err != nil {
		return fmt.Errorf("set user_version = 2: %w", err)
	}

	return nil
}

func (c *diskCache) backfillDatasetListEntriesV2(ctx context.Context, db *sql.DB) error {
	limit := c.maxLists
	if limit <= 0 {
		limit = maxDiskCacheLists
	}

	blobs, err := readDatasetListBlobsForV2(ctx, db, limit)
	if err != nil {
		return err
	}

	for _, b := range blobs {
		if err := ctx.Err(); err != nil {
			return err
		}

		names, ok := decodeCachedDatasetNames(b.payload)
		if !ok || len(names) == 0 {
			continue
		}

		summaries := make([]DatasetSummary, 0, len(names))
		for _, ds := range names {
			summaries = append(summaries, DatasetSummary{
				Ref: DatasetRef{Project: b.project, Dataset: ds},
			})
		}

		if err := c.upsertDatasetEntriesChunked(ctx, db, b.project, summaries, b.fetchedAt); err != nil {
			return err
		}
	}

	return nil
}

func readDatasetListBlobsForV2(ctx context.Context, db *sql.DB, limit int) ([]datasetListBlobRow, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT project, payload, fetched_at
		   FROM dataset_list_cache
		  WHERE is_empty = 0
		  ORDER BY fetched_at DESC
		  LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("query dataset_list_cache for v2 backfill: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var blobs []datasetListBlobRow
	for rows.Next() {
		var r datasetListBlobRow
		if scanErr := rows.Scan(&r.project, &r.payload, &r.fetchedAt); scanErr != nil || r.project == "" {
			continue
		}
		blobs = append(blobs, r)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate dataset_list_cache for v2 backfill: %w", err)
	}

	return blobs, nil
}

func decodeCachedDatasetNames(payload []byte) ([]string, bool) {
	raw, decErr := decompressPayload(payload)
	if decErr != nil {
		return nil, false
	}

	var list []string
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, false
	}

	return filterPersistentDatasets(list), true
}

func (c *diskCache) upsertDatasetEntriesChunked(
	ctx context.Context,
	db *sql.DB,
	project string,
	datasets []DatasetSummary,
	fetchedAt int64,
) error {
	projLower := strings.ToLower(project)
	maxIndexed := c.maxIndexedDatasets
	if maxIndexed <= 0 {
		maxIndexed = maxIndexedDatasetsPerProject
	}

	limit := min(len(datasets), maxIndexed)
	for start := 0; start < limit; start += maxBulkWriteChunkRows {
		end := min(start+maxBulkWriteChunkRows, limit)
		if err := upsertDatasetEntriesBatch(ctx, db, projLower, project, datasets[start:end], fetchedAt); err != nil {
			return err
		}
	}

	return nil
}

func upsertDatasetEntriesBatch(
	ctx context.Context,
	db *sql.DB,
	projLower, project string,
	batch []DatasetSummary,
	fetchedAt int64,
) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin dataset entry batch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := insertDatasetEntriesTx(ctx, tx, projLower, project, batch, fetchedAt, nil); err != nil {
		return err
	}

	if err := replaceDatasetBatchLabelsTx(ctx, tx, projLower, batch, false); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit dataset entry batch tx: %w", err)
	}

	return nil
}

const (
	// maxMultiRowInsertBatch bounds multi-value SQLite INSERT batches to 64 rows
	// (64*13 = 832 bind params for table_list_entry_cache; 64*11 = 704 for
	// dataset_list_entry_cache), safely below SQLite's legacy 999-parameter limit
	// while cutting per-row ExecContext overhead by ~64x (P1-2).
	maxMultiRowInsertBatch     = 64
	datasetEntryInsertColCount = 11
	tableListEntryInsertColCnt = 13
	datasetEntryValueTuple     = "(?,?,?,?,?,?,?,?,?,?,?)"
	tableListEntryValueTuple   = "(?,?,?,?,?,?,?,?,?,?,?,?,?)"
)

var (
	datasetEntryBatch64SQL   = buildDatasetEntryInsertSQL(maxMultiRowInsertBatch)
	tableListEntryBatch64SQL = buildTableListEntryInsertSQL(maxMultiRowInsertBatch)
)

func repeatSQLValueTuples(tuple string, n int) string {
	if n <= 0 {
		return ""
	}

	var b strings.Builder
	b.Grow(n*(len(tuple)+1) - 1)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(tuple)
	}

	return b.String()
}

func buildDatasetEntryInsertSQL(rows int) string {
	return `INSERT INTO dataset_list_entry_cache (
			project_lower, dataset_lower, project, dataset,
			friendly_name, friendly_lower, location, dataset_type, fetched_at,
			creation_ns, modified_ns
		) VALUES ` + repeatSQLValueTuples(datasetEntryValueTuple, rows) + `
		ON CONFLICT(project_lower, dataset_lower) DO UPDATE SET
			project        = excluded.project,
			dataset        = excluded.dataset,
			friendly_name  = excluded.friendly_name,
			friendly_lower = excluded.friendly_lower,
			location       = CASE WHEN excluded.location != '' THEN excluded.location ELSE dataset_list_entry_cache.location END,
			dataset_type   = CASE WHEN excluded.dataset_type != '' THEN excluded.dataset_type ELSE dataset_list_entry_cache.dataset_type END,
			fetched_at     = excluded.fetched_at,
			` + storedTimesMergeSQL("dataset_list_entry_cache", "excluded.creation_ns", "excluded.modified_ns")
}

func buildTableListEntryInsertSQL(rows int) string {
	return `INSERT INTO table_list_entry_cache (
			project_lower, dataset_lower, table_lower,
			project, dataset, table_name, table_type, friendly_name, friendly_lower,
			shard_base_lower, fetched_at, creation_ns, modified_ns
		) VALUES ` + repeatSQLValueTuples(tableListEntryValueTuple, rows) + `
		ON CONFLICT(project_lower, dataset_lower, table_lower) DO UPDATE SET
			project          = excluded.project,
			dataset          = excluded.dataset,
			table_name       = excluded.table_name,
			table_type       = excluded.table_type,
			friendly_name    = excluded.friendly_name,
			friendly_lower   = excluded.friendly_lower,
			shard_base_lower = excluded.shard_base_lower,
			fetched_at       = excluded.fetched_at,
			` + storedTimesMergeSQL("table_list_entry_cache", "excluded.creation_ns", "excluded.modified_ns")
}

type multiRowInsertBatcher struct {
	tx         *sql.Tx
	tableLabel string
	fullSQL    string
	buildSQL   func(int) string
	fullStmt   *sql.Stmt
	args       []any
	pending    int
}

func newMultiRowInsertBatcher(
	tx *sql.Tx,
	tableLabel, fullSQL string,
	buildSQL func(int) string,
	totalRows, cols int,
) *multiRowInsertBatcher {
	return &multiRowInsertBatcher{
		tx:         tx,
		tableLabel: tableLabel,
		fullSQL:    fullSQL,
		buildSQL:   buildSQL,
		args:       make([]any, 0, min(totalRows, maxMultiRowInsertBatch)*cols),
	}
}

func (b *multiRowInsertBatcher) close() {
	if b.fullStmt != nil {
		_ = b.fullStmt.Close()
	}
}

func (b *multiRowInsertBatcher) add(ctx context.Context, rowArgs ...any) error {
	b.args = append(b.args, rowArgs...)
	b.pending++
	if b.pending < maxMultiRowInsertBatch {
		return nil
	}

	if b.fullStmt == nil {
		stmt, err := b.tx.PrepareContext(ctx, b.fullSQL)
		if err != nil {
			return fmt.Errorf("prepare %s batch insert: %w", b.tableLabel, err)
		}
		b.fullStmt = stmt
	}

	if _, err := b.fullStmt.ExecContext(ctx, b.args...); err != nil {
		return fmt.Errorf("insert %s batch: %w", b.tableLabel, err)
	}

	b.args = b.args[:0]
	b.pending = 0

	return nil
}

func (b *multiRowInsertBatcher) flush(ctx context.Context) error {
	if b.pending == 0 {
		return nil
	}

	if _, err := b.tx.ExecContext(ctx, b.buildSQL(b.pending), b.args...); err != nil {
		return fmt.Errorf("insert %s: %w", b.tableLabel, err)
	}

	b.args = b.args[:0]
	b.pending = 0

	return nil
}

func insertDatasetEntriesTx(
	ctx context.Context,
	tx *sql.Tx,
	projLower, project string,
	batch []DatasetSummary,
	fetchedAt int64,
	carried map[string]objectTimes,
) error {
	b := newMultiRowInsertBatcher(
		tx,
		"dataset_list_entry_cache",
		datasetEntryBatch64SQL,
		buildDatasetEntryInsertSQL,
		len(batch),
		datasetEntryInsertColCount,
	)
	defer b.close()

	for _, ds := range batch {
		name := strings.TrimSpace(ds.Ref.Dataset)
		if name == "" || isTempDataset(name) {
			continue
		}

		lower := strings.ToLower(name)
		times := timesOf(ds.CreationTime, ds.ModifiedTime)
		if old, ok := carried[lower]; ok {
			times = mergeStoredTimes(old, times)
		}
		if err := b.add(
			ctx,
			projLower,
			lower,
			project,
			name,
			ds.FriendlyName,
			strings.ToLower(ds.FriendlyName),
			ds.Location,
			ds.Type,
			fetchedAt,
			times.created,
			times.modified,
		); err != nil {
			return err
		}
	}

	return b.flush(ctx)
}

type shardBackfillUpdate struct {
	rowID          int64
	shardBaseLower string
}

func backfillTableShardBasesV2(ctx context.Context, db *sql.DB) error {
	updates, err := readShardBackfillUpdates(ctx, db)
	if err != nil {
		return err
	}

	for start := 0; start < len(updates); start += maxBulkWriteChunkRows {
		end := min(start+maxBulkWriteChunkRows, len(updates))
		if err := applyShardBackfillChunk(ctx, db, updates[start:end]); err != nil {
			return err
		}
	}

	return nil
}

func readShardBackfillUpdates(ctx context.Context, db *sql.DB) ([]shardBackfillUpdate, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT rowid, table_name, table_type
		   FROM table_list_entry_cache
		  WHERE shard_base_lower = ''
		    AND (table_type = '' OR table_type = 'TABLE')`,
	)
	if err != nil {
		return nil, fmt.Errorf("query table_list_entry_cache for shard backfill: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var updates []shardBackfillUpdate
	for rows.Next() {
		var (
			rowID int64
			name  string
			typ   string
		)
		if scanErr := rows.Scan(&rowID, &name, &typ); scanErr != nil {
			continue
		}

		if base := shardBaseLowerOf(name, TableType(typ)); base != "" {
			updates = append(updates, shardBackfillUpdate{rowID: rowID, shardBaseLower: base})
		}
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate table_list_entry_cache for shard backfill: %w", err)
	}

	return updates, nil
}

func applyShardBackfillChunk(ctx context.Context, db *sql.DB, chunk []shardBackfillUpdate) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin shard backfill tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `UPDATE table_list_entry_cache SET shard_base_lower = ? WHERE rowid = ?`)
	if err != nil {
		return fmt.Errorf("prepare shard backfill update: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, u := range chunk {
		if _, err := stmt.ExecContext(ctx, u.shardBaseLower, u.rowID); err != nil {
			return fmt.Errorf("update shard_base_lower: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit shard backfill tx: %w", err)
	}

	return nil
}

// putProjects persists project summaries into project_cache when disk caching
// is enabled for those projects (baseTTL > 0 or per-project TTL > 0).
func (c *diskCache) putProjects(projects []ProjectSummary, now time.Time) {
	if len(projects) == 0 || !c.canPersistProjects() {
		return
	}

	if c.policy.baseTTL <= 0 {
		filtered := make([]ProjectSummary, 0, len(projects))
		for _, p := range projects {
			if c.policy.ttlForProject(p.ID) > 0 {
				filtered = append(filtered, p)
			}
		}
		projects = filtered
		if len(projects) == 0 {
			return
		}
	}

	maxProj := c.maxProjects
	if maxProj <= 0 {
		maxProj = maxDiskCacheProjects
	}

	limit := min(len(projects), maxProj)
	fetchedAt := now.UnixNano()

	for start := 0; start < limit; start += maxBulkWriteChunkRows {
		end := min(start+maxBulkWriteChunkRows, limit)
		batch := projects[start:end]

		db, release, err := c.acquireDB(true)
		if err != nil {
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
		execErr := upsertProjectsBatch(ctx, db, batch, fetchedAt)
		if execErr == nil && end == limit {
			c.maybePruneOnWrite(ctx, db, now)
		}
		cancel()
		release()

		if execErr != nil {
			c.resetIfCorrupt(db, execErr)

			return
		}
	}

	c.markCoverageDirty()
}

func upsertProjectsBatch(ctx context.Context, db *sql.DB, batch []ProjectSummary, fetchedAt int64) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin project_cache batch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(
		ctx,
		`INSERT INTO project_cache (project_lower, project, friendly_name, friendly_lower, fetched_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(project_lower) DO UPDATE SET
		     project        = excluded.project,
		     friendly_name  = CASE WHEN excluded.friendly_name != '' THEN excluded.friendly_name ELSE project_cache.friendly_name END,
		     friendly_lower = CASE WHEN excluded.friendly_name != '' THEN excluded.friendly_lower ELSE project_cache.friendly_lower END,
		     fetched_at     = excluded.fetched_at`,
	)
	if err != nil {
		return fmt.Errorf("prepare project_cache insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, p := range batch {
		id := strings.TrimSpace(p.ID)
		if id == "" {
			continue
		}

		friendly := strings.TrimSpace(p.FriendlyName)
		if _, err := stmt.ExecContext(ctx, strings.ToLower(id), id, friendly, strings.ToLower(friendly), fetchedAt); err != nil {
			return fmt.Errorf("insert project_cache: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit project_cache batch tx: %w", err)
	}

	return nil
}

func (c *diskCache) runDiskWriteChunk(now time.Time, pruneAfter bool, fn func(ctx context.Context, db *sql.DB) error) bool {
	db, release, err := c.acquireDB(true)
	if err != nil {
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	execErr := fn(ctx, db)
	if execErr == nil && pruneAfter {
		c.maybePruneOnWrite(ctx, db, now)
	}
	cancel()
	release()

	if execErr != nil {
		c.resetIfCorrupt(db, execErr)

		return false
	}

	return true
}

func (c *diskCache) nextBulkWriteTimestamp(fetchedAt int64) int64 {
	for {
		prev := c.lastBulkWriteNS.Load()
		next := fetchedAt
		if next <= prev {
			next = prev + 1
		}
		if c.lastBulkWriteNS.CompareAndSwap(prev, next) {
			return next
		}
	}
}

func (c *diskCache) writeDatasetListChunks(
	projLower, project string,
	payload []byte,
	isEmpty, partial bool,
	items []DatasetSummary,
	now time.Time,
) bool {
	fetchedAt := now.UnixNano()
	if len(items) <= maxBulkWriteChunkRows {
		return c.runDiskWriteChunk(now, true, func(ctx context.Context, db *sql.DB) error {
			return writeDatasetListAtomic(ctx, db, projLower, project, payload, isEmpty, partial, items, fetchedAt, false)
		})
	}

	c.bulkWriteMu.Lock()
	defer c.bulkWriteMu.Unlock()

	writeTS := c.nextBulkWriteTimestamp(fetchedAt)
	lastStart := ((len(items) - 1) / maxBulkWriteChunkRows) * maxBulkWriteChunkRows

	for start := 0; start < lastStart; start += maxBulkWriteChunkRows {
		end := start + maxBulkWriteChunkRows
		if !c.runDiskWriteChunk(now, false, func(ctx context.Context, db *sql.DB) error {
			return upsertDatasetEntriesBatch(ctx, db, projLower, project, items[start:end], writeTS)
		}) {
			return false
		}
	}

	return c.runDiskWriteChunk(now, true, func(ctx context.Context, db *sql.DB) error {
		return writeDatasetListAtomic(ctx, db, projLower, project, payload, isEmpty, partial, items[lastStart:], writeTS, true)
	})
}

// putDatasetListSummaries persists a project's dataset listing into
// dataset_list_cache (maintaining is_empty / is_partial flags) and
// dataset_list_entry_cache.
func (c *diskCache) putDatasetListSummaries(project string, datasets []DatasetSummary, partial bool, now time.Time) {
	if project == "" || c.policy.ttlForProject(project) <= 0 {
		return
	}

	clean := filterPersistentDatasetSummaries(project, datasets)
	isEmpty := len(clean) == 0 && !partial

	names := make([]string, 0, len(clean))
	for _, ds := range clean {
		names = append(names, ds.Ref.Dataset)
	}

	raw, err := json.Marshal(names)
	if err != nil {
		return
	}

	payload, err := compressPayload(raw)
	if err != nil {
		return
	}

	projLower := strings.ToLower(project)

	maxIndexed := c.maxIndexedDatasets
	if maxIndexed <= 0 {
		maxIndexed = maxIndexedDatasetsPerProject
	}

	limit := min(len(clean), maxIndexed)
	if len(clean) > maxIndexed {
		c.logger.Warn(
			"dataset list exceeds search index cap; extra datasets were omitted from cross-project search",
			slog.String("project", project),
			slog.Int("datasets", len(clean)),
			slog.Int("max_indexed", maxIndexed),
		)
	}

	if !c.writeDatasetListChunks(projLower, project, payload, isEmpty, partial, clean[:limit], now) {
		return
	}

	c.markCoverageDirty()
}

func writeDatasetListAtomic(
	ctx context.Context,
	db *sql.DB,
	projLower, project string,
	payload []byte,
	isEmpty, isPartial bool,
	batch []DatasetSummary,
	fetchedAt int64,
	keepMatchingFetchedAt bool,
) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin dataset list tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO dataset_list_cache (
			project_lower, project, payload, fetched_at, is_empty, is_partial
		) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_lower) DO UPDATE SET
			project    = excluded.project,
			payload    = excluded.payload,
			fetched_at = excluded.fetched_at,
			is_empty   = excluded.is_empty,
			is_partial = excluded.is_partial`,
		projLower,
		project,
		payload,
		fetchedAt,
		boolToInt(isEmpty),
		boolToInt(isPartial),
	); err != nil {
		return fmt.Errorf("upsert dataset_list_cache: %w", err)
	}

	var carried map[string]objectTimes
	if !keepMatchingFetchedAt {
		var readErr error
		carried, readErr = readStoredTimesTx(ctx, tx,
			`SELECT dataset_lower, creation_ns, modified_ns
			   FROM dataset_list_entry_cache
			  WHERE project_lower = ? AND (creation_ns != 0 OR modified_ns != 0)`,
			projLower)
		if readErr != nil {
			return readErr
		}

		if _, err := tx.ExecContext(
			ctx,
			`DELETE FROM dataset_list_entry_cache WHERE project_lower = ?`,
			projLower,
		); err != nil {
			return fmt.Errorf("clear dataset_list_entry_cache: %w", err)
		}
	}

	if len(batch) > 0 {
		if err := insertDatasetEntriesTx(ctx, tx, projLower, project, batch, fetchedAt, carried); err != nil {
			return err
		}

		// Covers the earlier chunks of a chunked write too: the pickup is
		// per project.
		if err := pickUpStoredDatasetTimesTx(ctx, tx, projLower); err != nil {
			return err
		}
	}

	if err := replaceDatasetBatchLabelsTx(ctx, tx, projLower, batch, !keepMatchingFetchedAt); err != nil {
		return err
	}

	if keepMatchingFetchedAt {
		if _, err := tx.ExecContext(
			ctx,
			`DELETE FROM dataset_list_entry_cache WHERE project_lower = ? AND fetched_at != ?`,
			projLower,
			fetchedAt,
		); err != nil {
			return fmt.Errorf("prune stale dataset_list_entry_cache: %w", err)
		}

		if err := pruneStaleProjectDatasetLabelsTx(ctx, tx, projLower); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit dataset list tx: %w", err)
	}

	return nil
}

func filterPersistentDatasetSummaries(project string, datasets []DatasetSummary) []DatasetSummary {
	if len(datasets) == 0 {
		return nil
	}

	out := make([]DatasetSummary, 0, len(datasets))
	for _, ds := range datasets {
		name := strings.TrimSpace(ds.Ref.Dataset)
		if name == "" || isTempDataset(name) {
			continue
		}

		proj := strings.TrimSpace(ds.Ref.Project)
		if proj == "" {
			proj = project
		}

		out = append(out, DatasetSummary{
			Ref:          DatasetRef{Project: proj, Dataset: name},
			FriendlyName: strings.TrimSpace(ds.FriendlyName),
			Location:     strings.TrimSpace(ds.Location),
			Type:         strings.ToUpper(strings.TrimSpace(ds.Type)),
			Labels:       normalizeLabels(ds.Labels),
			CreationTime: truncTime(ds.CreationTime),
			ModifiedTime: truncTime(ds.ModifiedTime),
		})
	}

	return out
}

// putTableListWithFlags persists a dataset's table listing while preserving the
// parent-row invariant (M3): empty and partial datasets always write a parent
// row in table_list_cache with payload='[]' so maxDiskCacheLists and orphan
// cascade deletes never wipe out partial datasets.
func (c *diskCache) putTableListWithFlags(project, dataset string, tables []TableSummary, partial bool, now time.Time) {
	c.putTableListWithOptions(project, dataset, tables, partial, true, now)
}

func (c *diskCache) putTableListWithOptions(project, dataset string, tables []TableSummary, partial, replaceLabels bool, now time.Time) {
	if project == "" || dataset == "" || isTempDataset(dataset) {
		return
	}

	if c.policy.ttlForProject(project) <= 0 {
		return
	}

	isEmpty := len(tables) == 0 && !partial

	var raw []byte
	var err error
	if isEmpty || partial {
		raw = []byte("[]")
	} else {
		raw, err = json.Marshal(tables)
		if err != nil {
			return
		}
	}

	payload, err := compressPayload(raw)
	if err != nil {
		return
	}

	maxIndexed := c.listEntryLimit()

	limit := min(len(tables), maxIndexed)
	if len(tables) > maxIndexed {
		c.logger.Warn(
			"table list exceeds search index cap; extra tables were omitted from cross-dataset search",
			slog.String("project", project),
			slog.String("dataset", dataset),
			slog.Int("tables", len(tables)),
			slog.Int("max_indexed", maxIndexed),
		)
	}

	if !c.writeTableListChunks(project, dataset, payload, isEmpty, partial, replaceLabels, tables[:limit], now) {
		return
	}

	c.markCoverageDirty()
}

func (c *diskCache) writeTableListChunks(
	project, dataset string,
	payload []byte,
	isEmpty, partial, replaceLabels bool,
	items []TableSummary,
	now time.Time,
) bool {
	fetchedAt := now.UnixNano()
	totalCount := len(items)
	if len(items) <= maxBulkWriteChunkRows {
		return c.runDiskWriteChunk(now, true, func(ctx context.Context, db *sql.DB) error {
			return writeTableListAtomic(ctx, db, project, dataset, payload, isEmpty, partial, replaceLabels, totalCount, items, fetchedAt, false)
		})
	}

	c.bulkWriteMu.Lock()
	defer c.bulkWriteMu.Unlock()

	writeTS := c.nextBulkWriteTimestamp(fetchedAt)
	lastStart := ((len(items) - 1) / maxBulkWriteChunkRows) * maxBulkWriteChunkRows

	for start := 0; start < lastStart; start += maxBulkWriteChunkRows {
		end := start + maxBulkWriteChunkRows
		if !c.runDiskWriteChunk(now, false, func(ctx context.Context, db *sql.DB) error {
			return insertTableListEntriesBatch(ctx, db, project, dataset, items[start:end], writeTS, replaceLabels)
		}) {
			return false
		}
	}

	return c.runDiskWriteChunk(now, true, func(ctx context.Context, db *sql.DB) error {
		return writeTableListAtomic(ctx, db, project, dataset, payload, isEmpty, partial, replaceLabels, totalCount, items[lastStart:], writeTS, true)
	})
}

func writeTableListAtomic(
	ctx context.Context,
	db *sql.DB,
	project, dataset string,
	payload []byte,
	isEmpty, isPartial, replaceLabels bool,
	entryCount int,
	batch []TableSummary,
	fetchedAt int64,
	keepMatchingFetchedAt bool,
) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin table list tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	projLower := strings.ToLower(project)
	dsLower := strings.ToLower(dataset)

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO table_list_cache (
			project_lower, dataset_lower, project, dataset, payload, fetched_at, is_empty, is_partial, entry_count
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_lower, dataset_lower) DO UPDATE SET
			project     = excluded.project,
			dataset     = excluded.dataset,
			payload     = excluded.payload,
			fetched_at  = excluded.fetched_at,
			is_empty    = excluded.is_empty,
			is_partial  = excluded.is_partial,
			entry_count = excluded.entry_count`,
		projLower,
		dsLower,
		project,
		dataset,
		payload,
		fetchedAt,
		boolToInt(isEmpty),
		boolToInt(isPartial),
		entryCount,
	); err != nil {
		return fmt.Errorf("upsert table_list_cache: %w", err)
	}

	var carried map[string]objectTimes
	if !keepMatchingFetchedAt {
		var readErr error
		carried, readErr = readStoredTimesTx(ctx, tx,
			`SELECT table_lower, creation_ns, modified_ns
			   FROM table_list_entry_cache
			  WHERE project_lower = ? AND dataset_lower = ? AND (creation_ns != 0 OR modified_ns != 0)`,
			projLower, dsLower)
		if readErr != nil {
			return readErr
		}

		if _, err := tx.ExecContext(
			ctx,
			`DELETE FROM table_list_entry_cache WHERE project_lower = ? AND dataset_lower = ?`,
			projLower,
			dsLower,
		); err != nil {
			return fmt.Errorf("clear table_list_entry_cache: %w", err)
		}
	}

	if len(batch) > 0 {
		if err := insertTableListEntriesTx(ctx, tx, project, dataset, batch, fetchedAt, carried); err != nil {
			return err
		}

		if err := pickUpStoredTableTimesTx(ctx, tx, projLower, dsLower); err != nil {
			return err
		}

		if err := pickUpViewBaseTimesTx(ctx, tx, projLower, dsLower); err != nil {
			return err
		}
	}

	if keepMatchingFetchedAt {
		if _, err := tx.ExecContext(
			ctx,
			`DELETE FROM table_list_entry_cache
			  WHERE project_lower = ? AND dataset_lower = ? AND fetched_at != ?`,
			projLower,
			dsLower,
			fetchedAt,
		); err != nil {
			return fmt.Errorf("prune stale table_list_entry_cache: %w", err)
		}
	}

	if err := syncTableListLabelsTx(ctx, tx, project, dataset, projLower, dsLower, batch, replaceLabels, keepMatchingFetchedAt); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit table list tx: %w", err)
	}

	return nil
}

func syncTableListLabelsTx(
	ctx context.Context,
	tx *sql.Tx,
	project, dataset, projLower, dsLower string,
	batch []TableSummary,
	replaceLabels, keepMatchingFetchedAt bool,
) error {
	if !replaceLabels {
		return pruneStaleDatasetTableLabelsTx(ctx, tx, projLower, dsLower)
	}
	if err := replaceTableBatchLabelsTx(ctx, tx, project, dataset, batch, !keepMatchingFetchedAt); err != nil {
		return err
	}
	if keepMatchingFetchedAt {
		return pruneStaleDatasetTableLabelsTx(ctx, tx, projLower, dsLower)
	}

	return nil
}

func insertTableListEntriesBatch(
	ctx context.Context,
	db *sql.DB,
	project, dataset string,
	batch []TableSummary,
	fetchedAt int64,
	replaceLabels bool,
) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin table list entry batch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := insertTableListEntriesTx(ctx, tx, project, dataset, batch, fetchedAt, nil); err != nil {
		return err
	}

	if err := pickUpStoredTableTimesTx(ctx, tx, strings.ToLower(project), strings.ToLower(dataset)); err != nil {
		return err
	}

	if err := pickUpViewBaseTimesTx(ctx, tx, strings.ToLower(project), strings.ToLower(dataset)); err != nil {
		return err
	}

	if replaceLabels {
		if err := replaceTableBatchLabelsTx(ctx, tx, project, dataset, batch, false); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit table list entry batch tx: %w", err)
	}

	return nil
}

func insertTableListEntriesTx(
	ctx context.Context,
	tx *sql.Tx,
	project, dataset string,
	batch []TableSummary,
	fetchedAt int64,
	carried map[string]objectTimes,
) error {
	projLower := strings.ToLower(project)
	dsLower := strings.ToLower(dataset)

	b := newMultiRowInsertBatcher(
		tx,
		"table_list_entry_cache",
		tableListEntryBatch64SQL,
		buildTableListEntryInsertSQL,
		len(batch),
		tableListEntryInsertColCnt,
	)
	defer b.close()

	for _, ts := range batch {
		if ts.Ref.Table == "" {
			continue
		}

		if ts.Ref.Project != "" && !strings.EqualFold(ts.Ref.Project, project) {
			continue
		}

		if ts.Ref.Dataset != "" && !strings.EqualFold(ts.Ref.Dataset, dataset) {
			continue
		}

		tblLower := strings.ToLower(ts.Ref.Table)
		times := timesOf(ts.CreationTime, ts.ModifiedTime)
		if old, ok := carried[tblLower]; ok {
			times = mergeStoredTimes(old, times)
		}
		if err := b.add(
			ctx,
			projLower,
			dsLower,
			tblLower,
			project,
			dataset,
			ts.Ref.Table,
			string(ts.Type),
			ts.FriendlyName,
			strings.ToLower(ts.FriendlyName),
			shardBaseLowerOf(ts.Ref.Table, ts.Type),
			fetchedAt,
			times.created,
			times.modified,
		); err != nil {
			return err
		}
	}

	return b.flush(ctx)
}

// readStoredTimesTx reads (name_lower, creation_ns, modified_ns) rows into a
// map so a delete-and-reinsert list rewrite can carry times that only an
// earlier write knew (INFORMATION_SCHEMA modification times). The callers'
// queries are scoped to one dataset or project, so the map is bounded by
// listEntryLimit or maxIndexedDatasetsPerProject.
func readStoredTimesTx(ctx context.Context, tx *sql.Tx, query string, args ...any) (map[string]objectTimes, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read stored object times: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out map[string]objectTimes
	for rows.Next() {
		var (
			name string
			t    objectTimes
		)
		if err := rows.Scan(&name, &t.created, &t.modified); err != nil {
			return nil, fmt.Errorf("scan stored object times: %w", err)
		}
		if out == nil {
			out = make(map[string]objectTimes)
		}
		out[name] = t
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate stored object times: %w", err)
	}

	return out, nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}

	return 0
}

// index_meta structured helpers (M4).

const maxMemIndexMetaEntries = 4096

type indexMetaKey struct {
	scopeKind    string
	billingLower string
	projectLower string
	datasetLower string
}

func (c *diskCache) usesMemoryIndexMeta(projLower string) bool {
	return projLower != "" && c.policy.ttlForProject(projLower) <= 0
}

func (c *diskCache) getMemIndexMeta(key indexMetaKey) (indexMetaRow, bool) {
	c.memIndexMetaMu.RLock()
	row, ok := c.memIndexMeta[key]
	c.memIndexMetaMu.RUnlock()

	return row, ok
}

func (c *diskCache) putMemIndexMeta(row indexMetaRow, now time.Time) {
	key := indexMetaKey{
		scopeKind:    row.ScopeKind,
		billingLower: row.BillingLower,
		projectLower: row.ProjectLower,
		datasetLower: row.DatasetLower,
	}

	c.memIndexMetaMu.Lock()
	if c.memIndexMeta == nil {
		c.memIndexMeta = make(map[indexMetaKey]indexMetaRow)
	}
	if prev, exists := c.memIndexMeta[key]; exists {
		row.NewestTableNS = max(prev.NewestTableNS, row.NewestTableNS)
	} else if len(c.memIndexMeta) >= maxMemIndexMetaEntries {
		evictMemIndexMetaLocked(c.memIndexMeta, now.UnixNano())
	}
	c.memIndexMeta[key] = row
	c.memIndexMetaMu.Unlock()
}

func evictMemIndexMetaLocked(m map[indexMetaKey]indexMetaRow, nowNS int64) {
	for k, v := range m {
		if v.ExpiresAt <= nowNS {
			delete(m, k)
		}
	}
	if len(m) < maxMemIndexMetaEntries {
		return
	}

	var (
		oldestKey indexMetaKey
		oldestNS  int64
		hasOldest bool
	)
	for k, v := range m {
		if !hasOldest || v.FetchedAt < oldestNS {
			oldestKey = k
			oldestNS = v.FetchedAt
			hasOldest = true
		}
	}
	if hasOldest {
		delete(m, oldestKey)
	}
}

func (c *diskCache) clearMemVPCBlocked() {
	c.memIndexMetaMu.Lock()
	for k := range c.memIndexMeta {
		if k.scopeKind == "vpc_blocked" {
			delete(c.memIndexMeta, k)
		}
	}
	c.memIndexMetaMu.Unlock()
}

func (c *diskCache) deleteMemIndexMeta(projLower string) {
	c.memIndexMetaMu.Lock()
	if projLower == "" {
		clear(c.memIndexMeta)
	} else {
		for k := range c.memIndexMeta {
			if k.projectLower == projLower {
				delete(c.memIndexMeta, k)
			}
		}
	}
	c.memIndexMetaMu.Unlock()
}

func (c *diskCache) getIndexMeta(scopeKind, billing, project, dataset string) (indexMetaRow, bool) {
	billingLower := strings.ToLower(strings.TrimSpace(billing))
	projLower := strings.ToLower(strings.TrimSpace(project))
	dsLower := strings.ToLower(strings.TrimSpace(dataset))

	if c.usesMemoryIndexMeta(projLower) {
		return c.getMemIndexMeta(indexMetaKey{
			scopeKind:    scopeKind,
			billingLower: billingLower,
			projectLower: projLower,
			datasetLower: dsLower,
		})
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return indexMetaRow{}, false
	}

	ctx := diskReadContext()
	var row indexMetaRow
	queryErr := db.QueryRowContext(
		ctx,
		`SELECT scope_kind, billing_lower, project_lower, dataset_lower,
		        etag, content_hash, newest_table_ns, unchanged_streak,
		        status, reason, fetched_at, expires_at
		   FROM index_meta
		  WHERE scope_kind = ?
		    AND billing_lower = ?
		    AND project_lower = ?
		    AND dataset_lower = ?`,
		scopeKind,
		billingLower,
		projLower,
		dsLower,
	).Scan(
		&row.ScopeKind,
		&row.BillingLower,
		&row.ProjectLower,
		&row.DatasetLower,
		&row.ETag,
		&row.ContentHash,
		&row.NewestTableNS,
		&row.UnchangedStreak,
		&row.Status,
		&row.Reason,
		&row.FetchedAt,
		&row.ExpiresAt,
	)
	release()

	if queryErr != nil {
		if !errors.Is(queryErr, sql.ErrNoRows) {
			c.resetIfCorrupt(db, queryErr)
		}

		return indexMetaRow{}, false
	}

	return row, true
}

func (c *diskCache) putIndexMeta(row indexMetaRow, now time.Time) {
	if row.ScopeKind == "" {
		return
	}

	billingLower := strings.ToLower(strings.TrimSpace(row.BillingLower))
	projLower := strings.ToLower(strings.TrimSpace(row.ProjectLower))
	dsLower := strings.ToLower(strings.TrimSpace(row.DatasetLower))
	row.BillingLower = billingLower
	row.ProjectLower = projLower
	row.DatasetLower = dsLower

	if row.FetchedAt <= 0 {
		row.FetchedAt = now.UnixNano()
	}

	if row.ExpiresAt <= 0 {
		row.ExpiresAt = now.Add(c.indexRetentionTTL()).UnixNano()
	}

	if c.usesMemoryIndexMeta(projLower) {
		c.putMemIndexMeta(row, now)

		return
	}

	if !c.canPersistProjects() {
		return
	}

	db, release, err := c.acquireDB(true)
	if err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	_, execErr := db.ExecContext(
		ctx,
		`INSERT INTO index_meta (
			scope_kind, billing_lower, project_lower, dataset_lower,
			etag, content_hash, newest_table_ns, unchanged_streak,
			status, reason, fetched_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(scope_kind, billing_lower, project_lower, dataset_lower) DO UPDATE SET
			etag             = excluded.etag,
			content_hash     = excluded.content_hash,
			newest_table_ns  = MAX(index_meta.newest_table_ns, excluded.newest_table_ns),
			unchanged_streak = excluded.unchanged_streak,
			status           = excluded.status,
			reason           = excluded.reason,
			fetched_at       = excluded.fetched_at,
			expires_at       = excluded.expires_at`,
		row.ScopeKind,
		billingLower,
		projLower,
		dsLower,
		row.ETag,
		row.ContentHash,
		row.NewestTableNS,
		row.UnchangedStreak,
		row.Status,
		row.Reason,
		row.FetchedAt,
		row.ExpiresAt,
	)
	if execErr == nil {
		c.maybePruneOnWrite(ctx, db, now)
	}
	cancel()
	release()

	if execErr != nil {
		c.resetIfCorrupt(db, execErr)

		return
	}

	if row.ScopeKind == "vpc_blocked" || row.Status == "forbidden" || row.Status == "vpc_blocked" {
		c.markCoverageDirty()
	}

	if billingLower == "" && projLower != "" {
		switch row.ScopeKind {
		case "dataset":
			if dsLower != "" {
				c.updateScheduleDatasetMeta(projLower, dsLower, row.NewestTableNS, row.UnchangedStreak, true)
			}
		case "project":
			c.updateScheduleProjectMeta(projLower, row.NewestTableNS, row.UnchangedStreak)
		}
	}
}

func (c *diskCache) isVPCBlocked(project string, now time.Time) bool {
	if project == "" {
		return false
	}

	row, ok := c.getIndexMeta("vpc_blocked", "", project, "")
	if !ok {
		return false
	}

	return row.ExpiresAt > now.UnixNano()
}

func (c *diskCache) markVPCBlocked(project, reason string, now time.Time) {
	if project == "" {
		return
	}

	c.putIndexMeta(indexMetaRow{
		ScopeKind:    "vpc_blocked",
		ProjectLower: strings.ToLower(strings.TrimSpace(project)),
		Status:       "vpc_blocked",
		Reason:       reason,
		FetchedAt:    now.UnixNano(),
		ExpiresAt:    now.Add(vpcBlockedTombstoneTTL).UnixNano(),
	}, now)
}

// clearVPCBlockedIfProjectWasBlocked implements the M1 VPN-reconnect self-heal:
// whenever any previously vpc_blocked project succeeds on a direct call or seed
// write, clear all vpc_blocked tombstones from index_meta immediately.
func (c *diskCache) clearVPCBlockedIfProjectWasBlocked(project string, now time.Time) {
	if !c.isVPCBlocked(project, now) {
		return
	}

	c.clearMemVPCBlocked()
	c.withExistingDB(func(ctx context.Context, db *sql.DB) {
		_, _ = db.ExecContext(ctx, `DELETE FROM index_meta WHERE scope_kind = 'vpc_blocked'`)
	})
	c.markCoverageDirty()
}

// cachedCoverageWithBlocked returns the in-memory cached IndexCoverage and
// active project-level block set, refreshing from SQLite only when dirty or
// older than coverageRefreshInterval so keystroke searches never run COUNT(*)
// per keystroke (M5).
func (c *diskCache) cachedCoverageWithBlocked(now time.Time) (IndexCoverage, map[string]struct{}) {
	c.coverageMu.Lock()
	if !c.coverageDirty && !c.coverageLoadedAt.IsZero() && now.Sub(c.coverageLoadedAt) < coverageRefreshInterval {
		cov := c.coverage
		blocked := c.blockedProjects
		c.coverageMu.Unlock()

		return cov, blocked
	}
	gen := c.coverageGen
	c.coverageMu.Unlock()

	cov, blocked, ok := c.queryCoverageFromDB(now)
	if !ok {
		c.coverageMu.Lock()
		cov = c.coverage
		blocked = c.blockedProjects
		c.coverageMu.Unlock()

		return cov, blocked
	}

	c.coverageMu.Lock()
	if c.coverageGen == gen {
		c.coverage = cov
		c.blockedProjects = blocked
		c.coverageLoadedAt = now
		c.coverageDirty = false
	}
	c.coverageMu.Unlock()

	return cov, blocked
}

func (c *diskCache) queryCoverageFromDB(now time.Time) (IndexCoverage, map[string]struct{}, bool) {
	db, release, err := c.acquireDB(false)
	if err != nil {
		return IndexCoverage{}, nil, false
	}
	defer release()

	ctx := diskReadContext()
	nowNS := now.UnixNano()

	var cov IndexCoverage
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_cache`).Scan(&cov.KnownProjects)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM dataset_list_cache`).Scan(&cov.IndexedProjects)

	blocked := queryBlockedProjectsFromDB(ctx, db, nowNS)
	cov.BlockedProjects = len(blocked)

	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM dataset_list_entry_cache`).Scan(&cov.KnownDatasets)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(entry_count), 0) FROM table_list_cache`).Scan(&cov.IndexedDatasets, &cov.IndexedTables)

	return cov, blocked, true
}

func queryBlockedProjectsFromDB(ctx context.Context, db *sql.DB, nowNS int64) map[string]struct{} {
	rows, err := db.QueryContext(
		ctx,
		`SELECT DISTINCT project_lower
		   FROM index_meta
		  WHERE (scope_kind = 'vpc_blocked'
		         OR (scope_kind = 'project' AND status IN ('forbidden', 'vpc_blocked')))
		    AND expires_at > ?`,
		nowNS,
	)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()

	blocked := make(map[string]struct{})
	for rows.Next() {
		var proj string
		if scanErr := rows.Scan(&proj); scanErr == nil && proj != "" {
			blocked[proj] = struct{}{}
		}
	}
	if rows.Err() != nil {
		return blocked
	}

	return blocked
}

// touchProjectsFetchedAt advances fetched_at on cached project_cache rows after
// a conditional projects.list request returns HTTP 304 Not Modified. It returns
// false when non-empty projects were expected but 0 rows exist (e.g., after
// tier-2 eviction), signaling the caller to issue an unconditional 200 fetch.
func (c *diskCache) touchProjectsFetchedAt(expectEmpty bool, now time.Time) bool {
	if !c.canPersistProjects() {
		return false
	}

	touched := false
	c.withExistingDB(func(ctx context.Context, db *sql.DB) {
		res, err := db.ExecContext(ctx, `UPDATE project_cache SET fetched_at = ?`, now.UnixNano())
		if err != nil {
			return
		}
		if expectEmpty {
			touched = true

			return
		}
		affected, affErr := res.RowsAffected()
		touched = affErr == nil && affected > 0
	})

	return touched
}

// touchDatasetListFetchedAt advances fetched_at on cached dataset list rows for
// project after a conditional datasets.list request returns HTTP 304 Not Modified.
// Serialized with bulkWriteMu to avoid racing with multi-chunk dataset writes,
// and returns false if the non-partial parent row was evicted.
func (c *diskCache) touchDatasetListFetchedAt(project string, now time.Time) bool {
	projLower := strings.ToLower(strings.TrimSpace(project))
	if projLower == "" || c.policy.ttlForProject(projLower) <= 0 {
		return false
	}

	c.bulkWriteMu.Lock()
	defer c.bulkWriteMu.Unlock()

	nowNS := now.UnixNano()
	touched := false
	c.withExistingDB(func(ctx context.Context, db *sql.DB) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return
		}
		res, err := tx.ExecContext(
			ctx,
			`UPDATE dataset_list_cache SET fetched_at = ? WHERE project_lower = ? AND is_partial = 0`,
			nowNS, projLower,
		)
		if err != nil {
			_ = tx.Rollback()

			return
		}
		affected, affErr := res.RowsAffected()
		if affErr != nil || affected == 0 {
			_ = tx.Rollback()

			return
		}
		if _, err = tx.ExecContext(ctx, `UPDATE dataset_list_entry_cache SET fetched_at = ? WHERE project_lower = ?`, nowNS, projLower); err != nil {
			_ = tx.Rollback()

			return
		}
		touched = tx.Commit() == nil
	})

	return touched
}

// touchTableListFetchedAt advances fetched_at on cached table list rows for
// (project, dataset) after a conditional tables.list request returns HTTP 304
// Not Modified. Serialized with bulkWriteMu to avoid racing with multi-chunk
// table writes, and returns false if the non-partial parent row was evicted.
func (c *diskCache) touchTableListFetchedAt(project, dataset string, now time.Time) bool {
	projLower := strings.ToLower(strings.TrimSpace(project))
	dsLower := strings.ToLower(strings.TrimSpace(dataset))
	if projLower == "" || dsLower == "" || isTempDataset(dsLower) || c.policy.ttlForProject(projLower) <= 0 {
		return false
	}

	c.bulkWriteMu.Lock()
	defer c.bulkWriteMu.Unlock()

	nowNS := now.UnixNano()
	touched := false
	c.withExistingDB(func(ctx context.Context, db *sql.DB) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return
		}
		res, err := tx.ExecContext(
			ctx,
			`UPDATE table_list_cache SET fetched_at = ? WHERE project_lower = ? AND dataset_lower = ? AND is_partial = 0`,
			nowNS, projLower, dsLower,
		)
		if err != nil {
			_ = tx.Rollback()

			return
		}
		affected, affErr := res.RowsAffected()
		if affErr != nil || affected == 0 {
			_ = tx.Rollback()

			return
		}
		if _, err = tx.ExecContext(
			ctx,
			`UPDATE table_list_entry_cache SET fetched_at = ? WHERE project_lower = ? AND dataset_lower = ?`,
			nowNS, projLower, dsLower,
		); err != nil {
			_ = tx.Rollback()

			return
		}
		touched = tx.Commit() == nil
	})

	return touched
}
