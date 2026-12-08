package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestSearchPredicateTypesAndEmpty(t *testing.T) {
	t.Parallel()

	assert.True(t, TextFilter{}.Empty())
	assert.False(t, TextFilter{Must: []string{"a"}}.Empty())
	assert.False(t, TextFilter{MustNot: []string{"b"}}.Empty())

	assert.True(t, SearchPredicate{}.Empty())
	assert.True(t, SearchPredicate{
		Project: TextFilter{Must: []string{"   "}, MustNot: []string{""}},
		Labels:  []LabelFilter{{Key: "", Value: ""}, {Key: "  ", Value: "  ", Negated: true}},
	}.Empty())
	assert.False(t, SearchPredicate{Project: TextFilter{Must: []string{"prod"}}}.Empty())
	assert.False(t, SearchPredicate{Dataset: TextFilter{MustNot: []string{"tmp"}}}.Empty())
	assert.False(t, SearchPredicate{Leaf: TextFilter{Must: []string{"orders"}}}.Empty())
	assert.False(t, SearchPredicate{Any: TextFilter{MustNot: []string{"dev"}}}.Empty())
	assert.False(t, SearchPredicate{Labels: []LabelFilter{{Key: "env"}}}.Empty())
	assert.False(t, SearchPredicate{Labels: []LabelFilter{{Value: "prod"}}}.Empty())

	assert.Equal(t, []SearchObjectKind{
		SearchKindTable,
		SearchKindShardGroup,
		SearchKindRoutine,
		SearchKindModel,
	}, SearchKindsLeaf())
}

func seedPredicateCatalog(t *testing.T, s *Store, now time.Time) {
	t.Helper()

	s.PutProjects([]ProjectSummary{
		{ID: "corp-prod", FriendlyName: "Production Warehouse"},
		{ID: "corp-staging", FriendlyName: "Staging Sandbox"},
	})
	s.PutDatasetList("corp-prod", []DatasetSummary{
		{
			Ref:          DatasetRef{Project: "corp-prod", Dataset: "sales_core"},
			FriendlyName: "Global Revenue",
			Location:     "US",
			Labels:       map[string]string{"env": "prod", "tier": "gold", "deprecated": ""},
		},
		{
			Ref:      DatasetRef{Project: "corp-prod", Dataset: "tmp_scratch"},
			Location: "US",
			Labels:   map[string]string{"env": "dev"},
		},
	})
	s.PutDatasetList("corp-staging", []DatasetSummary{
		{
			Ref:      DatasetRef{Project: "corp-staging", Dataset: "sales_stage"},
			Location: "US",
			Labels:   map[string]string{"env": "staging"},
		},
	})
	s.PutTableList("corp-prod", "sales_core", []TableSummary{
		{
			Ref:          TableRef{Project: "corp-prod", Dataset: "sales_core", Table: "orders_daily"},
			Type:         TableTypeTable,
			FriendlyName: "Canonical Orders",
			Labels:       map[string]string{"env": "prod", "tier": "gold"},
		},
		{
			Ref:    TableRef{Project: "corp-prod", Dataset: "sales_core", Table: "orders_bak"},
			Type:   TableTypeTable,
			Labels: map[string]string{"env": "prod", "tier": "bronze"},
		},
		{
			Ref:    TableRef{Project: "corp-prod", Dataset: "sales_core", Table: "customers"},
			Type:   TableTypeView,
			Labels: map[string]string{"env": "prod", "pii": "true"},
		},
		{
			Ref:    TableRef{Project: "corp-prod", Dataset: "sales_core", Table: "events_20260501"},
			Type:   TableTypeTable,
			Labels: map[string]string{"env": "prod", "stream": "click"},
		},
		{
			Ref:    TableRef{Project: "corp-prod", Dataset: "sales_core", Table: "events_20260502"},
			Type:   TableTypeTable,
			Labels: map[string]string{"env": "prod", "stream": "click"},
		},
		{
			Ref:    TableRef{Project: "corp-prod", Dataset: "sales_core", Table: "events_20260503"},
			Type:   TableTypeTable,
			Labels: map[string]string{"env": "prod", "stream": "click", "tier": "gold"},
		},
	})
	s.PutTableList("corp-prod", "tmp_scratch", []TableSummary{
		{
			Ref:    TableRef{Project: "corp-prod", Dataset: "tmp_scratch", Table: "orders_tmp"},
			Type:   TableTypeTable,
			Labels: map[string]string{"env": "dev"},
		},
	})
	s.PutTableList("corp-staging", "sales_stage", []TableSummary{
		{
			Ref:    TableRef{Project: "corp-staging", Dataset: "sales_stage", Table: "orders_daily"},
			Type:   TableTypeTable,
			Labels: map[string]string{"env": "staging"},
		},
	})
	s.PutRoutineList("corp-prod", "sales_core", []ObjectSummary{
		{Name: "orders_normalize", Type: "SCALAR_FUNCTION"},
		{Name: "orders_bak_proc", Type: "PROCEDURE"},
	})
	s.PutModelList("corp-prod", "sales_core", []ObjectSummary{
		{Name: "orders_forecast", Type: "ARIMA_PLUS"},
	})
	_ = now
}

func hitIDs(hits []SearchHit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		switch h.Kind {
		case SearchKindProject:
			out = append(out, "project:"+h.Project)
		case SearchKindDataset:
			out = append(out, "dataset:"+h.Project+"."+h.Dataset)
		default:
			out = append(out, string(h.Kind)+":"+h.Project+"."+h.Dataset+"."+h.Name)
		}
	}

	return out
}

