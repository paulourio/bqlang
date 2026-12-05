package catalog_test

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestStoreSearchCachedTablesAcrossSources(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	cacheDir := t.TempDir()

	// Seed a cold disk cache (both table_cache and table_list_cache) using a
	// first Store, then close it so a second Store reads those entries from disk.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/proj_disk/datasets/ds_disk/tables/name_disk":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tableReference": map[string]string{
					"projectId": "proj_disk",
					"datasetId": "ds_disk",
					"tableId":   "name_disk",
				},
				"type":         "VIEW",
				"friendlyName": "Disk view",
				"schema":       map[string]any{"fields": []map[string]string{{"name": "id", "type": "INT64"}}},
			})
		case "/projects/proj_expired/datasets/ds_old/tables/name_expired":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tableReference": map[string]string{
					"projectId": "proj_expired",
					"datasetId": "ds_old",
					"tableId":   "name_expired",
				},
				"type":   "TABLE",
				"schema": map[string]any{"fields": []map[string]string{{"name": "id", "type": "INT64"}}},
			})
		case "/projects/proj_ext/datasets/ds_ext/tables/name_extended":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tableReference": map[string]string{
					"projectId": "proj_ext",
					"datasetId": "ds_ext",
					"tableId":   "name_extended",
				},
				"type":   "TABLE",
				"schema": map[string]any{"fields": []map[string]string{{"name": "id", "type": "INT64"}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	seedClock := now.Add(-2 * time.Hour)
	seedOpts := bqconfig.DefaultLSPOptions()
	seedOpts.BigQueryAPIEnabled = true
	seedOpts.CacheDir = cacheDir
	seedOpts.CacheTTLSeconds = 3600 // 1h default
	seedOpts.ProjectCacheTTLSeconds = map[string]int{
		"proj_disk": 86400,
		"proj_ext":  86400,
	}

	seedStore, err := catalog.NewStore(
		seedOpts,
		catalog.WithClock(func() time.Time { return seedClock }),
		catalog.WithRestClient(catalog.NewRestClient(
			catalog.WithBaseURL(srv.URL),
			catalog.WithHTTPClient(srv.Client()),
			catalog.WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)

	_, ok := seedStore.WaitForTable(t.Context(), catalog.TableRef{Project: "proj_disk", Dataset: "ds_disk", Table: "name_disk"}, 2*time.Second)
	require.True(t, ok)
	_, ok = seedStore.WaitForTable(t.Context(), catalog.TableRef{Project: "proj_expired", Dataset: "ds_old", Table: "name_expired"}, 2*time.Second)
	require.True(t, ok)
	_, ok = seedStore.WaitForTable(t.Context(), catalog.TableRef{Project: "proj_ext", Dataset: "ds_ext", Table: "name_extended"}, 2*time.Second)
	require.True(t, ok)

	seedStore.PutTableList("proj_disk", "ds_listed", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "proj_disk", Dataset: "ds_listed", Table: "name_listed"}, Type: catalog.TableTypeTable},
		{Ref: catalog.TableRef{Project: "proj_disk", Dataset: "ds_listed", Table: "daily_name"}, Type: catalog.TableTypeTable},
		{Ref: catalog.TableRef{Project: "proj_disk", Dataset: "ds_listed", Table: "rename_log"}, Type: catalog.TableTypeTable},
	})
	// Temporary (_-prefixed) dataset must never leak into search results.
	seedStore.PutTableList("proj_disk", "_temp_ds", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "proj_disk", Dataset: "_temp_ds", Table: "name_temp"}, Type: catalog.TableTypeTable},
	})
	require.NoError(t, seedStore.Close())

	// Re-open with cold memory at `now`: proj_expired is 2h old (> 1h TTL),
	// while proj_disk and proj_ext have 24h TTLs and remain valid.
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = cacheDir
	opts.CacheTTLSeconds = 3600
	opts.ProjectCacheTTLSeconds = map[string]int{
		"proj_disk": 86400,
		"proj_ext":  86400,
	}

	store, err := catalog.NewStore(opts, catalog.WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Add an in-memory static table and an in-memory table list.
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj_mem", Dataset: "ds_mem", Table: "name"},
		Type: catalog.TableTypeTable,
	})
	store.PutTableList("proj_mem", "ds_extra", []catalog.TableSummary{
		{Ref: catalog.TableRef{Table: "name_another"}, Type: catalog.TableTypeTable},
	})

	// Empty query and non-positive limit return nil.
	assert.Nil(t, store.SearchCachedTables("", 10))
	assert.Nil(t, store.SearchCachedTables("   ", 10))
	assert.Nil(t, store.SearchCachedTables("name", 0))
	assert.Nil(t, store.SearchCachedTables("name", -5))

	// Case-insensitive search across all cached projects/datasets ranks:
	// exact -> prefix -> word boundary -> general substring.
	got := store.SearchCachedTables("NaMe", 20)
	fullNames := make([]string, 0, len(got))
	for _, ts := range got {
		fullNames = append(fullNames, ts.Ref.FullName())
	}

	assert.Equal(t, []string{
		"proj_mem.ds_mem.name",            // exact (tier 0)
		"proj_mem.ds_extra.name_another",  // prefix (tier 1)
		"proj_disk.ds_disk.name_disk",     // prefix (tier 1, disk table_cache)
		"proj_ext.ds_ext.name_extended",   // prefix (tier 1, extended TTL)
		"proj_disk.ds_listed.name_listed", // prefix (tier 1, disk table_list_entry_cache)
		"proj_disk.ds_listed.daily_name",  // word boundary (tier 2)
		"proj_disk.ds_listed.rename_log",  // substring (tier 3)
	}, fullNames)

	// Single-character queries only return prefix matches, not substring matches.
	single := store.SearchCachedTables("n", 20)
	singleNames := make([]string, 0, len(single))
	for _, ts := range single {
		singleNames = append(singleNames, ts.Ref.FullName())
	}
	assert.Contains(t, singleNames, "proj_mem.ds_mem.name")
	assert.Contains(t, singleNames, "proj_disk.ds_disk.name_disk")
	assert.NotContains(t, singleNames, "proj_disk.ds_listed.daily_name")
	assert.NotContains(t, singleNames, "proj_disk.ds_listed.rename_log")

	// Clearing a dataset via PutTableList removes it from both memory and disk search.
	store.PutTableList("proj_disk", "ds_listed", nil)
	afterClear := store.SearchCachedTables("name", 20)
	for _, ts := range afterClear {
		assert.NotEqual(t, "ds_listed", ts.Ref.Dataset)
	}
}

