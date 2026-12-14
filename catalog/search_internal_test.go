package catalog

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestDiskCacheBackfillsLegacyTableListCache(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	dbPath := filepath.Join(cacheDir, DiskCacheFilename)
	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)

	// Create a legacy v0 cache.db that has table_list_cache blobs but no
	// table_list_entry_cache table yet.
	rawDB, err := sql.Open(sqliteDriverName, sqliteCacheDSN(dbPath))
	require.NoError(t, err)

	_, err = rawDB.ExecContext(t.Context(), `
		CREATE TABLE table_cache (
			project_lower TEXT NOT NULL,
			dataset_lower TEXT NOT NULL,
			table_lower   TEXT NOT NULL,
			project       TEXT NOT NULL,
			dataset       TEXT NOT NULL,
			table_name    TEXT NOT NULL,
			table_type    TEXT NOT NULL DEFAULT '',
			friendly_name TEXT NOT NULL DEFAULT '',
			payload       BLOB NOT NULL,
			fetched_at    INTEGER NOT NULL,
			PRIMARY KEY (project_lower, dataset_lower, table_lower)
		);
		CREATE TABLE dataset_list_cache (
			project_lower TEXT PRIMARY KEY,
			project       TEXT NOT NULL,
			payload       BLOB NOT NULL,
			fetched_at    INTEGER NOT NULL
		);
		CREATE TABLE table_list_cache (
			project_lower TEXT NOT NULL,
			dataset_lower TEXT NOT NULL,
			project       TEXT NOT NULL,
			dataset       TEXT NOT NULL,
			payload       BLOB NOT NULL,
			fetched_at    INTEGER NOT NULL,
			PRIMARY KEY (project_lower, dataset_lower)
		);
	`)
	require.NoError(t, err)

	tables := []TableSummary{
		{Ref: TableRef{Project: "legacy-proj", Dataset: "legacy_ds", Table: "name_legacy"}, Type: TableTypeTable},
		{Ref: TableRef{Project: "legacy-proj", Dataset: "legacy_ds", Table: "name_legacy_two"}, Type: TableTypeView},
	}
	rawJSON, err := json.Marshal(tables)
	require.NoError(t, err)
	blob, err := compressPayload(rawJSON)
	require.NoError(t, err)

	_, err = rawDB.ExecContext(
		t.Context(),
		`INSERT INTO table_list_cache (project_lower, dataset_lower, project, dataset, payload, fetched_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		"legacy-proj", "legacy_ds", "legacy-proj", "legacy_ds", blob, now.UnixNano(),
	)
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	// Opening a Store on this cacheDir must backfill table_list_entry_cache
	// and bump PRAGMA user_version to 1.
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = cacheDir
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	got := store.SearchCachedTables("name_legacy", 10)
	require.Len(t, got, 2)
	assert.Equal(t, "legacy-proj.legacy_ds.name_legacy", got[0].Ref.FullName())
	assert.Equal(t, "legacy-proj.legacy_ds.name_legacy_two", got[1].Ref.FullName())

	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	defer release()

	var userVersion int
	require.NoError(t, db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&userVersion))
	assert.Equal(t, catalogIndexSchemaVersion, userVersion)
}

func TestSearchCachedTablesBoundsAndPruningSync(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)

	t.Run("search result limit is capped at maxSearchCachedTablesLimit", func(t *testing.T) {
		t.Parallel()

		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = ""
		store, err := NewStore(opts, WithClock(func() time.Time { return now }))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		total := maxSearchCachedTablesLimit + 25
		tables := make([]TableSummary, total)
		for i := range total {
			tables[i] = TableSummary{
				Ref:  TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("item_%04d", i)},
				Type: TableTypeTable,
			}
		}
		store.PutTableList("p", "d", tables)

		// Control: at the bound returns all maxSearchCachedTablesLimit items.
		atBound := store.SearchCachedTables("item_", maxSearchCachedTablesLimit)
		assert.Len(t, atBound, maxSearchCachedTablesLimit)

		// Over the bound is capped at maxSearchCachedTablesLimit.
		overBound := store.SearchCachedTables("item_", maxSearchCachedTablesLimit+50)
		assert.Len(t, overBound, maxSearchCachedTablesLimit)
	})

	t.Run("disk index per-dataset cap omits extra tables while keeping control under bound", func(t *testing.T) {
		t.Parallel()

		cacheDir := t.TempDir()
		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = cacheDir
		opts.CacheTTLSeconds = 3600

		store, err := NewStore(opts, WithClock(func() time.Time { return now }))
		require.NoError(t, err)
		store.disk.maxIndexedTables = 3

		// Control: dataset at the bound (3 tables) indexes all 3.
		store.PutTableList("p", "ds_control", []TableSummary{
			{Ref: TableRef{Project: "p", Dataset: "ds_control", Table: "ctrl_1"}, Type: TableTypeTable},
			{Ref: TableRef{Project: "p", Dataset: "ds_control", Table: "ctrl_2"}, Type: TableTypeTable},
			{Ref: TableRef{Project: "p", Dataset: "ds_control", Table: "ctrl_3"}, Type: TableTypeTable},
		})

		// Over the bound: dataset with 5 tables indexes only the first 3 on disk.
		store.PutTableList("p", "ds_over", []TableSummary{
			{Ref: TableRef{Project: "p", Dataset: "ds_over", Table: "over_1"}, Type: TableTypeTable},
			{Ref: TableRef{Project: "p", Dataset: "ds_over", Table: "over_2"}, Type: TableTypeTable},
			{Ref: TableRef{Project: "p", Dataset: "ds_over", Table: "over_3"}, Type: TableTypeTable},
			{Ref: TableRef{Project: "p", Dataset: "ds_over", Table: "over_4"}, Type: TableTypeTable},
			{Ref: TableRef{Project: "p", Dataset: "ds_over", Table: "over_5"}, Type: TableTypeTable},
		})
		require.NoError(t, store.Close())

		// Re-open with cold memory so SearchCachedTables reads from disk only.
		cold, err := NewStore(opts, WithClock(func() time.Time { return now }))
		require.NoError(t, err)
		t.Cleanup(func() { _ = cold.Close() })

		assert.Len(t, cold.SearchCachedTables("ctrl_", 10), 3, "control at bound keeps every table")
		assert.Len(t, cold.SearchCachedTables("over_", 10), 3, "dataset over cap indexes only maxIndexedTables rows")
	})

	t.Run("evicting table_list_cache rows cascades to table_list_entry_cache", func(t *testing.T) {
		t.Parallel()

		cur := now
		cacheDir := t.TempDir()
		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = cacheDir
		opts.CacheTTLSeconds = 3600

		store, err := NewStore(opts, WithClock(func() time.Time { return cur }))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		store.disk.maxLists = 1
		store.PutTableList("p1", "ds_old", []TableSummary{
			{Ref: TableRef{Project: "p1", Dataset: "ds_old", Table: "shared_name_old"}, Type: TableTypeTable},
		})
		cur = cur.Add(time.Minute)
		store.PutTableList("p2", "ds_new", []TableSummary{
			{Ref: TableRef{Project: "p2", Dataset: "ds_new", Table: "shared_name_new"}, Type: TableTypeTable},
		})

		store.PruneExpired()

		db, release, err := store.disk.acquireDB(false)
		require.NoError(t, err)
		defer release()

		var count int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM table_list_entry_cache WHERE dataset_lower = 'ds_old'`).Scan(&count))
		assert.Equal(t, 0, count, "evicted dataset must leave no orphan rows in table_list_entry_cache")

		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM table_list_entry_cache WHERE dataset_lower = 'ds_new'`).Scan(&count))
		assert.Equal(t, 1, count, "retained dataset must stay indexed")
	})
}

// TestDiskCacheSearchSpawnsNoGoroutines runs serially: it counts goroutines
// created process-wide, so parallel tests would add noise.
func TestDiskCacheSearchSpawnsNoGoroutines(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	s := newDiskOnlyStore(t, t.TempDir(), func() time.Time { return now })
	seedDiskTable(t, s, "orders_2030", now)
	s.disk.putTableList("proj2", "ds2", []TableSummary{
		{Ref: TableRef{Project: "proj2", Dataset: "ds2", Table: "orders_archive"}, Type: TableTypeTable},
	}, now)

	got := s.disk.searchTables("ord", 20, true, now, 0)
	require.Len(t, got, 2)

	prevGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prevGC)

	before := goroutinesCreated(t)
	for range 100 {
		got = s.disk.searchTables("ord", 20, true, now, 0)
		require.Len(t, got, 2)
	}
	created := goroutinesCreated(t) - before

	assert.Less(t, created, uint64(10), "disk search queries must use non-cancellable diskReadContext")
}

func TestSchemaV1ToV2MigrationBackfillsDatasetsAndShardBase(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	dbPath := filepath.Join(cacheDir, DiskCacheFilename)
	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)

	rawDB, err := sql.Open(sqliteDriverName, sqliteCacheDSN(dbPath))
	require.NoError(t, err)

	_, err = rawDB.ExecContext(t.Context(), `
		CREATE TABLE table_cache (
			project_lower TEXT NOT NULL, dataset_lower TEXT NOT NULL, table_lower TEXT NOT NULL,
			project TEXT NOT NULL, dataset TEXT NOT NULL, table_name TEXT NOT NULL,
			table_type TEXT NOT NULL DEFAULT '', friendly_name TEXT NOT NULL DEFAULT '',
			payload BLOB NOT NULL, fetched_at INTEGER NOT NULL,
			PRIMARY KEY (project_lower, dataset_lower, table_lower)
		);
		CREATE TABLE dataset_list_cache (
			project_lower TEXT PRIMARY KEY, project TEXT NOT NULL, payload BLOB NOT NULL, fetched_at INTEGER NOT NULL
		);
		CREATE TABLE table_list_cache (
			project_lower TEXT NOT NULL, dataset_lower TEXT NOT NULL,
			project TEXT NOT NULL, dataset TEXT NOT NULL, payload BLOB NOT NULL, fetched_at INTEGER NOT NULL,
			PRIMARY KEY (project_lower, dataset_lower)
		);
		CREATE TABLE table_list_entry_cache (
			project_lower TEXT NOT NULL, dataset_lower TEXT NOT NULL, table_lower TEXT NOT NULL,
			project TEXT NOT NULL, dataset TEXT NOT NULL, table_name TEXT NOT NULL,
			table_type TEXT NOT NULL DEFAULT '', friendly_name TEXT NOT NULL DEFAULT '',
			fetched_at INTEGER NOT NULL,
			PRIMARY KEY (project_lower, dataset_lower, table_lower)
		);
		PRAGMA user_version = 1;
	`)
	require.NoError(t, err)

	dsBlob, err := compressPayload([]byte(`["analytics","sales","_temp_ignore"]`))
	require.NoError(t, err)
	_, err = rawDB.ExecContext(
		t.Context(),
		`INSERT INTO dataset_list_cache (project_lower, project, payload, fetched_at) VALUES (?, ?, ?, ?)`,
		"corp-prod", "corp-prod", dsBlob, now.UnixNano(),
	)
	require.NoError(t, err)

	_, err = rawDB.ExecContext(
		t.Context(),
		`INSERT INTO table_list_entry_cache (
			project_lower, dataset_lower, table_lower,
			project, dataset, table_name, table_type, friendly_name, fetched_at
		) VALUES
			('corp-prod', 'analytics', 'events_20261204', 'corp-prod', 'analytics', 'events_20261204', 'TABLE', '', ?),
			('corp-prod', 'analytics', 'events_20261205', 'corp-prod', 'analytics', 'events_20261205', 'TABLE', '', ?),
			('corp-prod', 'analytics', 'events_view_20261205', 'corp-prod', 'analytics', 'events_view_20261205', 'VIEW', '', ?)`,
		now.UnixNano(), now.UnixNano(), now.UnixNano(),
	)
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = cacheDir
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Trigger migration via SWR search.
	upd := store.SearchCached(SearchRequest{Query: "events"})
	require.NotEmpty(t, upd.Hits)

	var foundGroup bool
	for _, h := range upd.Hits {
		if h.Kind == SearchKindShardGroup && h.Name == "events_" {
			foundGroup = true
			assert.Equal(t, 2, h.ShardCount)
			assert.Equal(t, "events_20261205", h.NewestShard)
		}
		if h.Name == "events_view_20261205" {
			assert.Equal(t, SearchKindTable, h.Kind, "VIEW with YYYYMMDD suffix must not collapse as shard group")
		}
	}
	assert.True(t, foundGroup, "v1 -> v2 migration must backfill shard_base_lower for existing TABLE rows")

	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	defer release()

	var userVersion int
	require.NoError(t, db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&userVersion))
	assert.Equal(t, catalogIndexSchemaVersion, userVersion)

	var dsCount int
	var loc string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM dataset_list_entry_cache WHERE project_lower = 'corp-prod'`).Scan(&dsCount))
	assert.Equal(t, 2, dsCount, "v1 -> v2 migration must backfill non-temp datasets into dataset_list_entry_cache")
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT location FROM dataset_list_entry_cache WHERE project_lower = 'corp-prod' AND dataset_lower = 'analytics'`).Scan(&loc))
	assert.Empty(t, loc, "backfilled dataset rows leave location empty so regional IS triggers one datasets.list refresh")
}

func TestPartialAndEmptyParentRowsSurviveOrphanCascade(t *testing.T) {
	t.Parallel()

	cur := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	dc := newDiskCache(opts.CacheDir, buildCacheTTLPolicy(opts), nil, func() time.Time { return cur })
	dc.maxLists = 2
	t.Cleanup(func() { _ = dc.Close() })

	// T0: oldest normal dataset (will be evicted when maxLists = 2 is exceeded).
	dc.putTableListWithFlags("p1", "ds_evicted", []TableSummary{
		{Ref: TableRef{Project: "p1", Dataset: "ds_evicted", Table: "old_tbl"}, Type: TableTypeTable},
	}, false, cur)

	// T1: partial dataset (must write parent table_list_cache row with is_partial = 1, payload = '[]').
	cur = cur.Add(time.Minute)
	dc.putTableListWithFlags("p2", "ds_partial", []TableSummary{
		{Ref: TableRef{Project: "p2", Dataset: "ds_partial", Table: "partial_tbl"}, Type: TableTypeTable},
	}, true, cur)

	// T2: empty dataset (must write parent table_list_cache row with is_empty = 1, payload = '[]').
	cur = cur.Add(time.Minute)
	dc.putTableListWithFlags("p3", "ds_empty", nil, false, cur)

	// Enforce caps: ds_evicted (T0) is evicted; ds_partial (T1) and ds_empty (T2) must survive!
	dc.pruneNow(cur)

	// getTableList skips is_partial = 1 rows and returns []TableSummary{}, true on fresh is_empty = 1 rows.
	_, _, partialOK := dc.getTableList("p2", "ds_partial", cur)
	assert.False(t, partialOK, "getTableList must skip is_partial = 1 datasets")

	emptyTables, _, emptyOK := dc.getTableList("p3", "ds_empty", cur)
	assert.True(t, emptyOK, "getTableList must return ok=true on fresh is_empty = 1 datasets")
	assert.Empty(t, emptyTables)

	db, release, err := dc.acquireDB(false)
	require.NoError(t, err)
	defer release()

	var partialEntries, evictedEntries int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM table_list_entry_cache WHERE dataset_lower = 'ds_partial'`).Scan(&partialEntries))
	assert.Equal(t, 1, partialEntries, "partial dataset entries must survive unrelated enforceRowCap orphan cascade (M3)")

	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM table_list_entry_cache WHERE dataset_lower = 'ds_evicted'`).Scan(&evictedEntries))
	assert.Equal(t, 0, evictedEntries, "evicted oldest dataset must cascade delete its entries")
}

func TestZeroTTLOptOutDisablesDiskIndexPersistence(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = cacheDir
	opts.CacheTTLSeconds = 0 // Disk caching disabled.

	store, err := NewStore(opts, WithIndexConfig(IndexConfig{RetentionTTL: 30 * 24 * time.Hour}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutProjects([]ProjectSummary{{ID: "proj-optout", FriendlyName: "Opt Out"}})
	store.PutDatasetList("proj-optout", []DatasetSummary{{Ref: DatasetRef{Project: "proj-optout", Dataset: "ds1"}}})
	store.PutTableList("proj-optout", "ds1", []TableSummary{{Ref: TableRef{Project: "proj-optout", Dataset: "ds1", Table: "t1"}}})

	_, statErr := os.Stat(filepath.Join(cacheDir, DiskCacheFilename))
	assert.ErrorIs(t, statErr, os.ErrNotExist, "CacheTTLSeconds <= 0 must not persist index rows or create cache.db")
}

func TestTieredByteCapEvictsTableBlobsBeforeSearchIndex(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheTTLSeconds = 3600

	dc := newDiskCache(t.TempDir(), buildCacheTTLPolicy(opts), nil, clock.Now)
	dc.maxBytes = 312 * 1024 // schemas v8 and v9 add eight empty tables and indexes (32 KiB) to the baseline
	dc.pruneWriteInterval = 1
	t.Cleanup(func() { _ = dc.Close() })

	// Seed search index rows at T0 (older than all table_cache blobs!).
	dc.putProjects([]ProjectSummary{{ID: "idx-proj", FriendlyName: "Index Project"}}, clock.Now())
	dc.putDatasetListSummaries("idx-proj", []DatasetSummary{
		{Ref: DatasetRef{Project: "idx-proj", Dataset: "idx_ds"}, Location: "US", Type: "DEFAULT"},
	}, false, clock.Now())
	dc.putTableList("idx-proj", "idx_ds", []TableSummary{
		{Ref: TableRef{Project: "idx-proj", Dataset: "idx_ds", Table: "preserved_search_tbl"}, Type: TableTypeTable},
	}, clock.Now())

	// Populate heavy table_cache blobs at T1..T90 to push cache.db over maxBytes.
	for i := range 90 {
		clock.Advance(time.Second)
		cols := make([]ColumnMeta, 120)
		for j := range cols {
			cols[j] = ColumnMeta{
				Name:        fmt.Sprintf("col_%d_%d", i, j),
				Type:        "STRING",
				Description: fmt.Sprintf("blob_%d_%d_%s", i, j, strconv.FormatInt(int64(i*997+j*131+j*j), 36)),
			}
		}
		dc.putTable(&TableMeta{
			Ref:    TableRef{Project: "blob-proj", Dataset: "blob_ds", Table: fmt.Sprintf("heavy_%03d", i)},
			Type:   TableTypeTable,
			Schema: cols,
		}, clock.Now())
	}

	// Old heavy table_cache blob must be evicted, while older search index rows stay intact!
	_, _, oldBlobOK := dc.getTable(TableRef{Project: "blob-proj", Dataset: "blob_ds", Table: "heavy_000"}, clock.Now())
	assert.False(t, oldBlobOK, "oldest heavy table_cache blob must be evicted under byte cap")

	tables, _, listOK := dc.getTableList("idx-proj", "idx_ds", clock.Now())
	require.True(t, listOK, "search index table_list_cache must survive while table_cache absorbs byte-cap eviction")
	require.Len(t, tables, 1)
	assert.Equal(t, "preserved_search_tbl", tables[0].Ref.Table)
}

func TestSearchQueryPlansUseExpectedIndexes(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTableList("p1", "sales", []TableSummary{
		{Ref: TableRef{Project: "p1", Dataset: "sales", Table: "events_20261204"}, Type: TableTypeTable},
		{Ref: TableRef{Project: "p1", Dataset: "sales", Table: "events_20261205"}, Type: TableTypeTable},
		{Ref: TableRef{Project: "p1", Dataset: "sales", Table: "orders_daily"}, Type: TableTypeTable},
	})

	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	defer release()

	explain := func(query string, args ...any) string {
		rows, qErr := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
		require.NoError(t, qErr)
		defer func() { _ = rows.Close() }()

		var b strings.Builder
		for rows.Next() {
			var id, parent, notused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
			b.WriteString(detail)
			b.WriteByte('\n')
		}
		require.NoError(t, rows.Err())

		return b.String()
	}

	cutoff := now.Add(-30 * 24 * time.Hour).UnixNano()

	// 1. 2-segment ds.tbl lookup (both flat and collapsed) uses idx_table_list_entry_ds_table.
	plan2Seg := explain(
		`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		   FROM table_list_entry_cache
		  WHERE dataset_lower = ?
		    AND table_lower >= ? AND table_lower < ?
		    AND +fetched_at >= ?
		  ORDER BY table_lower ASC
		  LIMIT ?`,
		"sales", "ord", "ore", cutoff, 256,
	)
	assert.Contains(t, plan2Seg, "idx_table_list_entry_ds_table", "2-segment flat ds.tbl query must use idx_table_list_entry_ds_table: %s", plan2Seg)

	plan2SegCollapsed := explain(
		`SELECT project, dataset, shard_base_lower, MAX(table_name), MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
		   FROM table_list_entry_cache
		  WHERE dataset_lower = ?
		    AND table_lower >= ? AND table_lower < ?
		    AND (shard_base_lower = '' OR (shard_base_lower >= ? AND shard_base_lower < ?))
		    AND +fetched_at >= ?
		  GROUP BY project_lower, dataset_lower, shard_base_lower,
		           CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
		  LIMIT ?`,
		"sales", "ord", "ore", "ord", "ore", cutoff, 256,
	)
	assert.Contains(t, plan2SegCollapsed, "idx_table_list_entry_ds_table", "2-segment collapsed ds.tbl query must use idx_table_list_entry_ds_table: %s", plan2SegCollapsed)

	// 2. 1-segment shard prefix lookup uses partial idx_table_list_entry_shard without TEMP B-TREE for GROUP BY.
	planShard := explain(
		`SELECT project, dataset, shard_base_lower, MAX(table_name), MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
		   FROM table_list_entry_cache
		  WHERE shard_base_lower != ''
		    AND shard_base_lower >= ? AND shard_base_lower < ?
		    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		  GROUP BY shard_base_lower, project_lower, dataset_lower
		 HAVING MAX(fetched_at) >= ?
		  LIMIT ?`,
		"ev", "ew", cutoff, 256,
	)
	assert.Contains(t, planShard, "idx_table_list_entry_shard", "shard prefix query must use partial idx_table_list_entry_shard: %s", planShard)
	assert.NotContains(t, planShard, "TEMP B-TREE", "shard prefix GROUP BY must follow index order without TEMP B-TREE: %s", planShard)

	// 3. 1-segment collapsed plain prefix (P0-1) uses idx_table_list_entry_table with NO idx_table_list_entry_shard and NO TEMP B-TREE.
	planPlain := explain(
		`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		   FROM table_list_entry_cache
		  WHERE table_lower >= ? AND table_lower < ?
		    AND +shard_base_lower = ''
		    AND +fetched_at >= ?
		    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		  ORDER BY table_lower ASC
		  LIMIT ?`,
		"ord", "ore", cutoff, 256,
	)
	assert.Contains(t, planPlain, "idx_table_list_entry_table", "1-segment collapsed plain prefix must use idx_table_list_entry_table: %s", planPlain)
	assert.NotContains(t, planPlain, "idx_table_list_entry_shard", "1-segment collapsed plain prefix must never invert onto idx_table_list_entry_shard: %s", planPlain)
	assert.NotContains(t, planPlain, "TEMP B-TREE", "1-segment collapsed plain prefix must not build a TEMP B-TREE: %s", planPlain)

	// 4. 10-project +project_lower IN (...) filter preserves shard & table index order with NO TEMP B-TREE (P0-1).
	planShardIN := explain(
		`SELECT project, dataset, shard_base_lower, MAX(table_name), MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
		   FROM table_list_entry_cache
		  WHERE shard_base_lower != ''
		    AND shard_base_lower >= ? AND shard_base_lower < ?
		    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		    AND +project_lower IN (?,?,?,?,?,?,?,?,?,?)
		  GROUP BY shard_base_lower, project_lower, dataset_lower
		 HAVING MAX(fetched_at) >= ?
		  LIMIT ?`,
		"ev", "ew", "p0", "p1", "p2", "p3", "p4", "p5", "p6", "p7", "p8", "p9", cutoff, 256,
	)
	assert.Contains(t, planShardIN, "idx_table_list_entry_shard", "10-project shard prefix must stay on idx_table_list_entry_shard: %s", planShardIN)
	assert.NotContains(t, planShardIN, "TEMP B-TREE", "10-project shard prefix must not build a TEMP B-TREE: %s", planShardIN)

	planPlainIN := explain(
		`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		   FROM table_list_entry_cache
		  WHERE table_lower >= ? AND table_lower < ?
		    AND +shard_base_lower = ''
		    AND +fetched_at >= ?
		    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		    AND +project_lower IN (?,?,?,?,?,?,?,?,?,?)
		  ORDER BY table_lower ASC
		  LIMIT ?`,
		"ord", "ore", cutoff, "p0", "p1", "p2", "p3", "p4", "p5", "p6", "p7", "p8", "p9", 256,
	)
	assert.Contains(t, planPlainIN, "idx_table_list_entry_table", "10-project plain prefix must stay on idx_table_list_entry_table: %s", planPlainIN)
	assert.NotContains(t, planPlainIN, "TEMP B-TREE", "10-project plain prefix must not build a TEMP B-TREE: %s", planPlainIN)

	// 5. 1-segment substring lookup avoids idx_table_list_entry_shard, idx_table_list_entry_fetched, and TEMP B-TREE sort.
	planSub := explain(
		`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		   FROM table_list_entry_cache
		  WHERE +shard_base_lower = ''
		    AND instr(table_lower, ?) > 1
		    AND +fetched_at >= ?
		    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		  LIMIT ?`,
		"daily", cutoff, 256,
	)
	assert.NotContains(t, planSub, "idx_table_list_entry_shard", "substring scan must not invert onto idx_table_list_entry_shard: %s", planSub)
	assert.NotContains(t, planSub, "idx_table_list_entry_fetched", "substring scan must not pick idx_table_list_entry_fetched: %s", planSub)
	assert.NotContains(t, planSub, "TEMP B-TREE", "substring scan must not build a TEMP B-TREE: %s", planSub)

	// 6. Fuzzy queries across project_cache, dataset_list_entry_cache, table_list_entry_cache,
	// table_cache, and object_list_cache avoid idx_*_fetched inversions and TEMP B-TREE sorts.
	policy := cacheTTLPolicy{
		baseTTL:     3600 * time.Second,
		projectTTLs: map[string]time.Duration{"p1": 72 * time.Hour},
	}
	retClause, retArgs := policy.projectRetentionPredicate("", now, 30*24*time.Hour, cutoff)

	planFuzzyProj := explain(
		`SELECT project, friendly_name, fetched_at
		   FROM project_cache
		  WHERE project_lower LIKE ? ESCAPE '\' AND `+retClause+`
		  ORDER BY project_lower
		  LIMIT ?`,
		appendSQLArgs([]any{"%p%1%"}, retArgs, maxDiskSearchRows+1)...,
	)
	assert.NotContains(t, planFuzzyProj, "idx_project_cache_fetched", planFuzzyProj)
	assert.NotContains(t, planFuzzyProj, "TEMP B-TREE", planFuzzyProj)

	planFuzzyDS := explain(
		`SELECT project, dataset, friendly_name, location, fetched_at
		   FROM dataset_list_entry_cache
		  WHERE dataset_lower LIKE ? ESCAPE '\'
		    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		    AND `+retClause+`
		  ORDER BY dataset_lower
		  LIMIT ?`,
		appendSQLArgs([]any{"%s%a%"}, retArgs, maxDiskSearchRows+1)...,
	)
	assert.NotContains(t, planFuzzyDS, "idx_dataset_list_entry_fetched", planFuzzyDS)
	assert.NotContains(t, planFuzzyDS, "TEMP B-TREE", planFuzzyDS)

	for _, tc := range []struct {
		tbl, idx string
	}{
		{"table_list_entry_cache", "idx_table_list_entry_shard"},
		{"table_cache", "idx_table_cache_shard"},
	} {
		planFuzzyShard := explain(
			`SELECT project, dataset, shard_base_lower,
			        SUBSTR(MAX(SUBSTR(table_name, -8) || table_name), 9),
			        MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
			   FROM `+tc.tbl+`
			  WHERE shard_base_lower != ''
			    AND shard_base_lower LIKE ? ESCAPE '\'
			    AND `+retClause+`
			    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
			  GROUP BY shard_base_lower, project_lower, dataset_lower
			  ORDER BY shard_base_lower, project_lower, dataset_lower
			  LIMIT ?`,
			appendSQLArgs([]any{"%e%v%"}, retArgs, maxDiskSearchRows+1)...,
		)
		assert.Contains(t, planFuzzyShard, tc.idx, planFuzzyShard)
		assert.NotContains(t, planFuzzyShard, "TEMP B-TREE", planFuzzyShard)

		planFuzzyPlain := explain(
			`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			   FROM `+tc.tbl+`
			  WHERE table_lower LIKE ? ESCAPE '\'
			    AND `+retClause+`
			    AND +shard_base_lower = ''
			    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
			  ORDER BY project_lower, dataset_lower, table_lower
			  LIMIT ?`,
			appendSQLArgs([]any{"%o%r%"}, retArgs, maxDiskSearchRows+1)...,
		)
		assert.NotContains(t, planFuzzyPlain, "_fetched", planFuzzyPlain)
		assert.NotContains(t, planFuzzyPlain, "TEMP B-TREE", planFuzzyPlain)
	}

	retObjClause, retObjArgs := policy.projectRetentionPredicate("p.", now, 30*24*time.Hour, cutoff)
	planObjList := explain(
		`SELECT p.project, p.dataset, e.name, e.object_type, p.fetched_at
		   FROM routine_list_entry_cache e
		   CROSS JOIN object_list_cache p ON p.id = e.list_id
		  WHERE p.kind = ? AND p.dataset_lower NOT LIKE '\_%' ESCAPE '\' AND `+retObjClause+`
		    AND e.name_lower >= ? AND e.name_lower < ?
		  ORDER BY e.name_lower, p.project_lower, p.dataset_lower
		  LIMIT ?`,
		appendSQLArgs(appendSQLArgs([]any{SearchKindRoutine}, retObjArgs), nil, "fn", "fo", 64)...,
	)
	assert.Contains(t, planObjList, "idx_routine_list_name", planObjList)
	assert.NotContains(t, planObjList, "idx_object_list_fetched", planObjList)
}

func TestSchemaV2ToV3MigrationPartialShardIndexAndEntryCount(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	dbPath := filepath.Join(cacheDir, DiskCacheFilename)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Build a realistic schema v2 cache.db with the old full shard index,
	// idx_table_list_entry_fetched, and no table_list_cache.entry_count column.
	rawDB, err := sql.Open(sqliteDriverName, sqliteCacheDSN(dbPath))
	require.NoError(t, err)
	_, err = rawDB.ExecContext(t.Context(), `
		CREATE TABLE table_list_cache (
			project_lower TEXT NOT NULL,
			dataset_lower TEXT NOT NULL,
			project       TEXT NOT NULL,
			dataset       TEXT NOT NULL,
			payload       BLOB NOT NULL,
			fetched_at    INTEGER NOT NULL,
			is_empty      INTEGER NOT NULL DEFAULT 0,
			is_partial    INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (project_lower, dataset_lower)
		);
		CREATE TABLE table_list_entry_cache (
			project_lower    TEXT NOT NULL,
			dataset_lower    TEXT NOT NULL,
			table_lower      TEXT NOT NULL,
			project          TEXT NOT NULL,
			dataset          TEXT NOT NULL,
			table_name       TEXT NOT NULL,
			table_type       TEXT NOT NULL DEFAULT '',
			friendly_name    TEXT NOT NULL DEFAULT '',
			shard_base_lower TEXT NOT NULL DEFAULT '',
			fetched_at       INTEGER NOT NULL,
			PRIMARY KEY (project_lower, dataset_lower, table_lower)
		);
		CREATE INDEX idx_table_list_entry_table ON table_list_entry_cache (table_lower);
		CREATE INDEX idx_table_list_entry_ds_table ON table_list_entry_cache (dataset_lower, table_lower);
		CREATE INDEX idx_table_list_entry_fetched ON table_list_entry_cache (fetched_at);
		CREATE INDEX idx_table_list_entry_shard ON table_list_entry_cache (shard_base_lower, project_lower, dataset_lower);
		PRAGMA user_version = 2;
	`)
	require.NoError(t, err)

	_, err = rawDB.ExecContext(
		t.Context(),
		`INSERT INTO table_list_cache (project_lower, dataset_lower, project, dataset, payload, fetched_at, is_empty, is_partial)
		 VALUES ('p1', 'ds1', 'p1', 'ds1', X'00', ?, 0, 0)`,
		now.UnixNano(),
	)
	require.NoError(t, err)
	for _, tbl := range []struct{ name, shard string }{
		{"orders", ""},
		{"events_20260601", "events_"},
		{"events_20260602", "events_"},
	} {
		_, err = rawDB.ExecContext(
			t.Context(),
			`INSERT INTO table_list_entry_cache (project_lower, dataset_lower, table_lower, project, dataset, table_name, table_type, friendly_name, shard_base_lower, fetched_at)
			 VALUES ('p1', 'ds1', ?, 'p1', 'ds1', ?, 'TABLE', '', ?, ?)`,
			tbl.name, tbl.name, tbl.shard, now.UnixNano(),
		)
		require.NoError(t, err)
	}
	require.NoError(t, rawDB.Close())

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = cacheDir
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Opening the store must migrate user_version 2 -> 3 cleanly.
	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)

	var userVersion int
	require.NoError(t, db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&userVersion))
	assert.Equal(t, catalogIndexSchemaVersion, userVersion)

	// idx_table_list_entry_shard must now be a partial index (WHERE shard_base_lower != '').
	var shardIdxSQL string
	require.NoError(t, db.QueryRowContext(
		t.Context(),
		`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'idx_table_list_entry_shard'`,
	).Scan(&shardIdxSQL))
	assert.Contains(t, shardIdxSQL, "WHERE shard_base_lower != ''")

	// idx_table_list_entry_fetched must have been dropped (P2-5).
	var fetchedIdxCnt int
	require.NoError(t, db.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_table_list_entry_fetched'`,
	).Scan(&fetchedIdxCnt))
	assert.Equal(t, 0, fetchedIdxCnt)

	// entry_count must be backfilled to 3 and reflected in IndexCoverage.
	var entryCount int
	require.NoError(t, db.QueryRowContext(
		t.Context(),
		`SELECT entry_count FROM table_list_cache WHERE project_lower = 'p1' AND dataset_lower = 'ds1'`,
	).Scan(&entryCount))
	assert.Equal(t, 3, entryCount)

	// deleteTable must decrement entry_count cleanly.
	release()
	store.disk.deleteTable(TableRef{Project: "p1", Dataset: "ds1", Table: "orders"})
	db2, release2, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	defer release2()
	require.NoError(t, db2.QueryRowContext(
		t.Context(),
		`SELECT entry_count FROM table_list_cache WHERE project_lower = 'p1' AND dataset_lower = 'ds1'`,
	).Scan(&entryCount))
	assert.Equal(t, 2, entryCount)
}