func TestSearchPredicateHierarchyNegationAndParity(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)

	// Run identical assertions against memory-only Store, cold disk Store, and cold PickerReader.
	runMode := func(t *testing.T, search func(SearchRequest) SearchUpdate) {
		t.Helper()

		// 1. Leaf.Must restricts to SearchKindsLeaf() (table, shard_group, routine, model).
		u := search(SearchRequest{
			Predicate: SearchPredicate{
				Project: TextFilter{Must: []string{"prod"}},
				Dataset: TextFilter{Must: []string{"sales"}},
				Leaf:    TextFilter{Must: []string{"orders"}, MustNot: []string{"bak"}},
			},
			Limit: 20,
		})
		require.NoError(t, u.Err)
		assert.ElementsMatch(t, []string{
			"table:corp-prod.sales_core.orders_daily",
			"routine:corp-prod.sales_core.orders_normalize",
			"model:corp-prod.sales_core.orders_forecast",
		}, hitIDs(u.Hits))

		// 2. Dataset.Must restricts to datasets + leaves (excludes projects).
		u = search(SearchRequest{
			Predicate: SearchPredicate{
				Dataset: TextFilter{Must: []string{"sales"}, MustNot: []string{"stage"}},
			},
			Limit: 20,
		})
		require.NoError(t, u.Err)
		for _, h := range u.Hits {
			assert.NotEqual(t, SearchKindProject, h.Kind)
			assert.Equal(t, "sales_core", h.Dataset)
		}
		assert.Contains(t, hitIDs(u.Hits), "dataset:corp-prod.sales_core")
		assert.Contains(t, hitIDs(u.Hits), "table:corp-prod.sales_core.orders_daily")

		// 3. Project.Must matches projects (including friendlyName), datasets, and leaves.
		u = search(SearchRequest{
			Predicate: SearchPredicate{
				Project: TextFilter{Must: []string{"warehouse"}},
			},
			Limit: 20,
		})
		require.NoError(t, u.Err)
		assert.Equal(t, []string{"project:corp-prod"}, hitIDs(u.Hits))

		// Dataset.Must matches dataset friendlyName on dataset rows.
		u = search(SearchRequest{
			Predicate: SearchPredicate{
				Dataset: TextFilter{Must: []string{"revenue"}},
			},
			Limit: 20,
		})
		require.NoError(t, u.Err)
		assert.Equal(t, []string{"dataset:corp-prod.sales_core"}, hitIDs(u.Hits))

		// 4. MustNot applies only to objects carrying that field:
		// -ds:tmp drops datasets/leaves in *tmp* without dropping project rows.
		u = search(SearchRequest{
			Predicate: SearchPredicate{
				Dataset: TextFilter{MustNot: []string{"tmp", "stage"}},
			},
			Limit: 50,
		})
		require.NoError(t, u.Err)
		ids := hitIDs(u.Hits)
		assert.Contains(t, ids, "project:corp-prod")
		assert.Contains(t, ids, "project:corp-staging")
		assert.Contains(t, ids, "dataset:corp-prod.sales_core")
		assert.NotContains(t, ids, "dataset:corp-prod.tmp_scratch")
		assert.NotContains(t, ids, "table:corp-prod.tmp_scratch.orders_tmp")

		// -tb:bak drops leaves named *bak* without dropping datasets or projects.
		u = search(SearchRequest{
			Predicate: SearchPredicate{
				Leaf: TextFilter{MustNot: []string{"bak"}},
			},
			Limit: 50,
		})
		require.NoError(t, u.Err)
		ids = hitIDs(u.Hits)
		assert.Contains(t, ids, "project:corp-prod")
		assert.Contains(t, ids, "dataset:corp-prod.sales_core")
		assert.Contains(t, ids, "table:corp-prod.sales_core.orders_daily")
		assert.NotContains(t, ids, "table:corp-prod.sales_core.orders_bak")
		assert.NotContains(t, ids, "routine:corp-prod.sales_core.orders_bak_proc")

		// 5. Any.Must and Any.MustNot across project, dataset, name, friendlyName.
		u = search(SearchRequest{
			Predicate: SearchPredicate{
				Any: TextFilter{Must: []string{"canonical"}, MustNot: []string{"staging"}},
			},
			Limit: 20,
		})
		require.NoError(t, u.Err)
		assert.Equal(t, []string{"table:corp-prod.sales_core.orders_daily"}, hitIDs(u.Hits))

		// 6. Contradictory Kinds + Leaf.Must returns empty (not all kinds).
		u = search(SearchRequest{
			Kinds:     []SearchObjectKind{SearchKindProject},
			Predicate: SearchPredicate{Leaf: TextFilter{Must: []string{"orders"}}},
			Limit:     20,
		})
		require.NoError(t, u.Err)
		assert.Empty(t, u.Hits)

		// 7. Query AND Predicate combined.
		u = search(SearchRequest{
			Query: "orders",
			Predicate: SearchPredicate{
				Project: TextFilter{Must: []string{"prod"}},
				Leaf:    TextFilter{MustNot: []string{"bak", "tmp"}},
			},
			Limit: 20,
		})
		require.NoError(t, u.Err)
		assert.ElementsMatch(t, []string{
			"table:corp-prod.sales_core.orders_daily",
			"routine:corp-prod.sales_core.orders_normalize",
			"model:corp-prod.sales_core.orders_forecast",
		}, hitIDs(u.Hits))
	}

	t.Run("memory_only", func(t *testing.T) {
		t.Parallel()
		opts := bqconfig.DefaultLSPOptions()
		opts.BigQueryAPIEnabled = false
		opts.CacheDir = ""
		s, err := NewStore(opts, WithClock(func() time.Time { return now }))
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		seedPredicateCatalog(t, s, now)
		runMode(t, s.SearchCached)
	})

	t.Run("cold_disk_store", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
		seedPredicateCatalog(t, writer, now)
		require.NoError(t, writer.Close())

		cold := newDiskOnlyStore(t, dir, func() time.Time { return now })
		runMode(t, cold.SearchCached)
	})

	t.Run("cold_picker_reader", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
		seedPredicateCatalog(t, writer, now)
		require.NoError(t, writer.Close())

		cold := newDiskOnlyStore(t, dir, func() time.Time { return now })
		r, err := cold.OpenPickerReader(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, r.Close()) })
		runMode(t, func(req SearchRequest) SearchUpdate {
			return r.Names(t.Context(), req)
		})
	})
}

