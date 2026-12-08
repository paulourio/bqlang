package catalog_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
)

type extMetaQueryPayload struct {
	Query              string `json:"query"`
	Location           string `json:"location"`
	MaximumBytesBilled string `json:"maximumBytesBilled"`
}

func decodeExtMetaQueryJob(r *http.Request) extMetaQueryPayload {
	var p extMetaQueryPayload
	_ = json.NewDecoder(r.Body).Decode(&p)

	return p
}

func extMetaWireRow(proj, ds, tbl, col, isPart, clusterPos any) map[string]any {
	return map[string]any{
		"f": []map[string]any{
			{"v": proj},
			{"v": ds},
			{"v": tbl},
			{"v": col},
			{"v": isPart},
			{"v": clusterPos},
		},
	}
}

func newExternalMetaTestStore(
	t *testing.T,
	serverURL, cacheDir string,
	extID, extPart string,
	apiEnabled bool,
	extraOpts ...catalog.StoreOption,
) *catalog.Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = apiEnabled
	opts.CacheDir = cacheDir
	opts.ExternalInfoSchemaColumnsID = extID
	opts.ExternalInfoSchemaColumnsPartition = extPart

	rest := catalog.NewRestClient(
		catalog.WithBaseURL(serverURL),
		catalog.WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
	)

	storeOpts := append([]catalog.StoreOption{catalog.WithRestClient(rest)}, extraOpts...)
	store, err := catalog.NewStore(opts, storeOpts...)
	require.NoError(t, err)

	return store
}

