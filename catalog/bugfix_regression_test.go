package catalog

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/wasm"
)

func TestScriptOverlayRemoveTableAndSessionBidirectionalLookup(t *testing.T) {
	t.Parallel()

	tf, err := googlesql.NewTypeFactory()
	require.NoError(t, err)
	intType, err := tf.GetInt64()
	require.NoError(t, err)
	strType, err := tf.GetString()
	require.NoError(t, err)

	ov, err := NewScriptOverlay(tf)
	require.NoError(t, err)

	// 1. Unqualified AddTempTable <-> _SESSION.<name> lookup and RemoveTable("_SESSION", name).
	require.NoError(t, ov.AddTempTable(TableRef{Table: "tmp_a"}, []OverlayColumn{{Name: "a_id", Type: intType}}))

	e, ok := ov.lookup([]string{"tmp_a"}, "proj", "ds")
	require.True(t, ok)
	assert.True(t, e.meta.IsTemp)

	e, ok = ov.lookup([]string{"_SESSION", "tmp_a"}, "proj", "ds")
	require.True(t, ok)
	assert.True(t, e.meta.IsTemp)

	e, ok = ov.lookup([]string{"proj", "_SESSION", "tmp_a"}, "proj", "ds")
	require.True(t, ok)
	assert.True(t, e.meta.IsTemp)

	assert.True(t, ov.RemoveTable([]string{"_SESSION", "tmp_a"}, "proj", "ds"))
	_, ok = ov.lookup([]string{"tmp_a"}, "proj", "ds")
	assert.False(t, ok)
	_, ok = ov.lookup([]string{"_SESSION", "tmp_a"}, "proj", "ds")
	assert.False(t, ok)
	assert.False(t, ov.RemoveTable([]string{"tmp_a"}, "proj", "ds"))

	// 2. Qualified _SESSION AddTempTable <-> unqualified lookup and RemoveTable(unqualified).
	require.NoError(t, ov.AddTempTable(
		TableRef{Project: "proj", Dataset: "_SESSION", Table: "tmp_b"},
		[]OverlayColumn{{Name: "b_val", Type: strType}},
	))

	e, ok = ov.lookup([]string{"tmp_b"}, "proj", "ds")
	require.True(t, ok)
	assert.True(t, e.meta.IsTemp)
	assert.Equal(t, "b_val", e.meta.Schema[0].Name)

	e, ok = ov.lookup([]string{"_session", "tmp_b"}, "proj", "ds")
	require.True(t, ok)
	assert.True(t, e.meta.IsTemp)

	assert.True(t, ov.RemoveTable([]string{"tmp_b"}, "proj", "ds"))
	_, ok = ov.lookup([]string{"_SESSION", "tmp_b"}, "proj", "ds")
	assert.False(t, ok)

	// 3. Temp _SESSION.events shadows permanent overlay proj.ds.events without
	// deleting the permanent overlay entry when dropped via _SESSION.events.
	require.NoError(t, ov.AddTableMeta(NewOverlayTableMeta(
		TableRef{Project: "proj", Dataset: "ds", Table: "events"},
		[]OverlayColumn{{Name: "perm_col", Type: intType}},
		false,
	)))
	require.NoError(t, ov.AddTempTable(
		TableRef{Project: "proj", Dataset: "_SESSION", Table: "events"},
		[]OverlayColumn{{Name: "temp_col", Type: strType}},
	))

	e, ok = ov.lookup([]string{"events"}, "proj", "ds")
	require.True(t, ok)
	assert.True(t, e.meta.IsTemp)
	assert.Equal(t, "temp_col", e.meta.Schema[0].Name)

	e, ok = ov.lookup([]string{"proj", "ds", "events"}, "proj", "ds")
	require.True(t, ok)
	assert.False(t, e.meta.IsTemp)
	assert.Equal(t, "perm_col", e.meta.Schema[0].Name)

	// Dropping _SESSION.events removes only the temp entry.
	assert.True(t, ov.RemoveTable([]string{"_SESSION", "events"}, "proj", "ds"))
	e, ok = ov.lookup([]string{"events"}, "proj", "ds")
	require.True(t, ok)
	assert.False(t, e.meta.IsTemp)
	assert.Equal(t, "perm_col", e.meta.Schema[0].Name)

	// Dropping permanent overlay entry removes it too.
	assert.True(t, ov.RemoveTable([]string{"events"}, "proj", "ds"))
	_, ok = ov.lookup([]string{"events"}, "proj", "ds")
	assert.False(t, ok)
}