func TestSearchPredicateShardCollapseAndLabels(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)

	verify := func(t *testing.T, search func(SearchRequest) SearchUpdate) {
		t.Helper()

		// Collapsed shard group via Leaf.Must.
		u := search(SearchRequest{
			Predicate: SearchPredicate{Leaf: TextFilter{Must: []string{"events"}}},
			Limit:     20,
		})
		require.NoError(t, u.Err)
		require.Len(t, u.Hits, 1)
		assert.Equal(t, SearchKindShardGroup, u.Hits[0].Kind)
		assert.Equal(t, "events_", u.Hits[0].Name)
		assert.Equal(t, "events_20260503", u.Hits[0].NewestShard)
		assert.Equal(t, 3, u.Hits[0].ShardCount)
		assert.Equal(t, "prod", u.Hits[0].Labels["env"])
		assert.Equal(t, "gold", u.Hits[0].Labels["tier"])

		// Shard digits in Leaf.Must disable shard collapse.
		u = search(SearchRequest{
			Predicate: SearchPredicate{Leaf: TextFilter{Must: []string{"events", "202605"}}},
			Limit:     20,
		})
		require.NoError(t, u.Err)
		assert.ElementsMatch(t, []string{
			"table:corp-prod.sales_core.events_20260501",
			"table:corp-prod.sales_core.events_20260502",
			"table:corp-prod.sales_core.events_20260503",
		}, hitIDs(u.Hits))

		// Label key=value matching (drives from idx_object_label_kv when no text Must exists).
		u = search(SearchRequest{
			Predicate: SearchPredicate{
				Labels: []LabelFilter{{Key: "tier", Value: "gold"}},
			},
			Limit: 20,
		})
		require.NoError(t, u.Err)
		assert.ElementsMatch(t, []string{
			"dataset:corp-prod.sales_core",
			"table:corp-prod.sales_core.orders_daily",
			"table:corp-prod.sales_core.events_20260503",
		}, hitIDs(u.Hits))

		// Key-only label matching (including empty value "").
		u = search(SearchRequest{
			Predicate: SearchPredicate{
				Labels: []LabelFilter{{Key: "deprec"}},
			},
			Limit: 20,
		})
		require.NoError(t, u.Err)
		require.Equal(t, []string{"dataset:corp-prod.sales_core"}, hitIDs(u.Hits))
		assert.Contains(t, u.Hits[0].Labels, "deprecated")
		assert.Empty(t, u.Hits[0].Labels["deprecated"])

		// Value-only label matching (=value).
		u = search(SearchRequest{
			Predicate: SearchPredicate{
				Labels: []LabelFilter{{Value: "click"}},
			},
			Limit: 20,
		})
		require.NoError(t, u.Err)
		require.Len(t, u.Hits, 1)
		assert.Equal(t, SearchKindShardGroup, u.Hits[0].Kind)
		assert.Equal(t, "events_", u.Hits[0].Name)
		assert.Equal(t, 3, u.Hits[0].ShardCount)

		// Empty LabelFilter is ignored alongside real filters.
		u = search(SearchRequest{
			Predicate: SearchPredicate{
				Leaf: TextFilter{Must: []string{"orders_daily"}},
				Labels: []LabelFilter{
					{Key: "", Value: ""},
					{Key: "env", Value: "prod"},
					{Key: "tier", Value: "bronze", Negated: true},
				},
			},
			Limit: 20,
		})
		require.NoError(t, u.Err)
		require.Equal(t, []string{"table:corp-prod.sales_core.orders_daily"}, hitIDs(u.Hits))
		assert.Equal(t, map[string]string{"env": "prod", "tier": "gold"}, u.Hits[0].Labels)

		// Negated label drops matching resources while keeping unlabeled resources.
		u = search(SearchRequest{
			Predicate: SearchPredicate{
				Project: TextFilter{Must: []string{"prod"}},
				Dataset: TextFilter{Must: []string{"sales_core"}},
				Labels:  []LabelFilter{{Key: "env", Value: "prod", Negated: true}},
			},
			Limit: 20,
		})
		require.NoError(t, u.Err)
		assert.ElementsMatch(t, []string{
			"routine:corp-prod.sales_core.orders_normalize",
			"routine:corp-prod.sales_core.orders_bak_proc",
			"model:corp-prod.sales_core.orders_forecast",
		}, hitIDs(u.Hits))
	}

	t.Run("memory_only", func(t *testing.T) {
		t.Parallel()
		opts := bqconfig.DefaultLSPOptions()
		opts.BigQueryAPIEnabled = false
		opts.CacheDir = ""
		s, err := NewStore(opts, WithClock(func() time.Time { return now }))
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		seedPredicateCatalog(t, s, now)
		verify(t, s.SearchCached)
	})

	t.Run("cold_disk_store", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
		seedPredicateCatalog(t, writer, now)
		require.NoError(t, writer.Close())

		cold := newDiskOnlyStore(t, dir, func() time.Time { return now })
		verify(t, cold.SearchCached)
	})

	t.Run("cold_picker_reader", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
		seedPredicateCatalog(t, writer, now)
		require.NoError(t, writer.Close())

		cold := newDiskOnlyStore(t, dir, func() time.Time { return now })
		r, err := cold.OpenPickerReader(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, r.Close()) })
		verify(t, func(req SearchRequest) SearchUpdate {
			return r.Names(t.Context(), req)
		})
	})
}