func TestExternalMetadataAuthoritativeViewResolutionAndDiskWarmLoad(t *testing.T) {
	t.Parallel()

	extRef := catalog.TableRef{Project: "meta-proj", Dataset: "meta_ds", Table: "columns_daily"}
	viewRef := catalog.TableRef{Project: "proj", Dataset: "views", Table: "v_transactions"}
	baseRef := catalog.TableRef{Project: "restricted-proj", Dataset: "core", Table: "transactions"}

	var (
		mu           sync.Mutex
		extQueries   []extMetaQueryPayload
		dryRunSQLs   []string
		baseGetCount atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// External metadata query endpoint (/projects/{p}/queries).
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries") {
			q := decodeExtMetaQueryJob(r)
			mu.Lock()
			extQueries = append(extQueries, q)
			mu.Unlock()

			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobComplete": true,
				"rows": []map[string]any{
					extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "txn_date", "YES", nil),
					extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "account_id", "NO", "2"),
					extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "tenant_id", "NO", "1"),
					// Trailing cluster key missing from view schema -> contiguous prefix stops after account_id.
					extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "internal_shard", "NO", "3"),
					extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "created_at", "NO", "4"),
				},
			})
			return
		}

		// Dry-run endpoint (/projects/{p}/jobs).
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs") {
			sqlText := decodeDryRunSQL(r)
			mu.Lock()
			dryRunSQLs = append(dryRunSQLs, sqlText)
			mu.Unlock()

			// Simulate transparent partitioning where EVERY temporal column reduces bytes:
			// Stage 3 binary search would have picked created_at (wrong!).
			if strings.Contains(sqlText, " WHERE ") {
				writeDryRunOK(w, 5*giB, baseRef)
				return
			}
			writeDryRunOK(w, 500*giB, baseRef)
			return
		}

		// tables.get for external metadata table/view (TIMESTAMP updated_at + location).
		if strings.HasSuffix(r.URL.Path, "/tables/columns_daily") {
			writeTableMetaJSON(w, &catalog.TableMeta{
				Ref:      extRef,
				Type:     catalog.TableTypeView,
				Location: "US",
				Schema: []catalog.ColumnMeta{
					{Name: "project_id", Type: "STRING"},
					{Name: "dataset_id", Type: "STRING"},
					{Name: "table_id", Type: "STRING"},
					{Name: "column_id", Type: "STRING"},
					{Name: "column_is_partitioning_column", Type: "STRING"},
					{Name: "column_clustering_ordinal_position", Type: "INT64"},
					{Name: "updated_at", Type: "TIMESTAMP"},
				},
			})
			return
		}

		// Authorized view base table -> 403 Forbidden.
		if strings.HasSuffix(r.URL.Path, "/tables/transactions") {
			baseGetCount.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error": {"code": 403, "message": "Access Denied"}}`))
			return
		}

		// Authorized view metadata.
		writeTableMetaJSON(w, &catalog.TableMeta{
			Ref:  viewRef,
			Type: catalog.TableTypeView,
			Schema: []catalog.ColumnMeta{
				{Name: "created_at", Type: "TIMESTAMP"},
				{Name: "updated_ts", Type: "TIMESTAMP"},
				{Name: "txn_date", Type: "DATE"},
				{Name: "tenant_id", Type: "STRING"},
				{Name: "account_id", Type: "INT64"},
			},
		})
	}))
	t.Cleanup(srv.Close)

	fixedNow := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	cacheDir := t.TempDir()

	store := newExternalMetaTestStore(
		t,
		srv.URL,
		cacheDir,
		extRef.FullName(),
		"updated_at",
		true,
		catalog.WithClock(func() time.Time { return fixedNow }),
		catalog.WithExternalMetadataMaxBytesBilled(2<<30),
	)

	meta, ok := store.WaitForViewPartition(t.Context(), viewRef, 5*time.Second)
	require.True(t, ok)
	require.NotNil(t, meta)

	require.NotNil(t, meta.EffectivePartitioning())
	assert.Equal(t, catalog.PartitionKindTime, meta.EffectivePartitioning().Kind)
	assert.Equal(t, "txn_date", meta.EffectivePartitioning().Field)
	assert.False(t, meta.EffectiveRequirePartitionFilter())
	assert.True(t, meta.PartitionProbed)
	assert.Equal(t, catalog.PartitionSourceExternal, meta.PartitionSource)
	require.NotNil(t, meta.Clustering)
	assert.Equal(t, []string{"tenant_id", "account_id"}, meta.Clustering.Fields)

	// Verify Stage 2a resolved directly from external metadata: 1 external query,
	// 1 Stage 1 dry-run, 0 Stage 2b base tables.get, 0 Stage 3 dry-runs.
	mu.Lock()
	require.Len(t, extQueries, 1)
	assert.Contains(t, extQueries[0].Query, "DATE(`updated_at`) = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)")
	assert.Contains(t, extQueries[0].Query, "`column_is_partitioning_column` = 'YES'")
	assert.Equal(t, "US", extQueries[0].Location)
	assert.Equal(t, "2147483648", extQueries[0].MaximumBytesBilled)
	require.Len(t, dryRunSQLs, 1, "Stage 3 binary search must not run when external metadata matches")
	mu.Unlock()
	assert.Equal(t, int32(0), baseGetCount.Load(), "Stage 2b tables.get must be skipped when external metadata matches")

	// Direct LookupExternalTableLayout returns full base layout.
	layout, found := store.LookupExternalTableLayout(baseRef)
	require.True(t, found)
	assert.Equal(t, "txn_date", layout.PartitionColumn)
	assert.Equal(t, []string{"tenant_id", "account_id", "internal_shard", "created_at"}, layout.Clustering)

	require.NoError(t, store.Close())

	// Warm restart: must load external metadata and view from SQLite with ZERO new queries or dry-runs.
	store2 := newExternalMetaTestStore(
		t,
		srv.URL,
		cacheDir,
		extRef.FullName(),
		"updated_at",
		true,
		catalog.WithClock(func() time.Time { return fixedNow }),
	)
	t.Cleanup(func() { _ = store2.Close() })

	require.Eventually(t, func() bool {
		l, foundLayout := store2.LookupExternalTableLayout(baseRef)
		return foundLayout && l.PartitionColumn == "txn_date"
	}, 3*time.Second, 10*time.Millisecond)

	reloaded, ok := store2.GetTable(viewRef)
	require.True(t, ok)
	assert.Equal(t, catalog.PartitionSourceExternal, reloaded.PartitionSource)
	assert.True(t, reloaded.IsPartitionColumn("txn_date"))
	require.NotNil(t, reloaded.Clustering)
	assert.Equal(t, []string{"tenant_id", "account_id"}, reloaded.Clustering.Fields)

	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	assert.Len(t, extQueries, 1, "warm restart must load external metadata from SQLite without re-querying BigQuery")
	assert.Len(t, dryRunSQLs, 1, "warm restart must not re-probe view already resolved from external metadata")
	mu.Unlock()
}