func TestScriptOverlayRemoveTableFallsBackToStoreInGoogleSQL(t *testing.T) {
	store, err := NewStore(&bqconfig.LSPOptions{
		DefaultProject: "proj",
		DefaultDataset: "ds",
	})
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	store.PutTable(&TableMeta{
		Ref:    TableRef{Project: "proj", Dataset: "ds", Table: "events"},
		Type:   TableTypeTable,
		Schema: []ColumnMeta{{Name: "perm_id", Type: "INT64"}},
	})

	opts, tf, err := wasm.NewAnalyzerOptions()
	require.NoError(t, err)

	ov, err := NewScriptOverlay(tf)
	require.NoError(t, err)
	strType, err := tf.GetString()
	require.NoError(t, err)
	require.NoError(t, ov.AddTempTable(
		TableRef{Project: "proj", Dataset: "_SESSION", Table: "events"},
		[]OverlayColumn{{Name: "tmp_name", Type: strType}},
	))

	wasm.WithLock(func() {
		cat, cErr := NewCatalogForAnalysis(store, nil, ov)
		require.NoError(t, cErr)

		_, aErr := googlesql.AnalyzeStatement("SELECT tmp_name FROM _SESSION.events", opts, cat.GoogleSQLCatalog(), tf)
		require.NoError(t, aErr)

		_, aErr = googlesql.AnalyzeStatement("SELECT tmp_name FROM events", opts, cat.GoogleSQLCatalog(), tf)
		require.NoError(t, aErr)

		require.True(t, ov.RemoveTable([]string{"events"}, "proj", "ds"))

		_, aErr = googlesql.AnalyzeStatement("SELECT perm_id FROM events", opts, cat.GoogleSQLCatalog(), tf)
		require.NoError(t, aErr)
	})
}

