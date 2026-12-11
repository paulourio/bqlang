package catalog

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/paulourio/bqlang/bqconfig"
)

// BenchmarkSearchCached benchmarks local SearchCached latency over a 100,000-row
// SQLite cache.db spanning multiple projects, datasets, and YYYYMMDD shard groups.
func BenchmarkSearchCached(b *testing.B) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = b.TempDir()
	opts.CacheTTLSeconds = 86400
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	if err != nil {
		b.Fatalf("NewStore: %v", err)
	}
	b.Cleanup(func() { _ = store.Close() })

	// Seed 100,000 table rows: 20 projects x 10 datasets x 500 tables (including daily shards).
	const (
		numProjects = 20
		numDatasets = 10
		numTables   = 500
	)
	store.disk.maxIndexedTables = 1_000_000
	store.disk.maxLists = 10_000

	projects := make([]ProjectSummary, 0, numProjects)
	for p := range numProjects {
		projID := fmt.Sprintf("corp-proj-%02d", p)
		projects = append(projects, ProjectSummary{ID: projID, FriendlyName: "Corp Project " + projID})
		dsList := make([]DatasetSummary, 0, numDatasets)
		for d := range numDatasets {
			dsID := fmt.Sprintf("sales_%02d", d)
			dsList = append(dsList, DatasetSummary{
				Ref:      DatasetRef{Project: projID, Dataset: dsID},
				Location: "US",
				Type:     "DEFAULT",
			})

			tables := make([]TableSummary, 0, numTables)
			for i := range numTables {
				name := fmt.Sprintf("orders_fact_%04d", i)
				if i < 100 {
					day := now.AddDate(0, 0, -i).Format("20060102")
					name = "events_" + day
				}
				tables = append(tables, TableSummary{
					Ref:  TableRef{Project: projID, Dataset: dsID, Table: name},
					Type: TableTypeTable,
				})
			}
			store.disk.putTableList(projID, dsID, tables, now)
		}
		store.disk.putDatasetListSummaries(projID, dsList, false, now)
	}
	store.disk.putProjects(projects, now)

	// Warm schedule + coverage snapshots once before timing queries.
	_ = store.SearchCached(SearchRequest{Query: "orders_fact_0001", Limit: 50})

	b.Run("1seg_prefix_100k", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			res := store.SearchCached(SearchRequest{Query: "orders_fact_049", Limit: 50})
			if len(res.Hits) == 0 {
				b.Fatal("expected hits")
			}
		}
	})

	b.Run("1seg_prefix_collapsed_100k", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			res := store.SearchCached(SearchRequest{Query: "orders_fact_", Limit: 50})
			if len(res.Hits) == 0 {
				b.Fatal("expected collapsed prefix hits")
			}
		}
	})

	tenProjects := make([]string, 10)
	for p := range 10 {
		tenProjects[p] = fmt.Sprintf("corp-proj-%02d", p)
	}

	b.Run("1seg_projects_filter_10_100k", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			res := store.SearchCached(SearchRequest{
				Query:    "orders_fact_",
				Projects: tenProjects,
				Limit:    50,
			})
			if len(res.Hits) == 0 {
				b.Fatal("expected filtered project hits")
			}
		}
	})

	b.Run("1seg_shard_collapse_100k", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			res := store.SearchCached(SearchRequest{Query: "events_", Limit: 50})
			if len(res.Hits) == 0 {
				b.Fatal("expected shard group hits")
			}
		}
	})

	b.Run("2seg_qualified_100k", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			res := store.SearchCached(SearchRequest{Query: "sales_05.orders_fact_04", Limit: 50})
			if len(res.Hits) == 0 {
				b.Fatal("expected qualified hits")
			}
		}
	})

	b.Run("1seg_substring_100k", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			res := store.SearchCached(SearchRequest{Query: "fact_0499", Limit: 50})
			if len(res.Hits) == 0 {
				b.Fatal("expected substring hits")
			}
		}
	})

	for _, tc := range []struct {
		name, query string
		wantHits    bool
	}{
		{"fuzzy_selective", "of0499", true},
		{"fuzzy_broad", "of", true},
		{"fuzzy_miss", "oxz", false},
	} {
		b.Run(tc.name+"_100k", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				got := store.SearchCached(SearchRequest{Query: tc.query, Limit: 50})
				if (len(got.Hits) > 0) != tc.wantHits {
					b.Fatalf("unexpected results for %q", tc.query)
				}
			}
		})
	}

	// Warm in-memory s.tableLists with all 100k rows to guard warm-memory scan latency.
	b.Run("1seg_prefix_warm_100k", func(b *testing.B) {
		store.mu.Lock()
		for p := range numProjects {
			projID := fmt.Sprintf("corp-proj-%02d", p)
			for d := range numDatasets {
				dsID := fmt.Sprintf("sales_%02d", d)
				tables := make([]TableSummary, 0, numTables)
				for i := range numTables {
					name := fmt.Sprintf("orders_fact_%04d", i)
					if i < 100 {
						day := now.AddDate(0, 0, -i).Format("20060102")
						name = "events_" + day
					}
					tables = append(tables, TableSummary{
						Ref:  TableRef{Project: projID, Dataset: dsID, Table: name},
						Type: TableTypeTable,
					})
				}
				store.tableLists[projID+"."+dsID] = tableListCacheEntry{
					tables:   tables,
					loadedAt: now,
				}
			}
		}
		store.mu.Unlock()

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			res := store.SearchCached(SearchRequest{Query: "orders_fact_", Limit: 50})
			if len(res.Hits) == 0 {
				b.Fatal("expected warm prefix hits")
			}
		}
	})

	for _, tc := range []struct {
		name, query string
		wantHits    bool
	}{
		{"fuzzy_selective_warm", "of0499", true},
		{"fuzzy_broad_warm", "of", true},
		{"fuzzy_miss_warm", "oxz", false},
	} {
		b.Run(tc.name+"_100k", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				got := store.SearchCached(SearchRequest{Query: tc.query, Limit: 50})
				if (len(got.Hits) > 0) != tc.wantHits {
					b.Fatalf("unexpected results for %q", tc.query)
				}
			}
		})
	}
}