func TestExternalMetadataOverridesCachedHeuristicViaViewQueryAndStage1(t *testing.T) {
	t.Parallel()

	t.Run("fast View.Query upgrade with zero dry-runs", func(t *testing.T) {
		t.Parallel()

		extRef := catalog.TableRef{Project: "meta-proj", Dataset: "meta_ds", Table: "columns_daily"}
		viewRef := catalog.TableRef{Project: "proj", Dataset: "views", Table: "v_transparent"}
		baseRef := catalog.TableRef{Project: "restricted", Dataset: "raw", Table: "transparent_base"}

		var dryRunCount atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jobComplete": true,
					"rows": []map[string]any{
						extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "real_partition_dt", "YES", nil),
						extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "region_id", "NO", "1"),
					},
				})
				return
			}

			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs") {
				dryRunCount.Add(1)
				sqlText := decodeDryRunSQL(r)
				if strings.Contains(sqlText, " WHERE ") {
					// Every temporal column reduces bytes -> Stage 3 picks first column wrong_ts!
					writeDryRunOK(w, 2*giB, baseRef)
					return
				}
				writeDryRunOK(w, 250*giB, baseRef)
				return
			}

			if strings.HasSuffix(r.URL.Path, "/tables/transparent_base") {
				w.WriteHeader(http.StatusForbidden)
				return
			}

			if strings.HasSuffix(r.URL.Path, "/tables/columns_daily") {
				w.WriteHeader(http.StatusNotFound) // tests default column-name fallback too
				return
			}

			writeTableMetaJSON(w, &catalog.TableMeta{
				Ref:  viewRef,
				Type: catalog.TableTypeView,
				View: &catalog.ViewDefinition{
					Query: "SELECT wrong_ts, real_partition_dt, region_id FROM `restricted.raw.transparent_base`",
				},
				Schema: []catalog.ColumnMeta{
					{Name: "wrong_ts", Type: "TIMESTAMP"},
					{Name: "real_partition_dt", Type: "DATE"},
					{Name: "region_id", Type: "STRING"},
				},
			})
		}))
		t.Cleanup(srv.Close)

		fixedNow := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
		cacheDir := t.TempDir()

		// Store 1 (no external metadata): Stage 3 picks wrong_ts and writes to cache.db.
		store1 := newViewProbeTestStore(t, srv.URL, cacheDir, catalog.WithClock(func() time.Time { return fixedNow }))
		_, ok := store1.WaitForTable(t.Context(), viewRef, 3*time.Second)
		require.True(t, ok)

		heuristicMeta := waitUntilProbed(t, store1, viewRef)
		assert.True(t, heuristicMeta.IsPartitionColumn("wrong_ts"))
		assert.Equal(t, catalog.PartitionSourceHeuristic, heuristicMeta.PartitionSource)
		assert.Nil(t, heuristicMeta.Clustering)
		require.NoError(t, store1.Close())

		dryRunsBeforeUpgrade := dryRunCount.Load()

		// Store 2 (external metadata enabled): loads cached view from cache.db and
		// overrides wrong_ts -> real_partition_dt + clustering with ZERO additional dry-runs!
		store2 := newExternalMetaTestStore(
			t,
			srv.URL,
			cacheDir,
			extRef.FullName(),
			"updated_at",
			true,
			catalog.WithClock(func() time.Time { return fixedNow }),
		)
		t.Cleanup(func() { _ = store2.Close() })

		// Wait for external metadata cold load.
		require.Eventually(t, func() bool {
			_, loaded := store2.LookupExternalTableLayout(baseRef)
			return loaded
		}, 3*time.Second, 10*time.Millisecond)

		upgraded, ok := store2.GetTable(viewRef)
		require.True(t, ok)
		require.NotNil(t, upgraded.EffectivePartitioning())
		assert.Equal(t, "real_partition_dt", upgraded.EffectivePartitioning().Field)
		assert.False(t, upgraded.IsPartitionColumn("wrong_ts"))
		assert.Equal(t, catalog.PartitionSourceExternal, upgraded.PartitionSource)
		require.NotNil(t, upgraded.Clustering)
		assert.Equal(t, []string{"region_id"}, upgraded.Clustering.Fields)

		time.Sleep(100 * time.Millisecond)
		assert.Equal(t, dryRunsBeforeUpgrade, dryRunCount.Load(), "View.Query match must upgrade cached heuristic without dry-runs")
	})

	t.Run("opaque view without View.Query upgrades via Stage 1 ReferencedTables", func(t *testing.T) {
		t.Parallel()

		extRef := catalog.TableRef{Project: "meta-proj", Dataset: "meta_ds", Table: "columns_daily"}
		viewRef := catalog.TableRef{Project: "proj", Dataset: "views", Table: "v_opaque"}
		baseRef := catalog.TableRef{Project: "restricted", Dataset: "raw", Table: "opaque_base"}

		var dryRunCount atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jobComplete": true,
					"rows": []map[string]any{
						// Authoritatively clustered-only (unpartitioned!): must clear wrong heuristic partition!
						extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "customer_id", "NO", "1"),
					},
				})
				return
			}

			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs") {
				dryRunCount.Add(1)
				sqlText := decodeDryRunSQL(r)
				if strings.Contains(sqlText, " WHERE ") {
					writeDryRunOK(w, 2*giB, baseRef)
					return
				}
				writeDryRunOK(w, 250*giB, baseRef)
				return
			}

			if strings.HasSuffix(r.URL.Path, "/tables/opaque_base") {
				w.WriteHeader(http.StatusForbidden)
				return
			}

			if strings.HasSuffix(r.URL.Path, "/tables/columns_daily") {
				w.WriteHeader(http.StatusNotFound)
				return
			}

			// Note: no View.Query on the view metadata.
			writeTableMetaJSON(w, &catalog.TableMeta{
				Ref:  viewRef,
				Type: catalog.TableTypeView,
				Schema: []catalog.ColumnMeta{
					{Name: "wrong_dt", Type: "DATE"},
					{Name: "customer_id", Type: "STRING"},
				},
			})
		}))
		t.Cleanup(srv.Close)

		fixedNow := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
		cacheDir := t.TempDir()

		// Store 1 (no external metadata): Stage 3 picks wrong_dt.
		store1 := newViewProbeTestStore(t, srv.URL, cacheDir, catalog.WithClock(func() time.Time { return fixedNow }))
		_, ok := store1.WaitForTable(t.Context(), viewRef, 3*time.Second)
		require.True(t, ok)

		heuristicMeta := waitUntilProbed(t, store1, viewRef)
		assert.True(t, heuristicMeta.IsPartitionColumn("wrong_dt"))
		require.NoError(t, store1.Close())

		// Store 2 (external metadata enabled): upgrades opaque view via Stage 1 ReferencedTables,
		// clearing wrong_dt and applying customer_id clustering.
		updates := make(chan catalog.TableRef, 8)
		store2 := newExternalMetaTestStore(
			t,
			srv.URL,
			cacheDir,
			extRef.FullName(),
			"updated_at",
			true,
			catalog.WithClock(func() time.Time { return fixedNow }),
			catalog.WithOnUpdate(func(ref catalog.TableRef) { updates <- ref }),
		)
		t.Cleanup(func() { _ = store2.Close() })

		upgraded, ok := store2.WaitForViewPartition(t.Context(), viewRef, 5*time.Second)
		require.True(t, ok)
		assert.Equal(t, catalog.PartitionSourceExternal, upgraded.PartitionSource)
		assert.Nil(t, upgraded.EffectivePartitioning(), "authoritative clustered-only table must clear wrong heuristic partition")
		require.NotNil(t, upgraded.Clustering)
		assert.Equal(t, []string{"customer_id"}, upgraded.Clustering.Fields)

		require.Eventually(t, func() bool {
			return len(updates) >= 1
		}, 3*time.Second, 10*time.Millisecond)
	})
}