func TestDiskIndexDatasetAndProjectBoundsControlVsOverBound(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)

	t.Run("maxIndexedDatasetsPerProject caps indexed datasets per project", func(t *testing.T) {
		t.Parallel()

		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = t.TempDir()
		opts.CacheTTLSeconds = 3600

		store, err := NewStore(opts, WithClock(func() time.Time { return now }))
		require.NoError(t, err)
		store.disk.maxIndexedDatasets = 3

		// Control: 3 datasets at bound are all indexed.
		store.PutDatasetList("proj_ctrl", []DatasetSummary{
			{Ref: DatasetRef{Project: "proj_ctrl", Dataset: "ctrl_1"}},
			{Ref: DatasetRef{Project: "proj_ctrl", Dataset: "ctrl_2"}},
			{Ref: DatasetRef{Project: "proj_ctrl", Dataset: "ctrl_3"}},
		})

		// Over bound: 5 datasets indexes only the first 3 on disk.
		store.PutDatasetList("proj_over", []DatasetSummary{
			{Ref: DatasetRef{Project: "proj_over", Dataset: "over_1"}},
			{Ref: DatasetRef{Project: "proj_over", Dataset: "over_2"}},
			{Ref: DatasetRef{Project: "proj_over", Dataset: "over_3"}},
			{Ref: DatasetRef{Project: "proj_over", Dataset: "over_4"}},
			{Ref: DatasetRef{Project: "proj_over", Dataset: "over_5"}},
		})
		require.NoError(t, store.Close())

		cold, err := NewStore(opts, WithClock(func() time.Time { return now }))
		require.NoError(t, err)
		t.Cleanup(func() { _ = cold.Close() })

		ctrlHits := cold.SearchCached(SearchRequest{Query: "ctrl_", Kinds: []SearchObjectKind{SearchKindDataset}})
		assert.Len(t, ctrlHits.Hits, 3, "control at bound keeps every dataset")

		overHits := cold.SearchCached(SearchRequest{Query: "over_", Kinds: []SearchObjectKind{SearchKindDataset}})
		assert.Len(t, overHits.Hits, 3, "over-bound project indexes only maxIndexedDatasets rows")
	})

	t.Run("maxDiskCacheProjects caps persisted project_cache rows", func(t *testing.T) {
		t.Parallel()

		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = t.TempDir()
		opts.CacheTTLSeconds = 3600

		store, err := NewStore(opts, WithClock(func() time.Time { return now }))
		require.NoError(t, err)
		store.disk.maxProjects = 3

		// Control: 3 projects at bound are all persisted.
		store.PutProjects([]ProjectSummary{
			{ID: "p-ctrl-1"}, {ID: "p-ctrl-2"}, {ID: "p-ctrl-3"},
		})

		db, release, err := store.disk.acquireDB(false)
		require.NoError(t, err)
		var count int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM project_cache`).Scan(&count))
		release()
		assert.Equal(t, 3, count)

		// Over bound: adding 2 more and pruning caps project_cache at 3.
		store.PutProjects([]ProjectSummary{
			{ID: "p-over-1"}, {ID: "p-over-2"},
		})
		store.PruneExpired()

		db, release, err = store.disk.acquireDB(false)
		require.NoError(t, err)
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM project_cache`).Scan(&count))
		release()
		assert.Equal(t, 3, count, "enforceRowCap must bound project_cache to maxProjects")
		require.NoError(t, store.Close())
	})
}