func TestSearchPredicatePreLimitPushdown(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	writer := newDiskOnlyStore(t, dir, func() time.Time { return now })

	// Create > 200 decoys in other_ds and > 200 decoys in sales so any naive
	// post-LIMIT filter would evict the single target table.
	otherTables := make([]TableSummary, 0, 350)
	for i := range 350 {
		otherTables = append(otherTables, TableSummary{
			Ref:    TableRef{Project: "p", Dataset: "other_ds", Table: fmt.Sprintf("id_decoy_%03d", i)},
			Type:   TableTypeTable,
			Labels: map[string]string{"tier": "bronze"},
		})
	}
	writer.PutTableList("p", "other_ds", otherTables)

	salesTables := make([]TableSummary, 0, 351)
	for i := range 350 {
		salesTables = append(salesTables, TableSummary{
			Ref:    TableRef{Project: "p", Dataset: "sales", Table: fmt.Sprintf("orders_staging_%03d", i)},
			Type:   TableTypeTable,
			Labels: map[string]string{"tier": "bronze"},
		})
	}
	salesTables = append(salesTables, TableSummary{
		Ref:    TableRef{Project: "p", Dataset: "sales", Table: "orders_prod_id"},
		Type:   TableTypeTable,
		Labels: map[string]string{"tier": "gold"},
	})
	writer.PutTableList("p", "sales", salesTables)
	require.NoError(t, writer.Close())

	cold := newDiskOnlyStore(t, dir, func() time.Time { return now })
	r, err := cold.OpenPickerReader(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })

	// 1. ds:sales tb:id — 350 id_decoy_* in other_ds must not evict sales.orders_prod_id.
	for _, fn := range []func(SearchRequest) SearchUpdate{cold.SearchCached, func(req SearchRequest) SearchUpdate { return r.Names(t.Context(), req) }} {
		u := fn(SearchRequest{
			Predicate: SearchPredicate{
				Dataset: TextFilter{Must: []string{"sales"}},
				Leaf:    TextFilter{Must: []string{"id"}},
			},
			Limit: 10,
		})
		require.NoError(t, u.Err)
		assert.Equal(t, []string{"table:p.sales.orders_prod_id"}, hitIDs(u.Hits))

		// 2. orders -staging — 350 orders_staging_* must not evict orders_prod_id.
		u = fn(SearchRequest{
			Predicate: SearchPredicate{
				Any: TextFilter{Must: []string{"orders"}, MustNot: []string{"staging"}},
			},
			Limit: 10,
		})
		require.NoError(t, u.Err)
		assert.Equal(t, []string{"table:p.sales.orders_prod_id"}, hitIDs(u.Hits))

		// 3. tb:orders l:tier=gold — 350 tier=bronze decoys must not evict orders_prod_id.
		u = fn(SearchRequest{
			Predicate: SearchPredicate{
				Leaf:   TextFilter{Must: []string{"orders"}},
				Labels: []LabelFilter{{Key: "tier", Value: "gold"}},
			},
			Limit: 10,
		})
		require.NoError(t, u.Err)
		assert.Equal(t, []string{"table:p.sales.orders_prod_id"}, hitIDs(u.Hits))
	}
}

func TestSearchPredicateFuzzyFallback(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)

	seed := func(s *Store) {
		s.PutTableList("prod-p", "sales_us", []TableSummary{
			{Ref: TableRef{Project: "prod-p", Dataset: "sales_us", Table: "customers"}, Type: TableTypeTable, Labels: map[string]string{"env": "prod"}},
			{Ref: TableRef{Project: "prod-p", Dataset: "sales_us", Table: "customers_legacy"}, Type: TableTypeTable, Labels: map[string]string{"env": "prod"}},
			{Ref: TableRef{Project: "prod-p", Dataset: "sales_us", Table: "customers_dev"}, Type: TableTypeTable, Labels: map[string]string{"env": "dev"}},
		})
		s.PutTableList("prod-p", "other_ds", []TableSummary{
			{Ref: TableRef{Project: "prod-p", Dataset: "other_ds", Table: "customers"}, Type: TableTypeTable, Labels: map[string]string{"env": "prod"}},
		})
	}

	verify := func(t *testing.T, search func(SearchRequest) SearchUpdate) {
		t.Helper()

		// Single Leaf.Must abbreviation triggers fuzzy fallback while enforcing Dataset, MustNot, and Labels.
		u := search(SearchRequest{
			Predicate: SearchPredicate{
				Dataset: TextFilter{Must: []string{"sales"}},
				Leaf:    TextFilter{Must: []string{"cstmr"}, MustNot: []string{"legacy"}},
				Labels:  []LabelFilter{{Key: "env", Value: "prod"}},
			},
			Limit: 10,
		})
		require.NoError(t, u.Err)
		assert.Equal(t, []string{"table:prod-p.sales_us.customers"}, hitIDs(u.Hits))

		// Single Any.Must abbreviation also triggers fuzzy fallback with constraints enforced.
		u = search(SearchRequest{
			Predicate: SearchPredicate{
				Dataset: TextFilter{Must: []string{"sales"}},
				Any:     TextFilter{Must: []string{"cstmr"}, MustNot: []string{"legacy"}},
				Labels:  []LabelFilter{{Key: "env", Value: "prod"}},
			},
			Limit: 10,
		})
		require.NoError(t, u.Err)
		assert.Equal(t, []string{"table:prod-p.sales_us.customers"}, hitIDs(u.Hits))

		// Two positive terms do NOT trigger fuzzy fallback.
		u = search(SearchRequest{
			Predicate: SearchPredicate{
				Leaf: TextFilter{Must: []string{"cstmr", "s"}},
			},
			Limit: 10,
		})
		require.NoError(t, u.Err)
		assert.Empty(t, u.Hits)
	}

	t.Run("memory", func(t *testing.T) {
		t.Parallel()
		opts := bqconfig.DefaultLSPOptions()
		opts.BigQueryAPIEnabled = false
		opts.CacheDir = ""
		s, err := NewStore(opts, WithClock(func() time.Time { return now }))
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		seed(s)
		verify(t, s.SearchCached)
	})

	t.Run("cold_disk", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
		seed(writer)
		require.NoError(t, writer.Close())

		cold := newDiskOnlyStore(t, dir, func() time.Time { return now })
		verify(t, cold.SearchCached)
	})
}