func TestExternalMetadataStandardInfoSchemaColumnsDateFallbackAndPagination(t *testing.T) {
	t.Parallel()

	extRef := catalog.TableRef{Project: "meta-proj", Dataset: "meta_ds", Table: "info_cols"}
	viewRef := catalog.TableRef{Project: "proj", Dataset: "views", Table: "v_range"}
	baseRef := catalog.TableRef{Project: "raw-proj", Dataset: "raw_ds", Table: "range_tbl"}

	var (
		mu       sync.Mutex
		queries  []string
		pollHits atomic.Int32
		pageHits atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// POST /queries
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries") {
			q := decodeExtMetaQueryJob(r)
			mu.Lock()
			queries = append(queries, q.Query)
			mu.Unlock()

			// INTERVAL 1 DAY returns 0 rows -> triggers INTERVAL 2 DAY fallback.
			if strings.Contains(q.Query, "INTERVAL 1 DAY") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jobComplete": true,
					"rows":        []any{},
				})
				return
			}

			// INTERVAL 2 DAY starts incomplete (tests polling + pagination).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobComplete": false,
				"jobReference": map[string]any{
					"projectId": "proj",
					"jobId":     "ext-job-42",
					"location":  "EU",
				},
			})
			return
		}

		// GET /queries/ext-job-42 (poll + page 2).
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/queries/ext-job-42") {
			if r.URL.Query().Get("pageToken") == "p2" {
				pageHits.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jobComplete": true,
					"rows": []map[string]any{
						extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "org_id", "false", "1"),
					},
				})
				return
			}

			pollHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobComplete": true,
				"pageToken":   "p2",
				"jobReference": map[string]any{
					"projectId": "proj",
					"jobId":     "ext-job-42",
					"location":  "EU",
				},
				"rows": []map[string]any{
					// Column is BOTH range partition AND cluster key #2.
					extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "bucket_id", "true", "2"),
				},
			})
			return
		}

		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs") {
			writeDryRunOK(w, 10*giB, baseRef)
			return
		}

		// External view uses standard INFORMATION_SCHEMA.COLUMNS column names + DATE partition + BOOL flag.
		if strings.HasSuffix(r.URL.Path, "/tables/info_cols") {
			writeTableMetaJSON(w, &catalog.TableMeta{
				Ref:      extRef,
				Type:     catalog.TableTypeView,
				Location: "EU",
				Schema: []catalog.ColumnMeta{
					{Name: "table_catalog", Type: "STRING"},
					{Name: "table_schema", Type: "STRING"},
					{Name: "table_name", Type: "STRING"},
					{Name: "column_name", Type: "STRING"},
					{Name: "is_partitioning_column", Type: "BOOL"},
					{Name: "clustering_ordinal_position", Type: "INT64"},
					{Name: "snapshot_date", Type: "DATE"},
				},
			})
			return
		}

		writeTableMetaJSON(w, &catalog.TableMeta{
			Ref:  viewRef,
			Type: catalog.TableTypeView,
			Schema: []catalog.ColumnMeta{
				{Name: "org_id", Type: "STRING"},
				{Name: "bucket_id", Type: "INT64"},
			},
		})
	}))
	t.Cleanup(srv.Close)

	store := newExternalMetaTestStore(t, srv.URL, t.TempDir(), extRef.FullName(), "snapshot_date", true)
	t.Cleanup(func() { _ = store.Close() })

	meta, ok := store.WaitForViewPartition(t.Context(), viewRef, 5*time.Second)
	require.True(t, ok)
	require.NotNil(t, meta.EffectivePartitioning())
	assert.Equal(t, catalog.PartitionKindRange, meta.EffectivePartitioning().Kind)
	assert.Equal(t, "bucket_id", meta.EffectivePartitioning().Field)
	require.NotNil(t, meta.Clustering)
	assert.Equal(t, []string{"org_id", "bucket_id"}, meta.Clustering.Fields)
	assert.Equal(t, catalog.PartitionSourceExternal, meta.PartitionSource)

	mu.Lock()
	require.Len(t, queries, 2)
	assert.Contains(t, queries[0], "`snapshot_date` = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)")
	assert.NotContains(t, queries[0], "DATE(`snapshot_date`)")
	assert.Contains(t, queries[0], "`is_partitioning_column` = TRUE")
	assert.Contains(t, queries[1], "`snapshot_date` = DATE_SUB(CURRENT_DATE(), INTERVAL 2 DAY)")
	mu.Unlock()
	assert.Equal(t, int32(1), pollHits.Load())
	assert.Equal(t, int32(1), pageHits.Load())
}