// TestSearchCachedSpawnsNoGoroutines runs serially to assert SWR search
// executes purely on diskReadContext without spawning per-call goroutines.
func TestSearchCachedSpawnsNoGoroutines(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	s := newDiskOnlyStore(t, t.TempDir(), func() time.Time { return now })
	s.PutProjects([]ProjectSummary{{ID: "proj2", FriendlyName: "Orders Project"}})
	s.PutDatasetList("proj2", []DatasetSummary{{Ref: DatasetRef{Project: "proj2", Dataset: "orders_ds"}, Location: "US"}})
	s.PutTableList("proj2", "orders_ds", []TableSummary{
		{Ref: TableRef{Project: "proj2", Dataset: "orders_ds", Table: "orders_20300101"}, Type: TableTypeTable},
		{Ref: TableRef{Project: "proj2", Dataset: "orders_ds", Table: "orders_20300102"}, Type: TableTypeTable},
	})

	upd := s.SearchCached(SearchRequest{Query: "ord"})
	require.NotEmpty(t, upd.Hits)

	prevGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prevGC)

	before := goroutinesCreated(t)
	for range 100 {
		upd = s.SearchCached(SearchRequest{Query: "ord"})
		require.NotEmpty(t, upd.Hits)
	}
	created := goroutinesCreated(t) - before

	assert.Less(t, created, uint64(10), "SearchCached must use diskReadContext and cached coverage without spawning goroutines")
}