func TestSearchPredicateLiveFillScoping(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)

	var (
		mu    sync.Mutex
		paths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/prod-analytics/datasets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"datasets": []map[string]any{
					{
						"datasetReference": map[string]string{"projectId": "prod-analytics", "datasetId": "sales_us"},
						"location":         "US",
						"labels":           map[string]string{"env": "prod"},
					},
					{
						"datasetReference": map[string]string{"projectId": "prod-analytics", "datasetId": "marketing"},
						"location":         "US",
					},
					{
						"datasetReference": map[string]string{"projectId": "prod-analytics", "datasetId": "sales_tmp"},
						"location":         "US",
					},
				},
			})
		case "/projects/prod-analytics/datasets/sales_us/tables":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tables": []map[string]any{
					{
						"tableReference": map[string]string{"projectId": "prod-analytics", "datasetId": "sales_us", "tableId": "orders_live"},
						"type":           "TABLE",
						"labels":         map[string]string{"tier": "gold"},
					},
				},
			})
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	rest := NewRestClient(
		WithBaseURL(srv.URL+"/"),
		WithHTTPClient(srv.Client()),
		WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
	)
	store, err := NewStore(opts, WithRestClient(rest), WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutProjects([]ProjectSummary{
		{ID: "dev-sandbox"},
		{ID: "prod-staging"},
		{ID: "prod-analytics"},
	})

	// 1. Labels-only and MustNot-only queries stay local-only (zero HTTP requests).
	u := store.Search(t.Context(), SearchRequest{
		Predicate: SearchPredicate{Labels: []LabelFilter{{Key: "tier", Value: "gold"}}},
		Limit:     10,
	}, nil)
	assert.Equal(t, SearchPhaseDone, u.Phase)
	assert.Empty(t, u.Hits)

	u = store.Search(t.Context(), SearchRequest{
		Predicate: SearchPredicate{Leaf: TextFilter{MustNot: []string{"tmp"}}},
		Limit:     10,
	}, nil)
	assert.Equal(t, SearchPhaseDone, u.Phase)

	mu.Lock()
	assert.Empty(t, paths, "labels-only and MustNot-only predicates must not trigger live REST fills")
	mu.Unlock()

	// 2. Scoped predicate fills ONLY prod-analytics datasets and ONLY sales_us tables.
	u = store.Search(t.Context(), SearchRequest{
		Predicate: SearchPredicate{
			Project: TextFilter{Must: []string{"prod"}, MustNot: []string{"staging"}},
			Dataset: TextFilter{Must: []string{"sales"}, MustNot: []string{"tmp"}},
			Leaf:    TextFilter{Must: []string{"orders"}},
		},
		Limit: 10,
	}, nil)
	require.NoError(t, u.Err)
	require.Equal(t, []string{"table:prod-analytics.sales_us.orders_live"}, hitIDs(u.Hits))
	assert.Equal(t, map[string]string{"tier": "gold"}, u.Hits[0].Labels)

	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	mu.Unlock()
	assert.Equal(t, []string{
		"/projects/prod-analytics/datasets",
		"/projects/prod-analytics/datasets/sales_us/tables",
	}, gotPaths)
}

func TestSearchPredicateInputBounds(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTableList("p", "ds", []TableSummary{
		{Ref: TableRef{Project: "p", Dataset: "ds", Table: "orders"}, Type: TableTypeTable, Labels: map[string]string{"k0": "v0"}},
	})

	// Control: exactly at bounds (32 text terms, 16 labels) must not mark Truncated.
	atText := make([]string, maxPredicateTextTerms)
	for i := range atText {
		atText[i] = fmt.Sprintf("nomatch_%02d", i)
	}
	atLabels := make([]LabelFilter, maxPredicateLabelTerms)
	for i := range atLabels {
		atLabels[i] = LabelFilter{Key: fmt.Sprintf("k%02d", i), Value: "v", Negated: true}
	}
	u := store.SearchCached(SearchRequest{
		Predicate: SearchPredicate{
			Leaf:   TextFilter{MustNot: atText},
			Labels: atLabels,
		},
		Limit: 10,
	})
	assert.False(t, u.Truncated, "exact term/label cap must not mark Truncated")
	assert.Equal(t, []string{"table:p.ds.orders"}, hitIDs(u.Hits))

	// Duplicates and empty strings do not count toward truncation.
	u = store.SearchCached(SearchRequest{
		Predicate: SearchPredicate{
			Leaf:   TextFilter{MustNot: append(append([]string{"", "  "}, atText...), atText[0])},
			Labels: append(append([]LabelFilter{{}}, atLabels...), atLabels[0]),
		},
		Limit: 10,
	})
	assert.False(t, u.Truncated)

	// Over-bound text terms (33) -> Truncated = true.
	overText := append(append([]string(nil), atText...), "extra_33")
	u = store.SearchCached(SearchRequest{
		Predicate: SearchPredicate{Leaf: TextFilter{MustNot: overText}},
		Limit:     10,
	})
	assert.True(t, u.Truncated, "text terms over maxPredicateTextTerms must mark Truncated")

	// Over-bound labels (17) -> Truncated = true.
	overLabels := append(append([]LabelFilter(nil), atLabels...), LabelFilter{Key: "k17", Value: "v", Negated: true})
	u = store.SearchCached(SearchRequest{
		Predicate: SearchPredicate{Labels: overLabels},
		Limit:     10,
	})
	assert.True(t, u.Truncated, "label filters over maxPredicateLabelTerms must mark Truncated")
}

func TestSearchPredicateMemoryTableOverridesTableListForNegatedLabels(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""
	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Authoritative in-memory TableMeta carries env=dev, while TableSummary lacks labels.
	store.PutTable(&TableMeta{
		Ref:    TableRef{Project: "p", Dataset: "ds", Table: "orders"},
		Type:   TableTypeTable,
		Labels: map[string]string{"env": "dev"},
	})
	store.PutTableList("p", "ds", []TableSummary{
		{Ref: TableRef{Project: "p", Dataset: "ds", Table: "orders"}, Type: TableTypeTable},
		{Ref: TableRef{Project: "p", Dataset: "ds", Table: "clean"}, Type: TableTypeTable},
	})

	u := store.SearchCached(SearchRequest{
		Predicate: SearchPredicate{
			Dataset: TextFilter{Must: []string{"ds"}},
			Labels:  []LabelFilter{{Key: "env", Value: "dev", Negated: true}},
		},
		Limit: 10,
	})
	assert.Equal(t, []string{"table:p.ds.clean"}, hitIDs(u.Hits))
}