func TestExternalMetadataRequirePartitionFilterPreservedAndClusteringAdded(t *testing.T) {
	t.Parallel()

	extRef := catalog.TableRef{Project: "meta-proj", Dataset: "meta_ds", Table: "cols"}
	viewRef := catalog.TableRef{Project: "proj", Dataset: "views", Table: "v_req"}
	baseRef := catalog.TableRef{Project: "restricted", Dataset: "core", Table: "events_req"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobComplete": true,
				"rows": []map[string]any{
					extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "event_date", "YES", nil),
					extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "user_id", "NO", "1"),
				},
			})
			return
		}

		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error": {"code": 400, "message": "Cannot query over table 'restricted.core.events_req' without a filter over column(s) 'event_date' that can be used for partition elimination"}}`))
			return
		}

		if strings.HasSuffix(r.URL.Path, "/tables/cols") {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		writeTableMetaJSON(w, &catalog.TableMeta{
			Ref:  viewRef,
			Type: catalog.TableTypeView,
			Schema: []catalog.ColumnMeta{
				{Name: "event_date", Type: "DATE"},
				{Name: "user_id", Type: "STRING"},
			},
		})
	}))
	t.Cleanup(srv.Close)

	store := newExternalMetaTestStore(t, srv.URL, t.TempDir(), extRef.FullName(), "updated_at", true)
	t.Cleanup(func() { _ = store.Close() })

	meta, ok := store.WaitForViewPartition(t.Context(), viewRef, 5*time.Second)
	require.True(t, ok)
	require.NotNil(t, meta.EffectivePartitioning())
	assert.Equal(t, "event_date", meta.EffectivePartitioning().Field)
	assert.True(t, meta.EffectiveRequirePartitionFilter(), "require_partition_filter=true must be preserved")
	require.NotNil(t, meta.Clustering)
	assert.Equal(t, []string{"user_id"}, meta.Clustering.Fields)
	assert.Equal(t, catalog.PartitionSourceExternal, meta.PartitionSource)
}