func TestMultiChunkWriteNoBlackoutAndConcurrentSerialization(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Seed 650 tables (> maxBulkWriteChunkRows = 500) including an anchor row.
	initial := make([]TableSummary, 0, 650)
	initial = append(initial, TableSummary{
		Ref:  TableRef{Project: "p-chunk", Dataset: "ds_chunk", Table: "anchor_always_present"},
		Type: TableTypeTable,
	})
	for i := range 649 {
		initial = append(initial, TableSummary{
			Ref:  TableRef{Project: "p-chunk", Dataset: "ds_chunk", Table: fmt.Sprintf("old_tbl_%04d", i)},
			Type: TableTypeTable,
		})
	}
	store.PutTableList("p-chunk", "ds_chunk", initial)

	// Prepare replacement list of 620 tables (> maxBulkWriteChunkRows) keeping the anchor.
	replacement := make([]TableSummary, 0, 620)
	replacement = append(replacement, TableSummary{
		Ref:  TableRef{Project: "p-chunk", Dataset: "ds_chunk", Table: "anchor_always_present"},
		Type: TableTypeTable,
	})
	for i := range 619 {
		replacement = append(replacement, TableSummary{
			Ref:  TableRef{Project: "p-chunk", Dataset: "ds_chunk", Table: fmt.Sprintf("new_tbl_%04d", i)},
			Type: TableTypeTable,
		})
	}

	// Clear in-memory tableLists so the continuous reader directly exercises SQLite
	// during the multi-chunk replacement.
	store.mu.Lock()
	clear(store.tableLists)
	store.mu.Unlock()

	// Reader continuously checks that anchor_always_present never disappears mid-write
	// while two concurrent writers update the same multi-chunk dataset.
	var (
		done      atomic.Bool
		blackouts atomic.Int32
		wg        sync.WaitGroup
	)
	wg.Go(func() {
		for !done.Load() {
			res := store.SearchCached(SearchRequest{Query: "anchor_always_present", Limit: 10})
			if len(res.Hits) == 0 {
				blackouts.Add(1)
			}
		}
	})

	var writers sync.WaitGroup
	for range 2 {
		writers.Go(func() {
			store.disk.putTableList("p-chunk", "ds_chunk", replacement, now)
		})
	}
	writers.Wait()
	done.Store(true)
	wg.Wait()

	assert.Zero(t, blackouts.Load(), "multi-chunk replacement must never black out existing rows mid-write")

	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	defer release()

	var total, oldCount int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM table_list_entry_cache WHERE project_lower = 'p-chunk' AND dataset_lower = 'ds_chunk'`).Scan(&total))
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM table_list_entry_cache WHERE project_lower = 'p-chunk' AND dataset_lower = 'ds_chunk' AND table_lower LIKE 'old_tbl_%'`).Scan(&oldCount))
	assert.Equal(t, 620, total, "final chunk commit must leave exact replacement set")
	assert.Equal(t, 0, oldCount, "final chunk commit must prune stale rows from prior generation")
}