func TestSchemaV4ToV5MigrationAndLabelLifecycle(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()

	// Seed a DB, then downgrade to v4 by dropping object_label_cache.
	writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
	writer.PutTableList("p", "ds", []TableSummary{
		{Ref: TableRef{Project: "p", Dataset: "ds", Table: "legacy_tbl"}, Type: TableTypeTable},
	})
	path := writer.disk.path()
	require.NoError(t, writer.Close())

	rawDB, err := sql.Open(sqliteDriverName, path)
	require.NoError(t, err)
	_, err = rawDB.ExecContext(t.Context(), `DROP TABLE object_label_cache; PRAGMA user_version = 4`)
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	// Reopening migrates v4 -> v5 without fabricating labels for legacy_tbl.
	store := newDiskOnlyStore(t, dir, func() time.Time { return now })
	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	var version int
	require.NoError(t, db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&version))
	assert.Equal(t, catalogIndexSchemaVersion, version)
	release()

	u := store.SearchCached(SearchRequest{
		Predicate: SearchPredicate{Labels: []LabelFilter{{Key: "env", Value: "prod"}}},
		Limit:     10,
	})
	assert.Empty(t, u.Hits)

	// Adding a labeled table works and uses idx_object_label_kv.
	store.PutTableList("p", "ds", []TableSummary{
		{Ref: TableRef{Project: "p", Dataset: "ds", Table: "legacy_tbl"}, Type: TableTypeTable},
		{Ref: TableRef{Project: "p", Dataset: "ds", Table: "labeled_tbl"}, Type: TableTypeTable, Labels: map[string]string{"env": "prod"}},
	})

	u = store.SearchCached(SearchRequest{
		Predicate: SearchPredicate{Labels: []LabelFilter{{Key: "env", Value: "prod"}}},
		Limit:     10,
	})
	assert.Equal(t, []string{"table:p.ds.labeled_tbl"}, hitIDs(u.Hits))

	// INFORMATION_SCHEMA refresh (replaceLabels=false) preserves existing labels for surviving tables.
	store.disk.putTableListWithOptions("p", "ds", []TableSummary{
		{Ref: TableRef{Project: "p", Dataset: "ds", Table: "labeled_tbl"}, Type: TableTypeTable},
	}, false, false, now.Add(time.Minute))

	cold := newDiskOnlyStore(t, dir, func() time.Time { return now.Add(time.Minute) })
	u = cold.SearchCached(SearchRequest{
		Predicate: SearchPredicate{Labels: []LabelFilter{{Key: "env", Value: "prod"}}},
		Limit:     10,
	})
	assert.Equal(t, []string{"table:p.ds.labeled_tbl"}, hitIDs(u.Hits))

	// Replacing via PutTableList without labels clears old labels and prunes orphans.
	cold.PutTableList("p", "ds", []TableSummary{
		{Ref: TableRef{Project: "p", Dataset: "ds", Table: "labeled_tbl"}, Type: TableTypeTable},
	})
	u = cold.SearchCached(SearchRequest{
		Predicate: SearchPredicate{Labels: []LabelFilter{{Key: "env", Value: "prod"}}},
		Limit:     10,
	})
	assert.Empty(t, u.Hits)

	// Verify EXPLAIN QUERY PLAN uses idx_object_label_kv for label-driven scans.
	db, release, err = cold.disk.acquireDB(false)
	require.NoError(t, err)
	defer release()
	rows, err := db.QueryContext(t.Context(), `EXPLAIN QUERY PLAN SELECT DISTINCT project_lower, dataset_lower, name_lower FROM object_label_cache WHERE kind = 'table' AND instr(key_lower, 'env') > 0`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		plan.WriteString(detail)
		plan.WriteByte('\n')
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, plan.String(), "object_label_cache")
}