func TestExternalMetadataRefreshAllOfflineAndFailureRetry(t *testing.T) {
	t.Parallel()

	extRef := catalog.TableRef{Project: "meta-proj", Dataset: "meta_ds", Table: "cols"}
	viewRef := catalog.TableRef{Project: "proj", Dataset: "views", Table: "v_refresh"}
	baseRef := catalog.TableRef{Project: "restricted", Dataset: "core", Table: "base_refresh"}

	var queryCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries") {
			n := queryCount.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error": {"code": 503, "message": "temporary outage"}}`))
				return
			}

			col := "dt_v1"
			if n >= 3 {
				col = "dt_v2"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobComplete": true,
				"rows": []map[string]any{
					extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, col, "YES", nil),
				},
			})
			return
		}

		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs") {
			writeDryRunOK(w, 10*giB, baseRef)
			return
		}

		if strings.HasSuffix(r.URL.Path, "/tables/cols") || strings.HasSuffix(r.URL.Path, "/tables/base_refresh") {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		writeTableMetaJSON(w, &catalog.TableMeta{
			Ref:  viewRef,
			Type: catalog.TableTypeView,
			View: &catalog.ViewDefinition{
				Query: "SELECT dt_v1, dt_v2 FROM `restricted.core.base_refresh`",
			},
			Schema: []catalog.ColumnMeta{
				{Name: "dt_v1", Type: "DATE"},
				{Name: "dt_v2", Type: "DATE"},
			},
		})
	}))
	t.Cleanup(srv.Close)

	fixedNow := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	cacheDir := t.TempDir()

	store := newExternalMetaTestStore(
		t,
		srv.URL,
		cacheDir,
		extRef.FullName(),
		"updated_at",
		true,
		catalog.WithClock(func() time.Time { return fixedNow }),
	)

	// Wait for first failed attempt (503).
	require.Eventually(t, func() bool {
		return queryCount.Load() == 1
	}, 3*time.Second, 10*time.Millisecond)

	// ClearNegativeCache triggers immediate retry -> succeeds with dt_v1.
	store.ClearNegativeCache()
	require.Eventually(t, func() bool {
		l, ok := store.LookupExternalTableLayout(baseRef)
		return ok && l.PartitionColumn == "dt_v1"
	}, 3*time.Second, 10*time.Millisecond)

	meta, ok := store.WaitForViewPartition(t.Context(), viewRef, 5*time.Second)
	require.True(t, ok)
	assert.True(t, meta.IsPartitionColumn("dt_v1"))

	// RefreshAll marks external metadata stale without immediate network call;
	// next lookup reloads dt_v2 from BigQuery and updates the view.
	store.RefreshAll()
	assert.Equal(t, int32(2), queryCount.Load(), "RefreshAll itself must not issue network queries")

	_, _ = store.GetTable(viewRef)
	require.Eventually(t, func() bool {
		l, ok := store.LookupExternalTableLayout(baseRef)
		return ok && l.PartitionColumn == "dt_v2"
	}, 3*time.Second, 10*time.Millisecond)

	require.Eventually(t, func() bool {
		m, ok := store.GetTable(viewRef)
		return ok && m.IsPartitionColumn("dt_v2")
	}, 3*time.Second, 10*time.Millisecond)

	require.NoError(t, store.Close())

	// Offline Store reads dt_v2 from cache.db with zero network requests.
	beforeOffline := queryCount.Load()
	offlineStore := newExternalMetaTestStore(
		t,
		srv.URL,
		cacheDir,
		extRef.FullName(),
		"updated_at",
		false,
		catalog.WithClock(func() time.Time { return fixedNow }),
	)
	t.Cleanup(func() { _ = offlineStore.Close() })

	require.Eventually(t, func() bool {
		l, ok := offlineStore.LookupExternalTableLayout(baseRef)
		return ok && l.PartitionColumn == "dt_v2"
	}, 3*time.Second, 10*time.Millisecond)
	assert.Equal(t, beforeOffline, queryCount.Load())
}