func TestStoreSearchCachedTablesRefreshAllDropsStaleListEntries(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := catalog.NewStore(opts, catalog.WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTableList("proj_a", "ds_a", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "proj_a", Dataset: "ds_a", Table: "orders_daily"}, Type: catalog.TableTypeTable},
	})
	require.Len(t, store.SearchCachedTables("orders", 10), 1)

	now = now.Add(time.Second)
	store.RefreshAll()

	assert.Empty(t, store.SearchCachedTables("orders", 10), "RefreshAll must stop serving stale table list entries")

	// SearchCached uses SWR retention and continues returning the entry marked Stale: true.
	swr := store.SearchCached(catalog.SearchRequest{Query: "orders", Limit: 10})
	require.Len(t, swr.Hits, 1)
	assert.Equal(t, "orders_daily", swr.Hits[0].Name)
	assert.True(t, swr.Hits[0].Stale, "SearchCached must mark pre-RefreshAll hits Stale while still serving them")
}

func TestSearchCachedSWRRetentionMultiKindAndQualifiedLookup(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)
	cacheDir := t.TempDir()

	// Seed cold disk cache at T0 (1h CacheTTLSeconds, 30d RetentionTTL).
	seedOpts := bqconfig.DefaultLSPOptions()
	seedOpts.CacheDir = cacheDir
	seedOpts.CacheTTLSeconds = 3600

	seedStore, err := catalog.NewStore(seedOpts, catalog.WithClock(func() time.Time { return now }))
	require.NoError(t, err)

	seedStore.PutProjects([]catalog.ProjectSummary{
		{ID: "corp-analytics", FriendlyName: "Corp Analytics"},
		{ID: "example.com:corp-fin", FriendlyName: "Finance Domain"},
	})
	seedStore.PutDatasetList("corp-analytics", []catalog.DatasetSummary{
		{Ref: catalog.DatasetRef{Project: "corp-analytics", Dataset: "sales"}, FriendlyName: "Sales Core", Location: "US", Type: "DEFAULT"},
	})
	seedStore.PutDatasetList("example.com:corp-fin", []catalog.DatasetSummary{
		{Ref: catalog.DatasetRef{Project: "example.com:corp-fin", Dataset: "finance"}, Location: "EU", Type: "DEFAULT"},
	})
	seedStore.PutTableList("corp-analytics", "sales", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "corp-analytics", Dataset: "sales", Table: "orders_clone"}, Type: catalog.TableTypeClone},
	})
	seedStore.PutTableList("example.com:corp-fin", "finance", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "example.com:corp-fin", Dataset: "finance", Table: "ledger_entries"}, Type: catalog.TableTypeTable},
	})
	require.NoError(t, seedStore.Close())

	// Re-open 5 days later (> 1h CacheTTLSeconds, < 30d RetentionTTL) with cold memory.
	later := now.Add(5 * 24 * time.Hour)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = cacheDir
	opts.CacheTTLSeconds = 3600

	store, err := catalog.NewStore(opts, catalog.WithClock(func() time.Time { return later }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// ListProjects includes project_cache entries across restarts.
	assert.Contains(t, store.ListProjects(), "corp-analytics")
	assert.Contains(t, store.ListProjects(), "example.com:corp-fin")

	// SearchCachedTables drops entries past 1h CacheTTLSeconds, while SearchCached serves them Stale: true.
	assert.Empty(t, store.SearchCachedTables("orders_clone", 10))

	staleRes := store.SearchCached(catalog.SearchRequest{Query: "orders_clone"})
	require.Len(t, staleRes.Hits, 1)
	assert.Equal(t, catalog.SearchKindTable, staleRes.Hits[0].Kind)
	assert.Equal(t, catalog.TableTypeClone, staleRes.Hits[0].TableType)
	assert.True(t, staleRes.Hits[0].Stale)
	assert.Equal(t, catalog.SearchSourceDiskCache, staleRes.Hits[0].Source)

	// Project & dataset hits from disk cache.
	projHits := store.SearchCached(catalog.SearchRequest{Query: "corp-anal", Kinds: []catalog.SearchObjectKind{catalog.SearchKindProject}})
	require.Len(t, projHits.Hits, 1)
	assert.Equal(t, "corp-analytics", projHits.Hits[0].Project)
	assert.Equal(t, "Corp Analytics", projHits.Hits[0].FriendlyName)

	dsHits := store.SearchCached(catalog.SearchRequest{Query: "sales", Kinds: []catalog.SearchObjectKind{catalog.SearchKindDataset}})
	require.Len(t, dsHits.Hits, 1)
	assert.Equal(t, "US", dsHits.Hits[0].Location)

	// 2-segment qualified dataset.table lookup and trailing dot.
	q2 := store.SearchCached(catalog.SearchRequest{Query: "sales.ord"})
	require.Len(t, q2.Hits, 1)
	assert.Equal(t, "orders_clone", q2.Hits[0].Name)

	q2Trail := store.SearchCached(catalog.SearchRequest{Query: "sales."})
	require.Len(t, q2Trail.Hits, 1)
	assert.Equal(t, "orders_clone", q2Trail.Hits[0].Name)

	// 3-segment domain-scoped project.dataset.table lookup.
	q3 := store.SearchCached(catalog.SearchRequest{Query: "example.com:corp-fin.finance.ledger"})
	require.Len(t, q3.Hits, 1)
	assert.Equal(t, "example.com:corp-fin", q3.Hits[0].Project)
	assert.Equal(t, "finance", q3.Hits[0].Dataset)
	assert.Equal(t, "ledger_entries", q3.Hits[0].Name)

	// Opportunistic in-memory routine and model hits (memory-only in v1).
	store.PutRoutine(&catalog.RoutineMeta{
		Ref:         catalog.TableRef{Project: "corp-analytics", Dataset: "sales", Table: "orders_proc"},
		RoutineType: "PROCEDURE",
	})
	store.PutModel(&catalog.ModelMeta{
		Ref:       catalog.TableRef{Project: "corp-analytics", Dataset: "sales", Table: "orders_forecast"},
		ModelType: "LINEAR_REGRESSION",
	})

	routineHits := store.SearchCached(catalog.SearchRequest{Query: "orders_proc", Kinds: []catalog.SearchObjectKind{catalog.SearchKindRoutine}})
	require.Len(t, routineHits.Hits, 1)
	assert.Equal(t, "PROCEDURE", routineHits.Hits[0].RoutineType)
	assert.Equal(t, catalog.SearchSourceMemory, routineHits.Hits[0].Source)

	modelHits := store.SearchCached(catalog.SearchRequest{Query: "orders_fore", Kinds: []catalog.SearchObjectKind{catalog.SearchKindModel}})
	require.Len(t, modelHits.Hits, 1)
	assert.Equal(t, "LINEAR_REGRESSION", modelHits.Hits[0].ModelType)
	assert.Equal(t, catalog.SearchSourceMemory, modelHits.Hits[0].Source)
}

func TestSearchCachedInSQLShardCollapsingAndNewestShard(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)
	cacheDir := t.TempDir()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = cacheDir
	opts.CacheTTLSeconds = 3600

	seed, err := catalog.NewStore(opts, catalog.WithClock(func() time.Time { return now }))
	require.NoError(t, err)

	// Seed 1,500 daily shards (> maxDiskSearchRows = 1,024) plus 3 plain tables.
	// In-SQL GROUP BY must collapse shards before LIMIT so plain tables are never hidden.
	const shardCount = 1500
	startDay := time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)
	tables := make([]catalog.TableSummary, 0, shardCount+3)
	var newestShard string
	for i := range shardCount {
		day := startDay.AddDate(0, 0, i).Format("20060102")
		name := "events_" + day
		newestShard = name
		tables = append(tables, catalog.TableSummary{
			Ref:  catalog.TableRef{Project: "p-shards", Dataset: "analytics", Table: name},
			Type: catalog.TableTypeTable,
		})
	}
	tables = append(tables,
		catalog.TableSummary{Ref: catalog.TableRef{Project: "p-shards", Dataset: "analytics", Table: "events_alpha"}, Type: catalog.TableTypeTable},
		catalog.TableSummary{Ref: catalog.TableRef{Project: "p-shards", Dataset: "analytics", Table: "events_beta"}, Type: catalog.TableTypeView},
		catalog.TableSummary{Ref: catalog.TableRef{Project: "p-shards", Dataset: "analytics", Table: "events_gamma"}, Type: catalog.TableTypeTable},
	)

	seed.PutTableList("p-shards", "analytics", tables)
	require.NoError(t, seed.Close())

	cold, err := catalog.NewStore(opts, catalog.WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cold.Close() })

	// Default search collapses 1,500 shards into 1 ShardGroup + 3 plain tables.
	collapsed := cold.SearchCached(catalog.SearchRequest{Query: "events", Limit: 50})
	require.Len(t, collapsed.Hits, 4)

	var (
		gotGroup *catalog.SearchHit
		plain    []string
	)
	for i := range collapsed.Hits {
		h := &collapsed.Hits[i]
		if h.Kind == catalog.SearchKindShardGroup {
			gotGroup = h
		} else {
			plain = append(plain, h.Name)
		}
	}
	require.NotNil(t, gotGroup)
	assert.Equal(t, "events_", gotGroup.Name)
	assert.Equal(t, shardCount, gotGroup.ShardCount)
	assert.Equal(t, newestShard, gotGroup.NewestShard)
	assert.ElementsMatch(t, []string{"events_alpha", "events_beta", "events_gamma"}, plain)

	// Searching digits of YYYYMMDD disables shard collapse automatically.
	digitRes := cold.SearchCached(catalog.SearchRequest{Query: "events_202501", Limit: 50})
	require.NotEmpty(t, digitRes.Hits)
	for _, h := range digitRes.Hits {
		assert.Equal(t, catalog.SearchKindTable, h.Kind, "digit query must return concrete shard tables")
		assert.True(t, strings.HasPrefix(h.Name, "events_202501"))
	}

	// Explicit DisableShardCollapse returns concrete shard tables and sets Truncated at cap.
	uncollapsed := cold.SearchCached(catalog.SearchRequest{Query: "events_", Limit: 20, DisableShardCollapse: true})
	assert.Len(t, uncollapsed.Hits, 20)
	assert.True(t, uncollapsed.Truncated)
	for _, h := range uncollapsed.Hits {
		assert.Equal(t, catalog.SearchKindTable, h.Kind)
	}
}