func TestPickerWalkMetadataFilteredPushdownAndBounds(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()

	writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
	targetRef := TableRef{Project: "prod-p", Dataset: "sales", Table: "orders"}
	writer.disk.putTable(&TableMeta{
		Ref:         targetRef,
		Type:        TableTypeTable,
		Description: "target table",
		Labels:      map[string]string{"tier": "gold", "env": "prod"},
		Schema:      []ColumnMeta{{Name: "customer_id", Type: "STRING"}},
	}, now)
	writer.disk.putTable(&TableMeta{
		Ref:    TableRef{Project: "prod-p", Dataset: "sales", Table: "orders_bak"},
		Type:   TableTypeTable,
		Labels: map[string]string{"tier": "bronze", "env": "prod"},
		Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
	}, now)
	writer.disk.putTable(&TableMeta{
		Ref:    TableRef{Project: "prod-p", Dataset: "sales", Table: "mem_override"},
		Type:   TableTypeTable,
		Labels: map[string]string{"tier": "gold"},
		Schema: []ColumnMeta{{Name: "old_col", Type: "STRING"}},
	}, now)

	// Negative control: insert a corrupt payload in a non-matching dataset so
	// we prove SQLite filters it out BEFORE payload read/decode (partial stays false).
	db, release, err := writer.disk.acquireDB(true)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO table_cache (
			project_lower, dataset_lower, table_lower,
			project, dataset, table_name, table_type, friendly_name,
			payload, fetched_at
		) VALUES ('other-p', 'other_ds', 'corrupt_decoy', 'other-p', 'other_ds', 'corrupt_decoy', 'TABLE', '', X'FFFEFD', ?)
	`, now.UnixNano())
	release()
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	cold := newDiskOnlyStore(t, dir, func() time.Time { return now })
	// In-memory override drops tier=gold label; stale disk row must NOT sneak through.
	cold.mu.Lock()
	cold.putLocked(&TableMeta{
		Ref:    TableRef{Project: "prod-p", Dataset: "sales", Table: "mem_override"},
		Type:   TableTypeTable,
		Labels: map[string]string{"tier": "silver"},
		Schema: []ColumnMeta{{Name: "new_col", Type: "STRING"}},
	}, now, false)
	cold.mu.Unlock()

	r, err := cold.OpenPickerReader(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })

	// Unfiltered WalkMetadata encounters corrupt_decoy and reports partial=true.
	unfilteredPartial, err := r.WalkMetadata(t.Context(), func(*TableMeta) bool { return true })
	require.NoError(t, err)
	assert.True(t, unfilteredPartial, "control: unfiltered walk must encounter corrupt_decoy")

	// Filtered walk pushes Project, Dataset, Leaf, and Labels into SQLite before
	// decoding payloads; corrupt_decoy is skipped in SQL so partial stays false.
	// Predicate.Any is ignored by WalkMetadataFiltered (callers match columns).
	var visited []TableRef
	partial, err := r.WalkMetadataFiltered(t.Context(), SearchPredicate{
		Project: TextFilter{Must: []string{"prod"}},
		Dataset: TextFilter{Must: []string{"sales"}},
		Leaf:    TextFilter{MustNot: []string{"bak"}},
		Any:     TextFilter{Must: []string{"customer_id_only_in_column"}},
		Labels:  []LabelFilter{{Key: "tier", Value: "gold"}},
	}, func(m *TableMeta) bool {
		visited = append(visited, m.Ref)

		return true
	})
	require.NoError(t, err)
	assert.False(t, partial, "filtered walk must skip non-matching corrupt payload in SQL")
	assert.Equal(t, []TableRef{targetRef}, visited)

	// Over-bound predicate marks partial=true.
	overTerms := make([]string, maxPredicateTextTerms+1)
	for i := range overTerms {
		overTerms[i] = fmt.Sprintf("nope_%02d", i)
	}
	partial, err = r.WalkMetadataFiltered(t.Context(), SearchPredicate{
		Leaf: TextFilter{MustNot: overTerms},
	}, func(*TableMeta) bool { return true })
	require.NoError(t, err)
	assert.True(t, partial)
}

func TestObjectLabelCacheMultiChunkWriteAndPruneOrphans(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)}
	dir := t.TempDir()
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = dir
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(opts, WithClock(clock.Now), WithIndexConfig(IndexConfig{RetentionTTL: time.Hour}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Exceed maxBulkWriteChunkRows (500) to exercise multi-chunk label replacement.
	const total = maxBulkWriteChunkRows + 25
	tables := make([]TableSummary, total)
	for i := range total {
		tables[i] = TableSummary{
			Ref:    TableRef{Project: "p", Dataset: "big_ds", Table: fmt.Sprintf("tbl_%04d", i)},
			Type:   TableTypeTable,
			Labels: map[string]string{"batch": fmt.Sprintf("b%04d", i)},
		}
	}
	store.PutTableList("p", "big_ds", tables)

	cold := newDiskOnlyStore(t, dir, clock.Now)
	u := cold.SearchCached(SearchRequest{
		Predicate: SearchPredicate{Labels: []LabelFilter{{Key: "batch", Value: fmt.Sprintf("b%04d", total-1)}}},
		Limit:     10,
	})
	assert.Equal(t, []string{fmt.Sprintf("table:p.big_ds.tbl_%04d", total-1)}, hitIDs(u.Hits))
	require.NoError(t, cold.Close())

	// Expire and prune: orphan rows in object_label_cache must be removed.
	clock.Advance(2 * time.Hour)
	store.disk.pruneNow(clock.Now())

	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	defer release()
	var remaining int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM object_label_cache`).Scan(&remaining))
	assert.Zero(t, remaining, "pruning expired tables must clean up orphan object_label_cache rows")
}