func TestExternalMetadataConcurrentAccessDuringColdLoad(t *testing.T) {
	t.Parallel()

	extRef := catalog.TableRef{Project: "meta-proj", Dataset: "meta_ds", Table: "cols"}
	viewRef := catalog.TableRef{Project: "proj", Dataset: "views", Table: "v_race"}
	baseRef := catalog.TableRef{Project: "restricted", Dataset: "core", Table: "race_base"}

	releaseExt := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries") {
			<-releaseExt
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobComplete": true,
				"rows": []map[string]any{
					extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "event_date", "YES", nil),
					extMetaWireRow(baseRef.Project, baseRef.Dataset, baseRef.Table, "org_id", "NO", "1"),
				},
			})
			return
		}

		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs") {
			writeDryRunOK(w, 200*giB, baseRef)
			return
		}

		if strings.HasSuffix(r.URL.Path, "/tables/cols") || strings.HasSuffix(r.URL.Path, "/tables/race_base") {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		writeTableMetaJSON(w, &catalog.TableMeta{
			Ref:  viewRef,
			Type: catalog.TableTypeView,
			Schema: []catalog.ColumnMeta{
				{Name: "event_date", Type: "DATE"},
				{Name: "org_id", Type: "STRING"},
			},
		})
	}))
	t.Cleanup(srv.Close)

	store := newExternalMetaTestStore(t, srv.URL, t.TempDir(), extRef.FullName(), "updated_at", true)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			meta, ok := store.WaitForViewPartition(t.Context(), viewRef, 5*time.Second)
			if ok && meta != nil {
				_ = meta.EffectivePartitioning()
				_ = meta.Clustering
			}
		})
	}

	time.Sleep(40 * time.Millisecond)
	close(releaseExt)
	wg.Wait()

	finalMeta, ok := store.GetTable(viewRef)
	require.True(t, ok)
	assert.Equal(t, catalog.PartitionSourceExternal, finalMeta.PartitionSource)
	assert.True(t, finalMeta.IsPartitionColumn("event_date"))
	require.NotNil(t, finalMeta.Clustering)
	assert.Equal(t, []string{"org_id"}, finalMeta.Clustering.Fields)

	require.NoError(t, store.Close())
}