func TestStoreSearchLiveTargetedFillsBoundsVPCAndRateLimit(t *testing.T) {
	t.Parallel()

	t.Run("dot-free search emits Local then Done and caps project/dataset/total fills", func(t *testing.T) {
		t.Parallel()

		var (
			dsCalls  atomic.Int32
			tblCalls atomic.Int32
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
			if len(parts) == 3 && parts[0] == "projects" && parts[2] == "datasets" {
				dsCalls.Add(1)
				proj := parts[1]
				_ = json.NewEncoder(w).Encode(map[string]any{
					"datasets": []map[string]any{
						{"datasetReference": map[string]string{"projectId": proj, "datasetId": "orders_ds"}, "location": "US", "type": "DEFAULT"},
					},
				})
				return
			}
			if len(parts) == 5 && parts[0] == "projects" && parts[2] == "datasets" && parts[4] == "tables" {
				tblCalls.Add(1)
				proj, ds := parts[1], parts[3]
				_ = json.NewEncoder(w).Encode(map[string]any{
					"tables": []map[string]any{
						{"tableReference": map[string]string{"projectId": proj, "datasetId": ds, "tableId": "orders_live"}, "type": "TABLE"},
					},
				})
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(srv.Close)

		opts := bqconfig.DefaultLSPOptions()
		opts.BigQueryAPIEnabled = true
		opts.CacheDir = t.TempDir()
		opts.CacheTTLSeconds = 3600

		store, err := catalog.NewStore(
			opts,
			catalog.WithRestClient(catalog.NewRestClient(
				catalog.WithBaseURL(srv.URL),
				catalog.WithHTTPClient(srv.Client()),
				catalog.WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
			)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		// Seed 5 uncached projects (over maxLiveProjectFills=2) and 6 uncached priority datasets (over maxLiveDatasetFills=4).
		store.PutProjects([]catalog.ProjectSummary{
			{ID: "p1"}, {ID: "p2"}, {ID: "p3"}, {ID: "p4"}, {ID: "p5"},
		})
		prioDS := []catalog.DatasetRef{
			{Project: "p1", Dataset: "d1"},
			{Project: "p1", Dataset: "d2"},
			{Project: "p1", Dataset: "d3"},
			{Project: "p1", Dataset: "d4"},
			{Project: "p1", Dataset: "d5"},
			{Project: "p1", Dataset: "d6"},
		}

		var phases []catalog.SearchPhase
		final := store.Search(t.Context(), catalog.SearchRequest{
			Query:            "orders",
			PriorityDatasets: prioDS,
		}, func(u catalog.SearchUpdate) {
			phases = append(phases, u.Phase)
		})

		assert.Equal(t, []catalog.SearchPhase{catalog.SearchPhaseLocal, catalog.SearchPhaseDone}, phases)
		assert.Equal(t, catalog.SearchPhaseDone, final.Phase)
		assert.Contains(t, final.SourcesQueried, catalog.SearchSourceBigQueryList)
		assert.LessOrEqual(t, dsCalls.Load(), int32(2), "project fills must not exceed maxLiveProjectFills (2)")
		assert.LessOrEqual(t, tblCalls.Load(), int32(4), "dataset fills must not exceed maxLiveDatasetFills (4)")
		assert.LessOrEqual(t, dsCalls.Load()+tblCalls.Load(), int32(6), "total live fills must not exceed maxLiveSearchRequests (6)")
		require.NotEmpty(t, final.Hits)
	})

	t.Run("vpcServiceControls writes 1h tombstone and 403 rateLimitExceeded trips 30s guard", func(t *testing.T) {
		t.Parallel()

		var (
			mu       sync.Mutex
			now      = time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)
			vpcCalls atomic.Int32
			rlCalls  atomic.Int32
		)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/projects/vpc-proj/datasets":
				vpcCalls.Add(1)
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Request is prohibited by organization's policy","errors":[{"reason":"vpcServiceControls"}]}}`))
			case "/projects/rl-proj/datasets":
				rlCalls.Add(1)
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Rate limit exceeded","errors":[{"reason":"rateLimitExceeded"}]}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		opts := bqconfig.DefaultLSPOptions()
		opts.BigQueryAPIEnabled = true
		opts.CacheDir = t.TempDir()
		opts.CacheTTLSeconds = 3600

		store, err := catalog.NewStore(
			opts,
			catalog.WithClock(clock),
			catalog.WithRestClient(catalog.NewRestClient(
				catalog.WithBaseURL(srv.URL),
				catalog.WithHTTPClient(srv.Client()),
				catalog.WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
			)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		// 1. Unlisted qualified project hitting VPC-SC writes 1h tombstone; second call skips network.
		res1 := store.Search(t.Context(), catalog.SearchRequest{Query: "vpc-proj.ds"}, nil)
		require.ErrorIs(t, res1.Err, catalog.ErrVPCServiceControls)
		assert.Equal(t, int32(1), vpcCalls.Load())

		// Advance past 5m negCache backoff (e.g. 10m), still within 1h vpc_blocked tombstone.
		mu.Lock()
		now = now.Add(10 * time.Minute)
		mu.Unlock()

		_ = store.Search(t.Context(), catalog.SearchRequest{Query: "vpc-proj.ds"}, nil)
		assert.Equal(t, int32(1), vpcCalls.Load(), "1h vpc_blocked tombstone must suppress re-probing")

		// 2. HTTP 403 rateLimitExceeded trips 30s circuit breaker.
		res2 := store.Search(t.Context(), catalog.SearchRequest{Query: "rl-proj.ds"}, nil)
		require.ErrorIs(t, res2.Err, catalog.ErrRateLimited)
		assert.Equal(t, int32(1), rlCalls.Load())

		// Immediately retrying within 30s must skip remote calls completely.
		_ = store.Search(t.Context(), catalog.SearchRequest{Query: "rl-proj.ds"}, nil)
		assert.Equal(t, int32(1), rlCalls.Load(), "30s rate-limit circuit breaker must suppress calls")

		// Advancing 31s allows remote search again.
		mu.Lock()
		now = now.Add(31 * time.Second)
		mu.Unlock()

		_ = store.Search(t.Context(), catalog.SearchRequest{Query: "rl-proj.ds"}, nil)
		assert.Equal(t, int32(2), rlCalls.Load(), "calls resume after 30s rate-limit cooldown")
	})

	t.Run("search result limit caps at maxSearchCachedTablesLimit with Truncated flag", func(t *testing.T) {
		t.Parallel()

		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = ""
		store, err := catalog.NewStore(opts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		tables := make([]catalog.TableSummary, 225)
		for i := range tables {
			tables[i] = catalog.TableSummary{
				Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("rec_%04d", i)},
				Type: catalog.TableTypeTable,
			}
		}
		store.PutTableList("p", "d", tables)

		atBound := store.SearchCached(catalog.SearchRequest{Query: "rec_", Limit: 200})
		assert.Len(t, atBound.Hits, 200)
		assert.True(t, atBound.Truncated)

		overBound := store.SearchCached(catalog.SearchRequest{Query: "rec_", Limit: 500})
		assert.Len(t, overBound.Hits, 200)
		assert.True(t, overBound.Truncated)
	})
}