func TestSearchPredicateRegressionReviewFindings(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)

	t.Run("dataset_disk_to_memory_warm_does_not_leak_negated_labels_or_friendly", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
		writer.PutDatasetList("corp-prod", []DatasetSummary{
			{
				Ref:          DatasetRef{Project: "corp-prod", Dataset: "sales_core"},
				FriendlyName: "Global Revenue",
				Location:     "US",
				Labels:       map[string]string{"env": "prod"},
			},
			{
				Ref:      DatasetRef{Project: "corp-prod", Dataset: "analytics"},
				Location: "US",
				Labels:   map[string]string{"env": "dev"},
			},
		})
		require.NoError(t, writer.Close())

		cold := newDiskOnlyStore(t, dir, func() time.Time { return now })
		// Warming datasetLists via DatasetListCached hydrates bare dataset names.
		require.True(t, cold.DatasetListCached("corp-prod"))

		u := cold.SearchCached(SearchRequest{
			Kinds: []SearchObjectKind{SearchKindDataset},
			Predicate: SearchPredicate{
				Project: TextFilter{Must: []string{"corp-prod"}},
				Labels:  []LabelFilter{{Key: "env", Value: "prod", Negated: true}},
			},
			Limit: 10,
		})
		assert.Equal(t, []string{"dataset:corp-prod.analytics"}, hitIDs(u.Hits))

		u = cold.SearchCached(SearchRequest{
			Kinds: []SearchObjectKind{SearchKindDataset},
			Predicate: SearchPredicate{
				Project: TextFilter{Must: []string{"corp-prod"}},
				Dataset: TextFilter{MustNot: []string{"revenue"}},
			},
			Limit: 10,
		})
		assert.Equal(t, []string{"dataset:corp-prod.analytics"}, hitIDs(u.Hits))
	})

	t.Run("infoschema_refresh_preserves_table_labels_in_memory_and_disk", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		store := newDiskOnlyStore(t, dir, func() time.Time { return now })
		store.PutTableList("p", "ds", []TableSummary{
			{Ref: TableRef{Project: "p", Dataset: "ds", Table: "orders"}, Type: TableTypeTable, Labels: map[string]string{"env": "prod"}},
			{Ref: TableRef{Project: "p", Dataset: "ds", Table: "scratch"}, Type: TableTypeTable, Labels: map[string]string{"env": "dev"}},
		})

		idx := &catalogIndexer{store: store}
		idx.persistDatasetTablesPage(DefaultIndexConfig(), "p", "ds", TableListPage{
			Tables: []TableSummary{
				{Ref: TableRef{Project: "p", Dataset: "ds", Table: "orders"}, Type: TableTypeTable},
				{Ref: TableRef{Project: "p", Dataset: "ds", Table: "scratch"}, Type: TableTypeTable},
			},
		}, indexMetaRow{}, false, now.Add(time.Minute), false, "")

		u := store.SearchCached(SearchRequest{
			Predicate: SearchPredicate{
				Dataset: TextFilter{Must: []string{"ds"}},
				Labels:  []LabelFilter{{Key: "env", Value: "prod", Negated: true}},
			},
			Limit: 10,
		})
		assert.Equal(t, []string{"table:p.ds.scratch"}, hitIDs(u.Hits))
	})

	t.Run("shard_group_only_kind_not_evicted_by_plain_tables", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
		tables := make([]TableSummary, 0, 102)
		for i := range 100 {
			tables = append(tables, TableSummary{
				Ref:    TableRef{Project: "p", Dataset: "sales", Table: fmt.Sprintf("aaa_plain_%03d", i)},
				Type:   TableTypeTable,
				Labels: map[string]string{"env": "prod"},
			})
		}
		tables = append(tables,
			TableSummary{Ref: TableRef{Project: "p", Dataset: "sales", Table: "zzz_events_20260501"}, Type: TableTypeTable, Labels: map[string]string{"env": "prod"}},
			TableSummary{Ref: TableRef{Project: "p", Dataset: "sales", Table: "zzz_events_20260502"}, Type: TableTypeTable, Labels: map[string]string{"env": "prod"}},
		)
		writer.PutTableList("p", "sales", tables)
		require.NoError(t, writer.Close())

		cold := newDiskOnlyStore(t, dir, func() time.Time { return now })
		for _, pred := range []SearchPredicate{
			{Dataset: TextFilter{Must: []string{"sales"}}},
			{Labels: []LabelFilter{{Key: "env", Value: "prod"}}},
			{Leaf: TextFilter{MustNot: []string{"nomatch"}}},
		} {
			u := cold.SearchCached(SearchRequest{
				Kinds:     []SearchObjectKind{SearchKindShardGroup},
				Predicate: pred,
				Limit:     10,
			})
			assert.False(t, u.Truncated)
			assert.Equal(t, []string{"shard_group:p.sales.zzz_events_"}, hitIDs(u.Hits))
		}
	})

	t.Run("default_project_does_not_bypass_friendly_name_negation", func(t *testing.T) {
		t.Parallel()
		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = "corp-prod"
		opts.BigQueryAPIEnabled = false
		opts.CacheDir = ""
		store, err := NewStore(opts, WithClock(func() time.Time { return now }))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		store.PutProjects([]ProjectSummary{{ID: "corp-prod", FriendlyName: "Production Warehouse"}})
		u := store.SearchCached(SearchRequest{
			Kinds:     []SearchObjectKind{SearchKindProject},
			Predicate: SearchPredicate{Project: TextFilter{MustNot: []string{"warehouse"}}},
			Limit:     10,
		})
		assert.Empty(t, u.Hits)
	})

	t.Run("trailing_dot_query_uses_predicate_ranking", func(t *testing.T) {
		t.Parallel()
		opts := bqconfig.DefaultLSPOptions()
		opts.BigQueryAPIEnabled = false
		opts.CacheDir = ""
		store, err := NewStore(opts, WithClock(func() time.Time { return now }))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		store.PutTableList("p", "ds", []TableSummary{
			{Ref: TableRef{Project: "p", Dataset: "ds", Table: "reorders"}, Type: TableTypeTable},
			{Ref: TableRef{Project: "p", Dataset: "ds", Table: "orders"}, Type: TableTypeTable},
			{Ref: TableRef{Project: "p", Dataset: "ds", Table: "orders_daily"}, Type: TableTypeTable},
		})
		u := store.SearchCached(SearchRequest{
			Query:     "p.ds.",
			Predicate: SearchPredicate{Leaf: TextFilter{Must: []string{"orders"}}},
			Limit:     10,
		})
		assert.Equal(t, []string{
			"table:p.ds.orders",
			"table:p.ds.orders_daily",
			"table:p.ds.reorders",
		}, hitIDs(u.Hits))
	})

	t.Run("dataset_multi_chunk_labels_and_future_schema_version", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		store := newDiskOnlyStore(t, dir, func() time.Time { return now })
		const total = maxBulkWriteChunkRows + 10
		datasets := make([]DatasetSummary, total)
		for i := range total {
			datasets[i] = DatasetSummary{
				Ref:      DatasetRef{Project: "p", Dataset: fmt.Sprintf("ds_%04d", i)},
				Location: "US",
				Labels:   map[string]string{"idx": fmt.Sprintf("v%04d", i)},
			}
		}
		store.PutDatasetList("p", datasets)

		cold := newDiskOnlyStore(t, dir, func() time.Time { return now })
		u := cold.SearchCached(SearchRequest{
			Predicate: SearchPredicate{Labels: []LabelFilter{{Key: "idx", Value: fmt.Sprintf("v%04d", total-1)}}},
			Limit:     10,
		})
		assert.Equal(t, []string{fmt.Sprintf("dataset:p.ds_%04d", total-1)}, hitIDs(u.Hits))

		// ensureCurrentV5Schema must not downgrade a future user_version (> 5).
		db, release, err := cold.disk.acquireDB(true)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `DROP TABLE object_label_cache; PRAGMA user_version = 6`)
		require.NoError(t, err)
		require.NoError(t, ensureCurrentV5Schema(t.Context(), db))
		var ver int
		require.NoError(t, db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&ver))
		release()
		assert.Equal(t, 6, ver)
	})
}