func TestExternalMetadataMultiTableViewAbsentFallthroughAndSourceKeyIsolation(t *testing.T) {
	t.Parallel()

	extRef1 := catalog.TableRef{Project: "meta-proj", Dataset: "meta_ds", Table: "cols_a"}
	extRef2 := catalog.TableRef{Project: "meta-proj", Dataset: "meta_ds", Table: "cols_b"}
	unionView := catalog.TableRef{Project: "proj", Dataset: "views", Table: "v_union"}
	absentView := catalog.TableRef{Project: "proj", Dataset: "views", Table: "v_absent"}
	base1 := catalog.TableRef{Project: "restricted", Dataset: "core", Table: "part_a"}
	base2 := catalog.TableRef{Project: "restricted", Dataset: "core", Table: "part_b"}
	otherBase := catalog.TableRef{Project: "restricted", Dataset: "core", Table: "unlisted_tbl"}

	var (
		extQueryCount   atomic.Int32
		absentDryRunCnt atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries") {
			extQueryCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobComplete": true,
				"rows": []map[string]any{
					extMetaWireRow(base1.Project, base1.Dataset, base1.Table, "event_date", "YES", nil),
					extMetaWireRow(base1.Project, base1.Dataset, base1.Table, "tenant_id", "NO", "1"),
					extMetaWireRow(base2.Project, base2.Dataset, base2.Table, "event_date", "YES", nil),
					extMetaWireRow(base2.Project, base2.Dataset, base2.Table, "tenant_id", "NO", "1"),
				},
			})
			return
		}

		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs") {
			sqlText := decodeDryRunSQL(r)
			if strings.Contains(sqlText, "`v_union`") {
				writeDryRunOK(w, 200*giB, base1, base2)
				return
			}
			absentDryRunCnt.Add(1)
			// Small table (< 100 GiB) -> Stage 3 skips and marks PartitionProbed = true.
			writeDryRunOK(w, 1*giB, otherBase)
			return
		}

		if strings.HasSuffix(r.URL.Path, "/tables/v_union") {
			writeTableMetaJSON(w, &catalog.TableMeta{
				Ref:  unionView,
				Type: catalog.TableTypeView,
				Schema: []catalog.ColumnMeta{
					{Name: "event_date", Type: "DATE"},
					{Name: "tenant_id", Type: "STRING"},
				},
			})
			return
		}

		if strings.HasSuffix(r.URL.Path, "/tables/v_absent") {
			writeTableMetaJSON(w, &catalog.TableMeta{
				Ref:  absentView,
				Type: catalog.TableTypeView,
				Schema: []catalog.ColumnMeta{
					{Name: "event_date", Type: "DATE"},
				},
			})
			return
		}

		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)

	fixedNow := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	cacheDir := t.TempDir()

	store := newExternalMetaTestStore(
		t,
		srv.URL,
		cacheDir,
		extRef1.FullName(),
		"updated_at",
		true,
		catalog.WithClock(func() time.Time { return fixedNow }),
	)

	// Multi-table UNION view agreeing on event_date gets partition only (no clustering).
	uMeta, ok := store.WaitForViewPartition(t.Context(), unionView, 5*time.Second)
	require.True(t, ok)
	assert.Equal(t, catalog.PartitionSourceExternal, uMeta.PartitionSource)
	assert.True(t, uMeta.IsPartitionColumn("event_date"))
	assert.Nil(t, uMeta.Clustering, "multi-table views must omit clustering")

	// View absent from external metadata falls through and is not re-probed repeatedly.
	aMeta, ok := store.WaitForViewPartition(t.Context(), absentView, 5*time.Second)
	require.True(t, ok)
	assert.True(t, aMeta.PartitionProbed)
	assert.Nil(t, aMeta.EffectivePartitioning())
	assert.Equal(t, int32(1), absentDryRunCnt.Load())

	_, _ = store.GetTable(absentView)
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, int32(1), absentDryRunCnt.Load(), "absent view marked checked must not re-probe")
	assert.Equal(t, int32(1), extQueryCount.Load())
	require.NoError(t, store.Close())

	// Switching external_information_schema_columns_id uses a distinct source_key in cache.db.
	store2 := newExternalMetaTestStore(
		t,
		srv.URL,
		cacheDir,
		extRef2.FullName(),
		"updated_at",
		true,
		catalog.WithClock(func() time.Time { return fixedNow }),
	)
	t.Cleanup(func() { _ = store2.Close() })

	require.Eventually(t, func() bool {
		return extQueryCount.Load() == 2
	}, 3*time.Second, 10*time.Millisecond)
}