// BenchmarkGetTableDuringBulkWrite measures cold-memory disk GetTable latency
// while concurrent 10,000-row chunked bulk writes commit against SQLite with
// SetMaxOpenConns(1) (C3).
func BenchmarkGetTableDuringBulkWrite(b *testing.B) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = b.TempDir()
	opts.CacheTTLSeconds = 86400
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	if err != nil {
		b.Fatalf("NewStore: %v", err)
	}
	b.Cleanup(func() { _ = store.Close() })

	hotRef := TableRef{Project: "p-hot", Dataset: "ds-hot", Table: "orders"}
	store.disk.putTable(&TableMeta{
		Ref:  hotRef,
		Type: TableTypeTable,
		Schema: []ColumnMeta{
			{Name: "order_id", Type: "INT64"},
			{Name: "amount", Type: "NUMERIC"},
		},
	}, now)

	bulkTables := make([]TableSummary, 10_000)
	for i := range bulkTables {
		bulkTables[i] = TableSummary{
			Ref:  TableRef{Project: "p-bulk", Dataset: "ds-bulk", Table: fmt.Sprintf("tbl_%05d", i)},
			Type: TableTypeTable,
		}
	}

	stopCh := make(chan struct{})
	var writerWG sync.WaitGroup
	writerWG.Go(func() {
		for {
			select {
			case <-stopCh:
				return
			default:
				store.disk.putTableList("p-bulk", "ds-bulk", bulkTables, now)
			}
		}
	})

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		// Evict from memory so GetTable exercises the SQLite disk read path.
		store.mu.Lock()
		store.deleteMemEntryLocked("p-hot.ds-hot.orders")
		store.mu.Unlock()

		meta, ok := store.GetTable(hotRef)
		if !ok || meta == nil {
			b.Fatal("expected hot table from disk cache")
		}
	}
	b.StopTimer()

	close(stopCh)
	writerWG.Wait()
}

// BenchmarkSearchCachedWindowOnly measures a window-only predicate (for
// example past:1d alone) over 100,000 table list entries on disk, the one
// query shape that scans table_list_entry_cache without a driving index.
func BenchmarkSearchCachedWindowOnly(b *testing.B) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = b.TempDir()
	opts.CacheTTLSeconds = 86400
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	if err != nil {
		b.Fatalf("NewStore: %v", err)
	}
	b.Cleanup(func() { _ = store.Close() })

	const (
		numProjects = 20
		numDatasets = 10
		numTables   = 500
	)
	store.disk.maxIndexedTables = 1_000_000
	store.disk.maxLists = 10_000

	for p := range numProjects {
		projID := fmt.Sprintf("corp-proj-%02d", p)
		for d := range numDatasets {
			dsID := fmt.Sprintf("sales_%02d", d)
			tables := make([]TableSummary, 0, numTables)
			for i := range numTables {
				tables = append(tables, TableSummary{
					Ref:          TableRef{Project: projID, Dataset: dsID, Table: fmt.Sprintf("orders_fact_%04d", i)},
					Type:         TableTypeTable,
					CreationTime: now.Add(-time.Duration(i) * time.Hour),
				})
			}
			store.disk.putTableList(projID, dsID, tables, now)
		}
	}

	for _, tc := range []struct {
		name  string
		hours int
	}{
		{"selective_1pct", 5},
		{"broad_90pct", 450},
	} {
		req := SearchRequest{
			Predicate: SearchPredicate{Window: TimeWindow{Since: now.Add(-time.Duration(tc.hours)*time.Hour + time.Minute)}},
			Limit:     50,
		}
		_ = store.SearchCached(req)
		b.Run(tc.name+"_100k", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if res := store.SearchCached(req); len(res.Hits) == 0 {
					b.Fatal("expected hits")
				}
			}
		})
	}
}