func TestRegionalInfoSchemaColumnsExcludesTempDatasets(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	sqlText, err := buildInfoSchemaDatasetColumnsSQL("acme-prod", []string{"_SESSION", "analytics", "_script1"}, 100)
	require.NoError(t, err)
	assert.NotContains(t, sqlText, "_SESSION")
	assert.NotContains(t, sqlText, "_script1")
	assert.Contains(t, sqlText, "`acme-prod`.`analytics`.INFORMATION_SCHEMA.COLUMNS")
	assert.Contains(t, sqlText, "NOT STARTS_WITH(table_schema, '_')")

	_, err = buildInfoSchemaDatasetColumnsSQL("acme-prod", []string{"_SESSION"}, 100)
	require.Error(t, err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"jobComplete": true,
			"rows": [
				{"f":[{"v":"acme-prod"},{"v":"_SESSION"},{"v":"tmp_part"},{"v":"dt"},{"v":"YES"},{"v":null}]},
				{"f":[{"v":"acme-prod"},{"v":"_script_abc"},{"v":"tmp_clust"},{"v":"k"},{"v":null},{"v":"1"}]},
				{"f":[{"v":"acme-prod"},{"v":"analytics"},{"v":"events"},{"v":"dt"},{"v":"YES"},{"v":null}]}
			]
		}`))
	}))
	defer srv.Close()

	s1, err := NewStore(
		&bqconfig.LSPOptions{
			CacheDir:           cacheDir,
			CacheTTLSeconds:    3600,
			DefaultProject:     "acme-prod",
			BigQueryAPIEnabled: true,
		},
		WithClock(func() time.Time { return now }),
		WithIndexConfig(IndexConfig{
			Enabled:              true,
			UseInformationSchema: true,
			InfoSchemaLocations:  []string{"US"},
		}),
		WithRestOptions(
			WithBaseURL(srv.URL),
			WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
		),
	)
	require.NoError(t, err)

	res, err := s1.rest.queryInfoSchemaColumns(t.Context(), infoSchemaColumnsRequest{
		BillingProject: "acme-prod",
		TargetProject:  "acme-prod",
		Location:       "US",
	})
	require.NoError(t, err)
	assert.NotContains(t, res.Layouts, "acme-prod._session.tmp_part")
	assert.NotContains(t, res.Layouts, "acme-prod._script_abc.tmp_clust")
	assert.Contains(t, res.Layouts, "acme-prod.analytics.events")

	// Also ensure direct storeLiveColumnsGroup calls filter _-prefixed datasets before disk persistence.
	s1.storeLiveColumnsGroup("acme-prod", "US", externalColumnsMetadataResult{
		Layouts: map[string]ExternalTableLayout{
			"acme-prod._session.direct_tmp": {
				Ref:             TableRef{Project: "acme-prod", Dataset: "_SESSION", Table: "direct_tmp"},
				PartitionColumn: "dt",
			},
			"acme-prod.analytics.events": {
				Ref:             TableRef{Project: "acme-prod", Dataset: "analytics", Table: "events"},
				PartitionColumn: "dt",
			},
		},
	}, now)
	require.NoError(t, s1.Close())

	// Re-open offline and warm-load live columns from cache.db.
	s2, err := NewStore(
		&bqconfig.LSPOptions{
			CacheDir:        cacheDir,
			CacheTTLSeconds: 3600,
			DefaultProject:  "acme-prod",
		},
		WithClock(func() time.Time { return now }),
		WithIndexConfig(IndexConfig{
			Enabled:              true,
			UseInformationSchema: true,
		}),
	)
	require.NoError(t, err)
	defer func() { _ = s2.Close() }()

	s2.warmLoadLiveColumns()

	s2.mu.RLock()
	_, leakedTemp := s2.lookupLiveLayoutLocked(TableRef{Project: "acme-prod", Dataset: "_SESSION", Table: "direct_tmp"})
	_, hasPerm := s2.lookupLiveLayoutLocked(TableRef{Project: "acme-prod", Dataset: "analytics", Table: "events"})
	s2.mu.RUnlock()

	assert.False(t, leakedTemp, "temporary _SESSION dataset must not persist via regional INFORMATION_SCHEMA.COLUMNS")
	assert.True(t, hasPerm, "persistent analytics.events layout must survive reload")
}

func TestZeroCacheTTLPreservesREJ02SessionRetentionAndDisablesDiskAndIndexer(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	curNow := now

	var tableFetchCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tableFetchCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"tableReference": {"projectId":"sess-proj","datasetId":"ds","tableId":"tbl"},
			"type": "TABLE",
			"schema": {"fields": [{"name":"id","type":"INT64"}]}
		}`))
	}))
	defer srv.Close()

	s, err := NewStore(
		&bqconfig.LSPOptions{
			CacheDir:           cacheDir,
			CacheTTLSeconds:    0,
			BigQueryAPIEnabled: true,
		},
		WithClock(func() time.Time { return curNow }),
		WithIndexConfig(IndexConfig{Enabled: true, MaxRequestsPerSecond: 1000}),
		WithRestOptions(
			WithBaseURL(srv.URL),
			WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
		),
	)
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	// Background indexing must remain disabled when cache_ttl_seconds=0 and project_cache_ttl_seconds is empty.
	s.StartBackgroundIndex()
	assert.False(t, s.CatalogIndexStatus().Enabled, "REJ-02: background indexing must be disabled when all project TTLs are 0")

	s.PutProjects([]ProjectSummary{{ID: "sess-proj", FriendlyName: "Session Project"}})
	s.PutDatasetList("sess-proj", []DatasetSummary{{Ref: DatasetRef{Project: "sess-proj", Dataset: "ds"}}})
	s.PutTableList("sess-proj", "ds", []TableSummary{{Ref: TableRef{Project: "sess-proj", Dataset: "ds", Table: "listed_tbl"}, Type: TableTypeTable}})

	ref := TableRef{Project: "sess-proj", Dataset: "ds", Table: "tbl"}
	meta, ok := s.WaitForTable(t.Context(), ref, 2*time.Second)
	require.True(t, ok)
	require.NotNil(t, meta)
	assert.Equal(t, int32(1), tableFetchCalls.Load())

	// Advance clock by 30 days and prune: REJ-02 retains bounded session entries in memory without refetch loops.
	curNow = now.Add(30 * 24 * time.Hour)
	s.PruneExpired()

	meta2, ok := s.GetTable(ref)
	require.True(t, ok, "REJ-02: dynamic entry must remain retained in memory for active session when cache_ttl_seconds=0")
	require.NotNil(t, meta2)
	assert.Equal(t, int32(1), tableFetchCalls.Load(), "REJ-02: must not trigger 0s expiry refetch loop")

	assert.Contains(t, s.ListProjects(), "sess-proj")
	assert.True(t, s.DatasetListCached("sess-proj"))
	assert.True(t, s.TableListCached("sess-proj", "ds"))
	assert.NotEmpty(t, s.SearchCachedTables("listed_tbl", 10))

	// Disk persistence must stay disabled (no cache.db created).
	_, statErr := os.Stat(filepath.Join(cacheDir, DiskCacheFilename))
	assert.ErrorIs(t, statErr, os.ErrNotExist, "REJ-02: cache.db must not be created when cache_ttl_seconds=0 and project_cache_ttl_seconds is empty")
}

