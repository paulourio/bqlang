package catalog

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func newTimesTestStore(t *testing.T, cacheDir string, now time.Time) *Store {
	t.Helper()

	s, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 3600,
	}, WithClock(func() time.Time { return now }))
	require.NoError(t, err)

	return s
}

func openRawCacheDB(t *testing.T, cacheDir string) *sql.DB {
	t.Helper()

	db, err := sql.Open(sqliteDriverName, filepath.Join(cacheDir, DiskCacheFilename))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	return db
}

func readRowTimes(t *testing.T, db *sql.DB, query string) objectTimes {
	t.Helper()

	var out objectTimes
	require.NoError(t, db.QueryRowContext(t.Context(), query).Scan(&out.created, &out.modified))

	return out
}

func TestSchemaV6ToV7MigrationAddsTimesAndBackfillsTableCache(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	created := time.Date(2025, 1, 2, 3, 4, 5, 678_000_000, time.UTC)
	modified := time.Date(2026, 5, 30, 1, 2, 3, 456_000_000, time.UTC)

	seed := newTimesTestStore(t, cacheDir, now)
	seed.disk.putTable(&TableMeta{
		Ref:              TableRef{Project: "proj", Dataset: "ds", Table: "opened"},
		Type:             TableTypeTable,
		CreationTime:     FlexInt64(created.UnixMilli()),
		LastModifiedTime: FlexInt64(modified.UnixMilli()),
	}, now)
	seed.PutTableList("proj", "ds", []TableSummary{{Ref: TableRef{Project: "proj", Dataset: "ds", Table: "listed"}, CreationTime: created}})
	seed.PutDatasetList("proj", []DatasetSummary{{Ref: DatasetRef{Project: "proj", Dataset: "ds"}}})
	seed.PutRoutineList("proj", "ds", []ObjectSummary{{Name: "fn", CreationTime: created}})
	seed.PutModelList("proj", "ds", []ObjectSummary{{Name: "m", CreationTime: created}})
	require.NoError(t, seed.Close())

	db := openRawCacheDB(t, cacheDir)
	for _, table := range timeColumnTables {
		_, err := db.ExecContext(t.Context(), fmt.Sprintf(`ALTER TABLE %s DROP COLUMN creation_ns; ALTER TABLE %s DROP COLUMN modified_ns`, table, table))
		require.NoError(t, err, table)
	}
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO index_meta (scope_kind, project_lower, dataset_lower, etag, fetched_at, expires_at)
		VALUES ('dataset', 'proj', 'ds', '"etag-1"', 1, 2)
		ON CONFLICT(scope_kind, billing_lower, project_lower, dataset_lower) DO UPDATE SET etag = excluded.etag;
		PRAGMA user_version = 6;`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	assertMigrated := func() {
		t.Helper()
		db := openRawCacheDB(t, cacheDir)
		var version int
		require.NoError(t, db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&version))
		assert.Equal(t, catalogIndexSchemaVersion, version)

		for _, table := range timeColumnTables {
			for _, col := range []string{"creation_ns", "modified_ns"} {
				has, err := tableHasColumn(t.Context(), db, table, col)
				require.NoError(t, err)
				assert.True(t, has, "%s.%s", table, col)
			}
		}

		got := readRowTimes(t, db, `SELECT creation_ns, modified_ns FROM table_cache WHERE table_lower = 'opened'`)
		assert.Equal(t, objectTimes{created: msToNS(created.UnixMilli()), modified: msToNS(modified.UnixMilli())}, got)

		got = readRowTimes(t, db, `SELECT creation_ns, modified_ns FROM table_list_entry_cache WHERE table_lower = 'listed'`)
		assert.Equal(t, objectTimes{}, got, "list entries are not backfilled")

		var etag string
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT etag FROM index_meta WHERE scope_kind = 'dataset' AND project_lower = 'proj'`).Scan(&etag))
		assert.Empty(t, etag)

		// Forward compatibility: a v6 binary names its insert columns and
		// leaves the new ones at their default.
		_, err := db.ExecContext(t.Context(), `
			INSERT OR REPLACE INTO table_list_entry_cache (project_lower, dataset_lower, table_lower, project, dataset, table_name, fetched_at)
			VALUES ('proj', 'ds', 'v6row', 'proj', 'ds', 'v6row', 1);
			INSERT OR REPLACE INTO dataset_list_entry_cache (project_lower, dataset_lower, project, dataset, fetched_at)
			VALUES ('proj', 'v6ds', 'proj', 'v6ds', 1);
			INSERT OR REPLACE INTO routine_list_entry_cache (list_id, name_lower, name, object_type) VALUES (999, 'v6fn', 'v6fn', '');
			INSERT OR REPLACE INTO model_list_entry_cache (list_id, name_lower, name, object_type) VALUES (999, 'v6m', 'v6m', '');`)
		require.NoError(t, err)
		require.NoError(t, db.Close())
	}

	reopened := newTimesTestStore(t, cacheDir, now)
	require.NoError(t, reopened.Close())
	assertMigrated()

	// A second open is a no-op.
	again := newTimesTestStore(t, cacheDir, now)
	require.NoError(t, again.Close())
	assertMigrated()
}

