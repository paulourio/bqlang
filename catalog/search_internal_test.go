package catalog

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime/debug"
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
	assert.Equal(t, tableListEntrySchemaVersion, userVersion)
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