func TestIndexMetaRowCapAndVPCBlockedSelfHeal(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Control vs over-bound on maxIndexMeta row cap.
	store.disk.maxIndexMeta = 3
	for i := range 3 {
		store.disk.putIndexMeta(indexMetaRow{
			ScopeKind:    "project",
			ProjectLower: fmt.Sprintf("ctrl-%d", i),
			Status:       "ok",
			FetchedAt:    now.UnixNano(),
			ExpiresAt:    now.Add(time.Duration(i+1) * time.Hour).UnixNano(),
		}, now)
	}
	store.PruneExpired()

	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM index_meta`).Scan(&count))
	release()
	assert.Equal(t, 3, count, "control at maxIndexMeta bound keeps all 3 rows")

	for i := range 2 {
		store.disk.putIndexMeta(indexMetaRow{
			ScopeKind:    "project",
			ProjectLower: fmt.Sprintf("over-%d", i),
			Status:       "ok",
			FetchedAt:    now.UnixNano(),
			ExpiresAt:    now.Add(time.Duration(i+10) * time.Hour).UnixNano(),
		}, now)
	}
	store.PruneExpired()

	db, release, err = store.disk.acquireDB(false)
	require.NoError(t, err)
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM index_meta`).Scan(&count))
	release()
	assert.Equal(t, 3, count, "over-bound index_meta must be capped to maxIndexMeta")

	// M1 VPN-reconnect self-heal: marking two projects vpc_blocked, then succeeding
	// on one via PutDatasetList clears ALL vpc_blocked tombstones.
	store.disk.maxIndexMeta = maxDiskCacheIndexMeta
	store.disk.markVPCBlocked("vpc-proj-a", "policy", now)
	store.disk.markVPCBlocked("vpc-proj-b", "policy", now)
	require.True(t, store.disk.isVPCBlocked("vpc-proj-a", now))
	require.True(t, store.disk.isVPCBlocked("vpc-proj-b", now))

	store.PutDatasetList("vpc-proj-a", []DatasetSummary{
		{Ref: DatasetRef{Project: "vpc-proj-a", Dataset: "core"}},
	})
	assert.False(t, store.disk.isVPCBlocked("vpc-proj-a", now))
	assert.False(t, store.disk.isVPCBlocked("vpc-proj-b", now), "VPN-reconnect success on one vpc_blocked project must clear all vpc_blocked tombstones")

	// Also verify self-heal via PutTableList.
	store.disk.markVPCBlocked("vpc-proj-a", "policy", now)
	store.disk.markVPCBlocked("vpc-proj-b", "policy", now)
	store.PutTableList("vpc-proj-b", "core", []TableSummary{
		{Ref: TableRef{Project: "vpc-proj-b", Dataset: "core", Table: "t1"}, Type: TableTypeTable},
	})
	assert.False(t, store.disk.isVPCBlocked("vpc-proj-a", now))
	assert.False(t, store.disk.isVPCBlocked("vpc-proj-b", now))

	// Also verify M4 composite PK distinguishes billing_lower for info_schema tombstones.
	store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:    "info_schema",
		BillingLower: "billing-a",
		ProjectLower: "example.com:corp",
		Status:       "forbidden",
		Reason:       "cross-perimeter",
		FetchedAt:    now.UnixNano(),
		ExpiresAt:    now.Add(24 * time.Hour).UnixNano(),
	}, now)
	rowA, okA := store.disk.getIndexMeta("info_schema", "billing-a", "example.com:corp", "")
	require.True(t, okA)
	assert.Equal(t, "cross-perimeter", rowA.Reason)
	_, okB := store.disk.getIndexMeta("info_schema", "billing-b", "example.com:corp", "")
	assert.False(t, okB, "switching billing project must bypass prior billing project's info_schema tombstone")
}