func TestListRewriteKeepsModifiedTimes(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	created := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	recreated := created.Add(24 * time.Hour)
	modifiedNS := msToNS(time.Date(2026, 5, 31, 0, 0, 0, 0, time.UTC).UnixMilli())

	tableList := func(n int, creation time.Time) []TableSummary {
		out := make([]TableSummary, 0, n)
		for i := range n {
			out = append(out, TableSummary{Ref: TableRef{Project: "proj", Dataset: "ds", Table: fmt.Sprintf("t%04d", i)}, CreationTime: creation})
		}

		return out
	}

	for _, n := range []int{3, 600} {
		t.Run(fmt.Sprintf("tables_%d", n), func(t *testing.T) {
			t.Parallel()

			cacheDir := t.TempDir()
			s := newTimesTestStore(t, cacheDir, now)
			defer func() { _ = s.Close() }()

			s.PutTableList("proj", "ds", tableList(n, created))
			db := openRawCacheDB(t, cacheDir)
			_, err := db.ExecContext(t.Context(), `UPDATE table_list_entry_cache SET modified_ns = ? WHERE table_lower = 't0000'`, modifiedNS)
			require.NoError(t, err)

			// Same creation time: the stored modification time survives.
			s.PutTableList("proj", "ds", tableList(n, created))
			got := readRowTimes(t, db, `SELECT creation_ns, modified_ns FROM table_list_entry_cache WHERE table_lower = 't0000'`)
			assert.Equal(t, objectTimes{created: timeNS(created), modified: modifiedNS}, got)

			// Recreated table (new creation time): modification time resets.
			s.PutTableList("proj", "ds", tableList(n, recreated))
			got = readRowTimes(t, db, `SELECT creation_ns, modified_ns FROM table_list_entry_cache WHERE table_lower = 't0000'`)
			assert.Equal(t, objectTimes{created: timeNS(recreated)}, got)

			// A table missing from the new list is gone.
			s.PutTableList("proj", "ds", tableList(n, recreated)[1:])
			var count int
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM table_list_entry_cache WHERE table_lower = 't0000'`).Scan(&count))
			assert.Zero(t, count)
		})
	}

	t.Run("datasets", func(t *testing.T) {
		t.Parallel()

		cacheDir := t.TempDir()
		s := newTimesTestStore(t, cacheDir, now)
		defer func() { _ = s.Close() }()

		list := []DatasetSummary{{Ref: DatasetRef{Project: "proj", Dataset: "ds_a"}}, {Ref: DatasetRef{Project: "proj", Dataset: "ds_b"}}}
		s.PutDatasetList("proj", list)
		db := openRawCacheDB(t, cacheDir)
		_, err := db.ExecContext(t.Context(), `UPDATE dataset_list_entry_cache SET creation_ns = ?, modified_ns = ? WHERE dataset_lower = 'ds_a'`, timeNS(created), modifiedNS)
		require.NoError(t, err)

		s.PutDatasetList("proj", list)
		got := readRowTimes(t, db, `SELECT creation_ns, modified_ns FROM dataset_list_entry_cache WHERE dataset_lower = 'ds_a'`)
		assert.Equal(t, objectTimes{created: timeNS(created), modified: modifiedNS}, got)

		list[0].CreationTime = recreated
		s.PutDatasetList("proj", list)
		got = readRowTimes(t, db, `SELECT creation_ns, modified_ns FROM dataset_list_entry_cache WHERE dataset_lower = 'ds_a'`)
		assert.Equal(t, objectTimes{created: timeNS(recreated)}, got)
	})
}

func TestMergeStoredTimes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		old, next objectTimes
		want      objectTimes
	}{
		{"keep old modified", objectTimes{1, 5}, objectTimes{1, 0}, objectTimes{1, 5}},
		{"later modified wins", objectTimes{1, 5}, objectTimes{1, 7}, objectTimes{1, 7}},
		{"unknown new creation keeps old", objectTimes{1, 5}, objectTimes{0, 3}, objectTimes{1, 5}},
		{"recreated takes new whole", objectTimes{1, 5}, objectTimes{2, 0}, objectTimes{2, 0}},
		{"first creation", objectTimes{0, 5}, objectTimes{2, 0}, objectTimes{2, 5}},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, mergeStoredTimes(tt.old, tt.next), tt.name)
	}

	assert.Equal(t, int64(0), timeNS(time.Time{}))
	assert.Equal(t, msToNS(1500), microsToNS(1_500_999))
	assert.Equal(t, timeNS(time.UnixMilli(1500)), timeNS(time.Unix(1, 500_999_999)))
}