func TestSchemaV5ToV6MigrationBackfillsNonASCIIFriendlyLower(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	seed, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 3600,
	}, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	seed.PutProjects([]ProjectSummary{{ID: "proj", FriendlyName: "Équipe Analytics"}})
	seed.PutDatasetList("proj", []DatasetSummary{{Ref: DatasetRef{Project: "proj", Dataset: "ds"}, FriendlyName: "Événements Clients"}})
	seed.PutTableList("proj", "ds", []TableSummary{{Ref: TableRef{Project: "proj", Dataset: "ds", Table: "t1"}, FriendlyName: "Données Brutes", Type: TableTypeTable}})
	require.NoError(t, seed.Close())

	// Simulate a legacy v5 database by clearing friendly_lower and setting user_version = 5.
	dbPath := filepath.Join(cacheDir, DiskCacheFilename)
	rawDB, err := sql.Open(sqliteDriverName, dbPath)
	require.NoError(t, err)
	_, err = rawDB.ExecContext(t.Context(), `
		UPDATE project_cache SET friendly_lower = '';
		UPDATE dataset_list_entry_cache SET friendly_lower = '';
		UPDATE table_list_entry_cache SET friendly_lower = '';
		PRAGMA user_version = 5;
	`)
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	cold, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 3600,
	}, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	defer func() { _ = cold.Close() }()

	projHits := cold.SearchCached(SearchRequest{Query: "équipe", Kinds: []SearchObjectKind{SearchKindProject}, Limit: 10})
	assert.Len(t, projHits.Hits, 1)

	dsHits := cold.SearchCached(SearchRequest{Query: "proj.événements", Kinds: []SearchObjectKind{SearchKindDataset}, Limit: 10})
	assert.Len(t, dsHits.Hits, 1)

	tblHits := cold.SearchCached(SearchRequest{Query: "ds.données", Kinds: []SearchObjectKind{SearchKindTable}, Limit: 10})
	assert.Len(t, tblHits.Hits, 1)
}
