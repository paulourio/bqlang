package catalog_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
}