func TestWarmMemorySearchBoundedTopKRankingAndShardDedup(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = "" // pure in-memory store to isolate warm-memory SearchCached

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Seed 600 warm plain tables across normal, priority project, and priority dataset,
	// plus an exact match, word-boundary match, substring match, friendly-name match,
	// and mixed-case / Unicode names to verify memPlainTopK parity with full ranking.
	normalTables := make([]TableSummary, 0, 505)
	for i := range 500 {
		normalTables = append(normalTables, TableSummary{
			Ref:  TableRef{Project: "proj-normal", Dataset: "ds_a", Table: fmt.Sprintf("orders_%04d", 500-i)},
			Type: TableTypeTable,
		})
	}
	normalTables = append(normalTables,
		TableSummary{Ref: TableRef{Project: "proj-normal", Dataset: "ds_a", Table: "ORDERS"}, Type: TableTypeTable},
		TableSummary{Ref: TableRef{Project: "proj-normal", Dataset: "ds_a", Table: "core_orders_v1"}, Type: TableTypeTable},
		TableSummary{Ref: TableRef{Project: "proj-normal", Dataset: "ds_a", Table: "myordersx"}, Type: TableTypeTable},
		TableSummary{Ref: TableRef{Project: "proj-normal", Dataset: "ds_a", Table: "summary_tbl"}, Type: TableTypeTable, FriendlyName: "Daily Orders Metrics"},
		TableSummary{Ref: TableRef{Project: "proj-normal", Dataset: "ds_a", Table: "orders_caf\u00c9"}, Type: TableTypeTable},
	)
	store.PutTableList("proj-normal", "ds_a", normalTables)

	store.PutTableList("proj-prio", "ds_p", []TableSummary{
		{Ref: TableRef{Project: "proj-prio", Dataset: "ds_p", Table: "orders_9999"}, Type: TableTypeTable},
	})
	store.PutTableList("proj-prio", "ds_hot", []TableSummary{
		{Ref: TableRef{Project: "proj-prio", Dataset: "ds_hot", Table: "orders_8888"}, Type: TableTypeTable},
	})

	// 1. Bounded top-K must rank exact > priority dataset prefix > priority project prefix > normal prefix,
	// and mark Truncated = true when matching warm tables exceed Limit.
	upd := store.SearchCached(SearchRequest{
		Query:            "orders",
		Limit:            5,
		PriorityProjects: []string{"proj-prio"},
		PriorityDatasets: []DatasetRef{{Project: "proj-prio", Dataset: "ds_hot"}},
	})
	assert.True(t, upd.Truncated, "matching >500 warm tables with Limit=5 must report Truncated=true")
	require.Len(t, upd.Hits, 5)
	assert.Equal(t, "ORDERS", upd.Hits[0].Name, "exact match (tier 0) must sort first")
	assert.Equal(t, "orders_8888", upd.Hits[1].Name, "priority dataset prefix (tier 1, prio 0) must sort second")
	assert.Equal(t, "orders_9999", upd.Hits[2].Name, "priority project prefix (tier 1, prio 1) must sort third")
	assert.Equal(t, "orders_0001", upd.Hits[3].Name, "normal prefix lowest lexicographic must sort fourth")
	assert.Equal(t, "orders_0002", upd.Hits[4].Name, "normal prefix second lexicographic must sort fifth")

	// Verify Unicode case-folding match parity.
	uniUpd := store.SearchCached(SearchRequest{Query: "orders_caf\u00e9", Limit: 10})
	require.Len(t, uniUpd.Hits, 1)
	assert.Equal(t, "orders_caf\u00c9", uniUpd.Hits[0].Name)

	// Verify word-boundary (tier 2) < substring (tier 3) < friendly-name (tier 4) ordering.
	store.PutTableList("proj-tiers", "ds_t", []TableSummary{
		{Ref: TableRef{Project: "proj-tiers", Dataset: "ds_t", Table: "other_tbl"}, Type: TableTypeTable, FriendlyName: "Sales Widget Report"},
		{Ref: TableRef{Project: "proj-tiers", Dataset: "ds_t", Table: "mywidgetx"}, Type: TableTypeTable},
		{Ref: TableRef{Project: "proj-tiers", Dataset: "ds_t", Table: "core_widget_v1"}, Type: TableTypeTable},
	})
	tierUpd := store.SearchCached(SearchRequest{
		Query:    "widget",
		Projects: []string{"proj-tiers"},
		Limit:    3,
	})
	require.Len(t, tierUpd.Hits, 3)
	assert.Equal(t, "core_widget_v1", tierUpd.Hits[0].Name, "word-boundary match (tier 2) must precede substring match")
	assert.Equal(t, "mywidgetx", tierUpd.Hits[1].Name, "substring match (tier 3) must precede friendly-name match")
	assert.Equal(t, "other_tbl", tierUpd.Hits[2].Name, "friendly-name match (tier 4) must sort last")

	// 2. Shard deduplication between s.mem and s.tableLists:
	// - single shard present in BOTH s.mem and s.tableLists must remain SearchKindTable (not ShardCount=2).
	// - two distinct shards where one is also in s.mem must produce ShardCount=2 (not 3).
	store.PutTable(&TableMeta{
		Ref:  TableRef{Project: "proj-shard", Dataset: "ds_s", Table: "solo_20260601"},
		Type: TableTypeTable,
	})
	store.PutTable(&TableMeta{
		Ref:  TableRef{Project: "proj-shard", Dataset: "ds_s", Table: "pair_20260601"},
		Type: TableTypeTable,
	})
	store.PutTableList("proj-shard", "ds_s", []TableSummary{
		{Ref: TableRef{Project: "proj-shard", Dataset: "ds_s", Table: "solo_20260601"}, Type: TableTypeTable},
		{Ref: TableRef{Project: "proj-shard", Dataset: "ds_s", Table: "pair_20260601"}, Type: TableTypeTable},
		{Ref: TableRef{Project: "proj-shard", Dataset: "ds_s", Table: "pair_20260602"}, Type: TableTypeTable},
	})

	soloUpd := store.SearchCached(SearchRequest{Query: "solo_", Projects: []string{"proj-shard"}, Limit: 10})
	require.Len(t, soloUpd.Hits, 1)
	assert.Equal(t, SearchKindTable, soloUpd.Hits[0].Kind, "single shard duplicated across s.mem and s.tableLists must stay a plain table")
	assert.Equal(t, "solo_20260601", soloUpd.Hits[0].Name)

	pairUpd := store.SearchCached(SearchRequest{Query: "pair_", Projects: []string{"proj-shard"}, Limit: 10})
	require.Len(t, pairUpd.Hits, 1)
	assert.Equal(t, SearchKindShardGroup, pairUpd.Hits[0].Kind)
	assert.Equal(t, 2, pairUpd.Hits[0].ShardCount, "shard present in both s.mem and s.tableLists must not double-count")
	assert.Equal(t, "pair_20260602", pairUpd.Hits[0].NewestShard)
}

func TestSearchFinalizeKeepsMetadataWithRankedHits(t *testing.T) {
	t.Parallel()

	acc := &searchAccumulator{hits: make(map[searchHitKey]searchAccEntry)}
	for i, dataset := range []string{"west", "east", "north"} {
		acc.add(SearchHit{
			Kind: SearchKindTable, Project: "example", Dataset: dataset,
			Name: "Orders", Labels: map[string]string{"region": dataset},
		}, searchHitMeta{fetchedAt: time.Unix(int64(i), 0)})
	}

	parsed := parseSearchQuery("ord")
	hits, metas, truncated := acc.finalize(parsed, searchFilter{}, 2)
	require.True(t, truncated)
	require.Len(t, hits, 2)
	require.Len(t, metas, 2)
	for i, want := range []string{"east", "north"} {
		require.Equal(t, want, hits[i].Dataset)
		require.Equal(t, want, hits[i].Labels["region"])
		require.Equal(t, int64(i+1), metas[i].fetchedAt.Unix())
	}

	hits[0].Labels["region"] = "changed"
	all, _, truncated := acc.finalize(parsed, searchFilter{}, 3)
	require.False(t, truncated)
	require.Len(t, all, 3)
	require.Equal(t, "east", all[0].Labels["region"])
}

func TestSearchAccumulatorFinalizeReconcilesShards(t *testing.T) {
	t.Parallel()

	now := time.Now()
	s, err := NewStore(bqconfig.DefaultLSPOptions(), WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	parsed := parseSearchQuery("ev")
	filter := buildSearchFilter(SearchRequest{Query: "ev"}, parsed, compiledSearchPredicate{collapseShards: true}, "")
	acc := s.newSearchAccumulator(filter, 10)
	acc.add(SearchHit{Kind: SearchKindTable, Project: "p", Dataset: "ds", Name: "events_20260501", TableType: TableTypeTable, Source: SearchSourceMemory}, searchHitMeta{fetchedAt: now})
	acc.add(SearchHit{Kind: SearchKindTable, Project: "p", Dataset: "ds", Name: "events_20260502", TableType: TableTypeTable, Source: SearchSourceDiskCache}, searchHitMeta{fetchedAt: now})

	hits, _, truncated := acc.finalize(parsed, filter, 10)
	assert.False(t, truncated)
	require.Len(t, hits, 1)
	assert.Equal(t, SearchKindShardGroup, hits[0].Kind)
	assert.Equal(t, "events_", hits[0].Name)
	assert.Equal(t, "events_20260502", hits[0].NewestShard)
	assert.Equal(t, 2, hits[0].ShardCount)
	assert.Equal(t, SearchSourceMemory, hits[0].Source)
}

func TestSearchCachedPartialSnapshotErrorPreservesDiskSource(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600
	opts.BigQueryAPIEnabled = false

	seed, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	seed.PutTableList("p", "ds", []TableSummary{
		{Ref: TableRef{Project: "p", Dataset: "ds", Table: "orders_daily"}, Type: TableTypeTable},
	})
	require.NoError(t, seed.Close())

	cold, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cold.Close() })

	// Drop table_cache so table_list_entry_cache populates acc.hits first and
	// then table_cache fails mid-snapshot.
	db, release, err := cold.disk.acquireDB(true)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DROP TABLE table_cache`)
	release()
	require.NoError(t, err)

	res := cold.SearchCached(SearchRequest{Query: "orders", Limit: 10})
	require.Len(t, res.Hits, 1)
	assert.Equal(t, SearchSourceDiskCache, res.Hits[0].Source)
	assert.Contains(t, res.SourcesQueried, SearchSourceDiskCache)
}

func TestFuzzyQueryDiskTruncationExactBound(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	rows := make([]TableSummary, 0, maxDiskSearchRows+1)
	for i := range maxDiskSearchRows {
		rows = append(rows, TableSummary{Ref: TableRef{Project: "p", Dataset: "ds", Table: fmt.Sprintf("ab_item_%04d", i)}, Type: TableTypeTable})
	}
	store.disk.putTableList("p", "ds", rows, now)

	runFuzzy := func() bool {
		db, release, acqErr := store.disk.acquireDB(false)
		require.NoError(t, acqErr)
		defer release()

		parsed := parseSearchQuery("p.ds.ab")
		filter := buildSearchFilter(SearchRequest{Query: "p.ds.ab", Kinds: []SearchObjectKind{SearchKindTable}}, parsed, compiledSearchPredicate{collapseShards: true}, "")
		acc := store.newSearchAccumulator(filter, 50)
		acc.fuzzy = &fuzzyCandidates{matcher: newFuzzyMatcher("ab"), filter: filter, limit: 50, byKind: make(map[SearchObjectKind]*searchTopK)}
		cutoff := now.Add(-24 * time.Hour).UnixNano()
		require.NoError(t, withSearchSnapshot(t.Context(), db, func(conn *sql.Conn) error {
			return store.queryFuzzyCatalog(t.Context(), conn, acc, parsed, cutoff, now, 24*time.Hour, false, false)
		}))

		return acc.truncated
	}

	assert.False(t, runFuzzy(), "exact maxDiskSearchRows SQLite matches must not set truncated")

	rows = append(rows, TableSummary{Ref: TableRef{Project: "p", Dataset: "ds", Table: "ab_item_extra"}, Type: TableTypeTable})
	store.disk.putTableList("p", "ds", rows, now)
	assert.True(t, runFuzzy(), "maxDiskSearchRows+1 SQLite matches must set truncated")
}

func TestSearchTopKPropertyAndZeroAllocReject(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(42, 99))
	const maxSize = 7

	for trial := range 200 {
		h := newSearchTopK(maxSize)
		oracle := make(map[searchHitKey]searchCandidate)

		for step := range 60 {
			keyIdx := rng.IntN(14)
			rawName := fmt.Sprintf("Tbl_%02d", keyIdx)
			if rng.IntN(2) == 0 {
				rawName = strings.ToLower(rawName)
			}
			tier := rng.IntN(12)
			prio := keyIdx % 3
			proj := fmt.Sprintf("p%d", keyIdx%2)
			ds := fmt.Sprintf("ds%d", keyIdx%3)
			src := SearchSourceDiskCache
			if rng.IntN(2) == 0 {
				src = SearchSourceMemory
			}
			hit := SearchHit{
				Kind:        SearchKindRoutine,
				Project:     proj,
				Dataset:     ds,
				Name:        rawName,
				RoutineType: fmt.Sprintf("T_%d_%d", trial, step),
				Source:      src,
			}
			meta := searchHitMeta{fetchedAt: time.Unix(int64(step+1), 0), isStatic: src == SearchSourceMemory}
			h.offer(tier, prio, proj, ds, hit, meta)

			// Verify heap invariant and index map consistency after every offer.
			require.Len(t, h.byKey, len(h.items))
			for i := range h.items {
				k := candidateKeyPtr(&h.items[i])
				mapped, ok := h.byKey[k]
				require.True(t, ok)
				require.Equal(t, i, mapped)
				if i > 0 {
					parent := (i - 1) / 2
					require.LessOrEqual(t, compareCandidates(&h.items[i], &h.items[parent]), 0, "trial=%d step=%d", trial, step)
				}
			}

			k := searchHitKey{kind: SearchKindRoutine, project: proj, dataset: ds, name: strings.ToLower(rawName)}
			if old, exists := oracle[k]; exists {
				old.meta = mergeSearchHitMeta(old.meta, meta)
				if tier < old.tier || (tier == old.tier && hit.Name < old.hit.Name) {
					old.tier = tier
					old.hit = mergeSearchHits(hit, old.hit)
					old.hit.Name = hit.Name
				} else {
					name := old.hit.Name
					old.hit = mergeSearchHits(old.hit, hit)
					old.hit.Name = name
				}
				oracle[k] = old
			} else {
				oracle[k] = searchCandidate{
					hit:      hit,
					meta:     meta,
					tier:     tier,
					priority: prio,
					nameLow:  strings.ToLower(rawName),
					projLow:  proj,
					dsLow:    ds,
				}
			}
		}

		// Compare heap contents against full sort of all distinct keys.
		all := make([]searchCandidate, 0, len(oracle))
		for _, c := range oracle {
			all = append(all, c)
		}
		slices.SortFunc(all, func(a, b searchCandidate) int { return compareCandidates(&a, &b) })
		wantN := min(maxSize, len(all))
		got := slices.Clone(h.items)
		slices.SortFunc(got, func(a, b searchCandidate) int { return compareCandidates(&a, &b) })
		require.Len(t, got, wantN)
		for i := range wantN {
			assert.Equal(t, candidateKeyPtr(&all[i]), candidateKeyPtr(&got[i]))
			assert.Equal(t, all[i].tier, got[i].tier)
			assert.Equal(t, all[i].hit.Name, got[i].hit.Name)
		}
	}
}

// TestSearchTopKZeroAllocReject runs serially because testing.AllocsPerRun
// panics when called from a parallel test.
func TestSearchTopKZeroAllocReject(t *testing.T) {
	h := newSearchTopK(4)
	for i := range 4 {
		h.offer(1, 0, "p", "ds", SearchHit{
			Kind: SearchKindTable, Project: "p", Dataset: "ds",
			Name: fmt.Sprintf("top_%d", i), Source: SearchSourceMemory,
		}, searchHitMeta{})
	}
	lowerHit := SearchHit{Kind: SearchKindTable, Project: "p", Dataset: "ds", Name: "rejected_lower_name", Source: SearchSourceMemory}
	mixedHit := SearchHit{Kind: SearchKindTable, Project: "p", Dataset: "ds", Name: "Rejected_Mixed_Case_Name", Source: SearchSourceMemory}
	meta := searchHitMeta{}

	allocsLower := testing.AllocsPerRun(100, func() {
		h.offer(10, 2, "p", "ds", lowerHit, meta)
	})
	allocsMixed := testing.AllocsPerRun(100, func() {
		h.offer(10, 2, "p", "ds", mixedHit, meta)
	})
	assert.Zero(t, allocsLower, "rejected lowercase ASCII candidate must allocate 0")
	assert.Zero(t, allocsMixed, "rejected mixed-case ASCII candidate must allocate 0")
}
