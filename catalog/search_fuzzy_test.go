package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func fuzzyTestStore(t *testing.T, dir string, now time.Time) *Store {
	t.Helper()
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = dir
	opts.CacheTTLSeconds = 3600
	opts.BigQueryAPIEnabled = false
	s, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func fuzzyNames(hits []SearchHit) []string {
	names := make([]string, len(hits))
	for i, h := range hits {
		names[i] = h.Name
	}
	return names
}

func TestFuzzyCatalogSearch(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"memory", "reopened", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			dir := ""
			if mode != "memory" {
				dir = t.TempDir()
			}
			now := time.Now()
			s := fuzzyTestStore(t, dir, now)
			allTables := []string{
				"pdsord", "pdsord_log", "x_pdsord", "xpdsord", "prod_ds_orders",
				"ProdDsOrders", "appdxxsxxoxxrxxd", "CAFÉ_Line", "cost%ledger",
				"cost_ledger", `cost\ledger`, "dailyClicks_20260501", "dailyClicks_20260502",
			}
			toSummaries := func(names []string) []TableSummary {
				out := make([]TableSummary, len(names))
				for i, name := range names {
					out[i] = TableSummary{Ref: TableRef{"p", "sales", name}, Type: TableTypeTable}
				}
				return out
			}

			switch mode {
			case "mixed":
				// Partition cold disk vs warm memory entries across the same catalog.
				s.PutTableList("p", "sales", []TableSummary{
					{Ref: TableRef{"p", "sales", "dailyClicks_20260501"}, Type: TableTypeTable},
				})
				s.PutTableList("p", "sales_disk", []TableSummary{
					{Ref: TableRef{"p", "sales_disk", "pdsord"}, Type: TableTypeTable},
					{Ref: TableRef{"p", "sales_disk", "pdsord_log"}, Type: TableTypeTable},
					{Ref: TableRef{"p", "sales_disk", "ProdDsOrders"}, Type: TableTypeTable},
					{Ref: TableRef{"p", "sales_disk", "CAFÉ_Line"}, Type: TableTypeTable},
					{Ref: TableRef{"p", "sales_disk", "cost%ledger"}, Type: TableTypeTable},
				})
				s.PutProjects([]ProjectSummary{{ID: "CloudProd"}})
				s.PutDatasetList("p", []DatasetSummary{{Ref: DatasetRef{"p", "salesArchive"}}})
				s.PutRoutineList("p", "sales", []ObjectSummary{{Name: "fulfillOrder", Type: "PROCEDURE"}})
				require.NoError(t, s.Close())

				s = fuzzyTestStore(t, dir, now.Add(8*24*time.Hour))
				s.PutTableList("p", "sales_mem", []TableSummary{
					{Ref: TableRef{"p", "sales_mem", "x_pdsord"}, Type: TableTypeTable},
					{Ref: TableRef{"p", "sales_mem", "xpdsord"}, Type: TableTypeTable},
					{Ref: TableRef{"p", "sales_mem", "prod_ds_orders"}, Type: TableTypeTable},
					{Ref: TableRef{"p", "sales_mem", "appdxxsxxoxxrxxd"}, Type: TableTypeTable},
				})
				s.PutTable(&TableMeta{Ref: TableRef{"p", "sales", "cost_ledger"}, Type: TableTypeTable})
				s.PutTable(&TableMeta{Ref: TableRef{"p", "sales", `cost\ledger`}, Type: TableTypeTable})
				s.PutTable(&TableMeta{Ref: TableRef{"p", "sales", "dailyClicks_20260502"}, Type: TableTypeTable})
				s.PutTableList("q", "elsewhere", []TableSummary{{Ref: TableRef{"q", "elsewhere", "prod_ds_orders"}}})
				s.PutModelList("p", "sales", []ObjectSummary{{Name: "churnScore", Type: "PCA"}})
			default:
				s.PutTableList("p", "sales", toSummaries(allTables))
				s.PutTableList("q", "elsewhere", []TableSummary{{Ref: TableRef{"q", "elsewhere", "prod_ds_orders"}}})
				s.PutProjects([]ProjectSummary{{ID: "CloudProd"}})
				s.PutDatasetList("p", []DatasetSummary{{Ref: DatasetRef{"p", "salesArchive"}}})
				s.PutRoutineList("p", "sales", []ObjectSummary{{Name: "fulfillOrder", Type: "PROCEDURE"}})
				s.PutModelList("p", "sales", []ObjectSummary{{Name: "churnScore", Type: "PCA"}})
				if mode == "reopened" {
					require.NoError(t, s.Close())
					s = fuzzyTestStore(t, dir, now.Add(8*24*time.Hour))
				}
			}

			ordinary := []string{"pdsord", "pdsord_log", "x_pdsord", "xpdsord"}
			queryScope := "sales.PDSORD"
			if mode == "mixed" {
				// Use 1-segment query in mixed mode so cold disk ("sales_disk") and
				// warm memory ("sales") entries both compete.
				queryScope = "PDSORD"
			}
			req := SearchRequest{Query: queryScope, Limit: 4, Projects: []string{"p"}}
			require.Equal(t, ordinary, fuzzyNames(s.SearchCached(req).Hits))
			req.Limit++
			require.Equal(t, append(slices.Clone(ordinary), "ProdDsOrders"), fuzzyNames(s.SearchCached(req).Hits))
			req.Limit = 20
			done := s.Search(t.Context(), req, nil)
			require.Equal(t, SearchPhaseDone, done.Phase)
			require.Equal(t, append(ordinary, "ProdDsOrders", "prod_ds_orders", "appdxxsxxoxxrxxd"), fuzzyNames(done.Hits))
			switch mode {
			case "reopened":
				assert.Equal(t, SearchSourceDiskCache, done.Hits[4].Source)
				assert.True(t, done.Hits[4].Stale)
			case "mixed":
				assert.Equal(t, SearchSourceDiskCache, done.Hits[4].Source)
				assert.True(t, done.Hits[4].Stale)
				assert.Equal(t, SearchSourceMemory, done.Hits[5].Source)
				assert.False(t, done.Hits[5].Stale)
			default:
				assert.Equal(t, SearchSourceMemory, done.Hits[4].Source)
			}

			célQuery := "p.sales.cél"
			cPctQuery := "sales.c%l"
			if mode == "mixed" {
				célQuery = "cél"
				cPctQuery = "c%l"
			}
			for _, tc := range []struct {
				query, want string
				kind        SearchObjectKind
			}{
				{célQuery, "CAFÉ_Line", SearchKindTable},
				{cPctQuery, "cost%ledger", SearchKindTable},
				{"sales.co_l", "cost_ledger", SearchKindTable},
				{`sales.c\l`, `cost\ledger`, SearchKindTable},
				{"cpd", "CloudProd", SearchKindProject},
				{"p.sah", "salesArchive", SearchKindDataset},
				{"sales.ffo", "fulfillOrder", SearchKindRoutine},
				{"p.sales.cse", "churnScore", SearchKindModel},
				{"sales.dcks", "dailyClicks_", SearchKindShardGroup},
			} {
				hits := s.SearchCached(SearchRequest{Query: tc.query, Kinds: []SearchObjectKind{tc.kind}}).Hits
				require.Equal(t, []string{tc.want}, fuzzyNames(hits), tc.query)
				if tc.kind == SearchKindShardGroup {
					assert.Equal(t, 2, hits[0].ShardCount)
					assert.Equal(t, "dailyClicks_20260502", hits[0].NewestShard)
					if mode == "mixed" {
						assert.Equal(t, SearchSourceMemory, hits[0].Source)
					}
				}
			}
			for _, query := range []string{"p.sa.pdsord", "sales.drosdp", "sales.y"} {
				assert.Empty(t, s.SearchCached(SearchRequest{Query: query, Kinds: []SearchObjectKind{SearchKindTable}}).Hits, query)
			}
			res := s.SearchCached(SearchRequest{Query: "pdsord", PriorityProjects: []string{"q"}, Kinds: []SearchObjectKind{SearchKindTable}})
			require.Len(t, res.Hits, 8)
			assert.Equal(t, "q", res.Hits[5].Project)
		})
	}
}

func TestFuzzyCandidateLimit(t *testing.T) {
	t.Parallel()
	for _, reversed := range []bool{false, true} {
		t.Run(fmt.Sprint("reverse=", reversed), func(t *testing.T) {
			t.Parallel()
			dir, now := t.TempDir(), time.Now()
			writer := fuzzyTestStore(t, dir, now)
			var rows []TableSummary
			add := func(name string) { rows = append(rows, TableSummary{Ref: TableRef{"p", "ds", name}}) }
			for i := range maxDiskSearchRows + 1 {
				add(fmt.Sprintf("aaa_%04d", i))
			}
			add("abq000z_0000")
			add("zQ_Z_unique")
			reader := fuzzyTestStore(t, dir, now)
			put := func() {
				input := slices.Clone(rows)
				if reversed {
					slices.Reverse(input)
				}
				writer.PutTableList("p", "ds", input)
			}
			put()

			// Under-bound control: 2 SQLite fuzzy matches (< maxDiskSearchRows) with Limit=10 -> !Truncated.
			ctrlReq := SearchRequest{Query: "qz", Limit: 10, Kinds: []SearchObjectKind{SearchKindTable}}
			ctrlGot := reader.SearchCached(ctrlReq)
			assert.False(t, ctrlGot.Truncated, "under-bound fuzzy query must not report Truncated")
			assert.Equal(t, []string{"zQ_Z_unique", "abq000z_0000"}, fuzzyNames(ctrlGot.Hits))

			// Over-bound: push SQLite fuzzy matches to maxDiskSearchRows+1 so SQLite cap truncates.
			for i := 1; i < maxDiskSearchRows; i++ {
				add(fmt.Sprintf("abq000z_%04d", i))
			}
			put()
			req := SearchRequest{Query: "qz", Limit: 1, Kinds: []SearchObjectKind{SearchKindTable}}
			got := reader.SearchCached(req)
			assert.Equal(t, []string{"abq000z_0000"}, fuzzyNames(got.Hits))
			assert.True(t, got.Truncated)
			assert.Equal(t, []string{"zQ_Z_unique"}, fuzzyNames(reader.SearchCached(SearchRequest{Query: "qzuni"}).Hits))
		})
	}
}

func TestFuzzyAlignment(t *testing.T) {
	t.Parallel()
	m := newFuzzyMatcher("abc")
	// The later run has a better alignment than the first possible a/b/c.
	best, ok := m.tier("xxxaxbxc_ABC")
	require.True(t, ok)
	boundary, _ := m.tier("xxx_ABC")
	assert.Equal(t, boundary, best)
	loose, _ := m.tier("xxxaxbxc")
	assert.Less(t, best, loose)
	assert.Nil(t, newFuzzyMatcher("é"))
	at := strings.Repeat("é", maxFuzzyRunes)
	_, ok = newFuzzyMatcher(at).tier(strings.Repeat("É", maxFuzzyRunes))
	assert.True(t, ok)
	assert.Nil(t, newFuzzyMatcher(at+"é"))
}

func BenchmarkFuzzyScore(b *testing.B) {
	for _, tc := range []struct {
		name, query, candidate string
		match                  bool
	}{
		{"reject", "xyz", "prod_ds_orders", false},
		{"short2", "of", "orders_fact_0499", true},
		{"short4", "ords", "orders_fact_0499", true},
		{"abbreviation", "pdsord", "prod_ds_orders", true},
		{"repeated", strings.Repeat("a", 48), strings.Repeat("aa_", 64), true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			m := newFuzzyMatcher(tc.query)
			b.ReportAllocs()
			for b.Loop() {
				if _, ok := m.tier(tc.candidate); ok != tc.match {
					b.Fatal("unexpected score")
				}
			}
		})
	}
}

func TestFuzzyFriendlyNamesAndMetadata(t *testing.T) {
	t.Parallel()
	// Metadata-only tables have a separate disk source from table listings.
	dir := t.TempDir()
	now := time.Now()
	s := fuzzyTestStore(t, dir, now)
	s.disk.putTable(&TableMeta{Ref: TableRef{"p", "ds", "parseDailyStats"}, Type: TableTypeTable}, now)
	s.PutTable(&TableMeta{Ref: TableRef{"p", "ds", "report"}, Type: TableTypeTable, FriendlyName: "PDS summary"})
	s.PutTable(&TableMeta{Ref: TableRef{"p", "ds", "ignored"}, Type: TableTypeTable, FriendlyName: "parse daily stats"})
	req := SearchRequest{Query: "pds", Limit: 2, Kinds: []SearchObjectKind{SearchKindTable}}
	hits := s.SearchCached(req).Hits
	require.Equal(t, []string{"report", "parseDailyStats"}, fuzzyNames(hits))
	assert.Equal(t, SearchSourceMemory, hits[0].Source)
	assert.Equal(t, SearchSourceDiskCache, hits[1].Source)
	// The compatibility API still uses its own contiguous matching contract.
	assert.Empty(t, s.SearchCachedTables("pdly", 10))
	require.NoError(t, s.Close())
	cold := fuzzyTestStore(t, dir, now)
	require.Equal(t, []string{"parseDailyStats"}, fuzzyNames(cold.SearchCached(req).Hits))
}

func TestFuzzyMetadataShardsCountBeforeLimit(t *testing.T) {
	t.Parallel()
	dir, now := t.TempDir(), time.Now()
	writer := fuzzyTestStore(t, dir, now)
	db, release, err := writer.disk.acquireDB(true)
	require.NoError(t, err)
	defer release()
	// Metadata search reads indexed columns, without decoding the schema payload.
	_, err = db.ExecContext(t.Context(), `WITH RECURSIVE dates(n) AS (
		VALUES (0) UNION ALL SELECT n+1 FROM dates WHERE n < ?
	), names(name) AS (SELECT 'DailySales_' || strftime('%Y%m%d','2020-01-01','+' || n || ' days') FROM dates)
	INSERT INTO table_cache(project_lower,dataset_lower,table_lower,project,dataset,table_name,table_type,shard_base_lower,payload,fetched_at)
	SELECT 'p','ds',lower(name),'p','ds',name,'TABLE','dailysales_',X'',? FROM names`, maxDiskSearchRows, now.UnixNano())
	require.NoError(t, err)
	reader := fuzzyTestStore(t, dir, now)
	got := reader.SearchCached(SearchRequest{Query: "p.ds.dlys", Limit: 1}).Hits
	require.Len(t, got, 1)
	assert.Equal(t, SearchKindShardGroup, got[0].Kind)
	assert.Equal(t, "DailySales_", got[0].Name)
	assert.Equal(t, maxDiskSearchRows+1, got[0].ShardCount)
}

func TestFuzzyDuplicateKeyMergeAtLimitOne(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Now()
	seed := fuzzyTestStore(t, dir, now)
	seed.PutRoutineList("p", "ds", []ObjectSummary{{Name: "Run_Score", Type: "PROCEDURE"}})
	seed.PutTableList("p", "ds", []TableSummary{{Ref: TableRef{"p", "ds", "ProdDsOrders"}, Type: TableTypeTable}})
	require.NoError(t, seed.Close())

	s := fuzzyTestStore(t, dir, now.Add(2*time.Hour))
	s.PutRoutine(&RoutineMeta{
		Ref:         TableRef{"p", "ds", "run_score"},
		RoutineType: "SCALAR_FUNCTION",
	})
	s.PutTable(&TableMeta{
		Ref:          TableRef{"p", "ds", "proddsorders"},
		Type:         TableTypeTable,
		FriendlyName: "Fresh Orders",
	})

	routineRes := s.SearchCached(SearchRequest{Query: "rscr", Limit: 1, Kinds: []SearchObjectKind{SearchKindRoutine}})
	assert.False(t, routineRes.Truncated)
	require.Len(t, routineRes.Hits, 1)
	assert.Equal(t, SearchSourceMemory, routineRes.Hits[0].Source)
	assert.False(t, routineRes.Hits[0].Stale)
	assert.Equal(t, "SCALAR_FUNCTION", routineRes.Hits[0].RoutineType)

	tableRes := s.SearchCached(SearchRequest{Query: "pdsord", Limit: 1, Kinds: []SearchObjectKind{SearchKindTable}})
	assert.False(t, tableRes.Truncated)
	require.Len(t, tableRes.Hits, 1)
	assert.Equal(t, SearchSourceMemory, tableRes.Hits[0].Source)
	assert.False(t, tableRes.Hits[0].Stale)
	assert.Equal(t, "Fresh Orders", tableRes.Hits[0].FriendlyName)
}

func TestShardCollapseDeterminismAndMemDiskParity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Now()
	s := fuzzyTestStore(t, dir, now)
	s.PutTableList("p", "ds", []TableSummary{
		{Ref: TableRef{"p", "ds", "dailysales_20260101"}, Type: TableTypeTable},
		{Ref: TableRef{"p", "ds", "DailySales_20260502"}, Type: TableTypeTable},
		{Ref: TableRef{"p", "ds", "dxxlyxx_s_20260101"}, Type: TableTypeTable},
		{Ref: TableRef{"p", "ds", "dxxlyxx_s_20260102"}, Type: TableTypeTable},
	})

	wantNames := []string{"DailySales_", "dxxlyxx_s_"}
	for range 150 {
		res := s.SearchCached(SearchRequest{Query: "dlys"})
		require.Equal(t, wantNames, fuzzyNames(res.Hits))
		assert.Equal(t, "DailySales_20260502", res.Hits[0].NewestShard)
		assert.Equal(t, SearchSourceMemory, res.Hits[0].Source)
	}
	require.NoError(t, s.Close())

	cold := fuzzyTestStore(t, dir, now)
	coldRes := cold.SearchCached(SearchRequest{Query: "dlys"})
	require.Equal(t, wantNames, fuzzyNames(coldRes.Hits))
	assert.Equal(t, "DailySales_20260502", coldRes.Hits[0].NewestShard)
	assert.Equal(t, SearchSourceDiskCache, coldRes.Hits[0].Source)

	// Older shard in memory + newer shard on disk promotes Source to memory.
	cold.PutTable(&TableMeta{Ref: TableRef{"p", "ds", "DailySales_20260501"}, Type: TableTypeTable})
	mixedRes := cold.SearchCached(SearchRequest{Query: "dlys"})
	require.Equal(t, wantNames, fuzzyNames(mixedRes.Hits))
	assert.Equal(t, "DailySales_20260502", mixedRes.Hits[0].NewestShard)
	assert.Equal(t, SearchSourceMemory, mixedRes.Hits[0].Source)
	assert.Equal(t, 2, mixedRes.Hits[0].ShardCount)
}

func TestFuzzyDatePrefixAndSQLiteTruncation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Now()
	s := fuzzyTestStore(t, dir, now)
	s.PutTableList("p", "ds", []TableSummary{
		{Ref: TableRef{"p", "ds", "ev2026_d1_20260501"}, Type: TableTypeTable},
		{Ref: TableRef{"p", "ds", "events_v3_20260501"}, Type: TableTypeTable},
		{Ref: TableRef{"p", "ds", "mg2025_20260501"}, Type: TableTypeTable},
	})

	checkQueries := func(store *Store) {
		assert.Equal(t, []string{"ev2026_d1_20260501"}, fuzzyNames(store.SearchCached(SearchRequest{Query: "ev2026_d1"}).Hits))
		assert.Equal(t, []string{"events_v3_20260501"}, fuzzyNames(store.SearchCached(SearchRequest{Query: "ev_3", DisableShardCollapse: true}).Hits))
		assert.Equal(t, []string{"mg2025_20260501"}, fuzzyNames(store.SearchCached(SearchRequest{Query: "mg2025"}).Hits))
		mmdd := fuzzyNames(store.SearchCached(SearchRequest{Query: "ev0501"}).Hits)
		assert.Contains(t, mmdd, "events_v3_20260501")
	}
	checkQueries(s)
	require.NoError(t, s.Close())

	cold := fuzzyTestStore(t, dir, now)
	checkQueries(cold)

	// 1,024 earlier shards matching LIKE '%e%v%2%1%' via '2019...' must not crowd
	// out ev_target_21000101 on SQLite before LIMIT.
	start := time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC)
	flood := make([]TableSummary, 0, maxDiskSearchRows+1)
	for i := range maxDiskSearchRows {
		flood = append(flood, TableSummary{
			Ref:  TableRef{"p", "flood", "ev_other_" + start.AddDate(0, 0, i).Format("20060102")},
			Type: TableTypeTable,
		})
	}
	flood = append(flood, TableSummary{
		Ref:  TableRef{"p", "flood", "ev_target_21000101"},
		Type: TableTypeTable,
	})
	cold.PutTableList("p", "flood", flood)
	require.NoError(t, cold.Close())

	reopened := fuzzyTestStore(t, dir, now)
	res := reopened.SearchCached(SearchRequest{Query: "p.flood.ev21"})
	assert.Equal(t, []string{"ev_target_21000101"}, fuzzyNames(res.Hits))
	assert.False(t, res.Truncated)

	// Over maxDiskSearchRows matching rows in SQLite sets Truncated = true.
	plainOver := make([]TableSummary, maxDiskSearchRows+1)
	for i := range plainOver {
		plainOver[i] = TableSummary{
			Ref:  TableRef{"p", "over", fmt.Sprintf("ev_21_%04d", i)},
			Type: TableTypeTable,
		}
	}
	reopened.PutTableList("p", "over", plainOver)
	require.NoError(t, reopened.Close())

	reopened2 := fuzzyTestStore(t, dir, now)
	overRes := reopened2.SearchCached(SearchRequest{Query: "p.over.ev21", Limit: 10})
	assert.Len(t, overRes.Hits, 10)
	assert.True(t, overRes.Truncated)
}

func TestSearchKindsShardGroupOnlyAndTableCacheC6(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Now()
	s := fuzzyTestStore(t, dir, now)
	s.disk.putTable(&TableMeta{Ref: TableRef{"p", "meta", "events_20260501"}, Type: TableTypeTable}, now)
	s.disk.putTable(&TableMeta{Ref: TableRef{"p", "meta", "events_20260502"}, Type: TableTypeTable}, now)
	s.disk.putTable(&TableMeta{Ref: TableRef{"p", "split", "split_20260501"}, Type: TableTypeTable}, now)
	s.PutTableList("p", "lists", []TableSummary{
		{Ref: TableRef{"p", "lists", "solo_20260501"}, Type: TableTypeTable},
		{Ref: TableRef{"p", "lists", "events_plain"}, Type: TableTypeTable},
	})
	require.NoError(t, s.Close())

	cold := fuzzyTestStore(t, dir, now)
	cold.PutTable(&TableMeta{Ref: TableRef{"p", "split", "split_20260502"}, Type: TableTypeTable})

	// C6: collapsed search must not match YYYYMMDD digits in table_cache.
	assert.Empty(t, cold.SearchCached(SearchRequest{Query: "p.meta.605"}).Hits)
	metaHits := cold.SearchCached(SearchRequest{Query: "p.meta.ev"}).Hits
	require.Len(t, metaHits, 1)
	assert.Equal(t, SearchKindShardGroup, metaHits[0].Kind)
	assert.Equal(t, "events_", metaHits[0].Name)
	assert.Equal(t, 2, metaHits[0].ShardCount)
	assert.Equal(t, "events_20260502", metaHits[0].NewestShard)

	// C5: Kinds=[SearchKindShardGroup] retains collapsed groups (including
	// table_cache and mem+disk split groups) and excludes singletons/plain tables.
	for _, query := range []string{"ev", "evts"} {
		grpRes := cold.SearchCached(SearchRequest{Query: query, Kinds: []SearchObjectKind{SearchKindShardGroup}})
		require.Equal(t, []string{"events_"}, fuzzyNames(grpRes.Hits), query)
		assert.Equal(t, SearchKindShardGroup, grpRes.Hits[0].Kind)
	}
	splitRes := cold.SearchCached(SearchRequest{Query: "split", Kinds: []SearchObjectKind{SearchKindShardGroup}})
	require.Equal(t, []string{"split_"}, fuzzyNames(splitRes.Hits))
	assert.Equal(t, 2, splitRes.Hits[0].ShardCount)
	assert.Equal(t, SearchSourceMemory, splitRes.Hits[0].Source)

	assert.Empty(t, cold.SearchCached(SearchRequest{Query: "solo", Kinds: []SearchObjectKind{SearchKindShardGroup}}).Hits)
}

func TestPerProjectRetentionInOrdinaryAndFuzzySearch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = dir
	opts.CacheTTLSeconds = 3600
	opts.BigQueryAPIEnabled = false
	opts.ProjectCacheTTLSeconds = map[string]int{
		"short-proj": 3600,
		"long-proj":  72 * 3600,
		"off-proj":   0,
	}

	seed, err := NewStore(opts, WithClock(func() time.Time { return now }), WithIndexConfig(IndexConfig{RetentionTTL: 48 * time.Hour}))
	require.NoError(t, err)
	seed.PutProjects([]ProjectSummary{{ID: "short-proj"}, {ID: "long-proj"}})
	seed.PutDatasetList("short-proj", []DatasetSummary{{Ref: DatasetRef{"short-proj", "ds_short"}}})
	seed.PutDatasetList("long-proj", []DatasetSummary{{Ref: DatasetRef{"long-proj", "ds_long"}}})
	seed.PutTableList("short-proj", "ds_short", []TableSummary{{Ref: TableRef{"short-proj", "ds_short", "tbl_alpha"}}})
	seed.PutTableList("long-proj", "ds_long", []TableSummary{{Ref: TableRef{"long-proj", "ds_long", "tbl_alpha"}}})
	seed.disk.putTable(&TableMeta{Ref: TableRef{"short-proj", "ds_short", "meta_alpha"}, Type: TableTypeTable}, now)
	seed.disk.putTable(&TableMeta{Ref: TableRef{"long-proj", "ds_long", "meta_alpha"}, Type: TableTypeTable}, now)
	require.NoError(t, seed.Close())

	at60h, err := NewStore(opts, WithClock(func() time.Time { return now.Add(60 * time.Hour) }), WithIndexConfig(IndexConfig{RetentionTTL: 48 * time.Hour}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = at60h.Close() })

	for _, query := range []string{"tbl_alpha", "tla", "meta_alpha", "mla", "ds_", "dsl"} {
		hits := at60h.SearchCached(SearchRequest{Query: query}).Hits
		require.NotEmpty(t, hits, query)
		for _, h := range hits {
			assert.Equal(t, "long-proj", h.Project, "expired short-proj must not leak at 60h for %q", query)
		}
	}
	assert.Equal(t, []string{"long-proj"}, fuzzyNames(at60h.SearchCached(SearchRequest{Query: "proj", Kinds: []SearchObjectKind{SearchKindProject}}).Hits))
	assert.Equal(t, []string{"long-proj"}, fuzzyNames(at60h.SearchCached(SearchRequest{Query: "prj", Kinds: []SearchObjectKind{SearchKindProject}}).Hits))
}

func TestMemoryRoutineAndModelStaticAndExpiry(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.CacheTTLSeconds = 3600
	opts.BigQueryAPIEnabled = false

	cur := now
	s, err := NewStore(opts, WithClock(func() time.Time { return cur }), WithIndexConfig(IndexConfig{RetentionTTL: 24 * time.Hour}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	s.PutRoutine(&RoutineMeta{Ref: TableRef{"p", "ds", "static_proc"}, RoutineType: "PROCEDURE"})
	s.PutModel(&ModelMeta{Ref: TableRef{"p", "ds", "static_model"}, ModelType: "PCA"})

	s.mu.Lock()
	dynRRef := TableRef{"p", "ds", "dyn_proc"}
	dynMRef := TableRef{"p", "ds", "dyn_model"}
	s.routines.putLocked(s, "p.ds.dyn_proc", dynRRef, &RoutineMeta{Ref: dynRRef, RoutineType: "SCALAR_FUNCTION"}, cur, false)
	s.models.putLocked(s, "p.ds.dyn_model", dynMRef, &ModelMeta{Ref: dynMRef, ModelType: "ARIMA"}, cur, false)
	s.mu.Unlock()

	cur = cur.Add(time.Second)
	s.RefreshAll()

	rHits := s.SearchCached(SearchRequest{Query: "static_proc", Kinds: []SearchObjectKind{SearchKindRoutine}}).Hits
	require.Len(t, rHits, 1)
	assert.False(t, rHits[0].Stale, "static PutRoutine must stay non-stale after RefreshAll")

	mHits := s.SearchCached(SearchRequest{Query: "static_model", Kinds: []SearchObjectKind{SearchKindModel}}).Hits
	require.Len(t, mHits, 1)
	assert.False(t, mHits[0].Stale, "static PutModel must stay non-stale after RefreshAll")

	// Advance past RetentionTTL (24h): dynamic routines/models expire, static entries remain.
	cur = cur.Add(25 * time.Hour)
	assert.Empty(t, s.SearchCached(SearchRequest{Query: "dyn_proc", Kinds: []SearchObjectKind{SearchKindRoutine}}).Hits)
	assert.Empty(t, s.SearchCached(SearchRequest{Query: "dyn_model", Kinds: []SearchObjectKind{SearchKindModel}}).Hits)
	assert.Len(t, s.SearchCached(SearchRequest{Query: "static_proc", Kinds: []SearchObjectKind{SearchKindRoutine}}).Hits, 1)
	assert.Len(t, s.SearchCached(SearchRequest{Query: "static_model", Kinds: []SearchObjectKind{SearchKindModel}}).Hits, 1)
}

func TestLiveSearchFuzzyFillSelection(t *testing.T) {
	t.Parallel()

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
		case "/projects/other/datasets/prod_ds_sales/tables":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tables": []map[string]any{
					{"tableReference": map[string]string{"projectId": "other", "datasetId": "prod_ds_sales", "tableId": "pds_orders"}, "type": "TABLE"},
				},
			})
		case "/projects/corp_prod_analytics/datasets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"datasets": []map[string]any{
					{"datasetReference": map[string]string{"projectId": "corp_prod_analytics", "datasetId": "cpa_ds"}},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	t.Cleanup(srv.Close)

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.DefaultProject = "default_proj"
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	s, err := NewStore(
		opts,
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	s.PutDatasetList("default_proj", []DatasetSummary{{Ref: DatasetRef{"default_proj", "unrelated_ds"}}})
	s.PutDatasetList("other", []DatasetSummary{{Ref: DatasetRef{"other", "prod_ds_sales"}}})

	res := s.Search(t.Context(), SearchRequest{Query: "pds"}, nil)
	require.NoError(t, res.Err)
	assert.Contains(t, fuzzyNames(res.Hits), "pds_orders")

	mu.Lock()
	gotPaths := slices.Clone(paths)
	paths = nil
	mu.Unlock()
	require.NotEmpty(t, gotPaths)
	assert.Equal(t, "/projects/other/datasets/prod_ds_sales/tables", gotPaths[0], "fuzzy-matching dataset must be probed ahead of generic default_proj fallback")

	// Fuzzy-matching uncached project is also prioritized for datasets.list fill.
	s.PutProjects([]ProjectSummary{{ID: "aaa_other"}, {ID: "bbb_other"}, {ID: "corp_prod_analytics"}})
	projRes := s.Search(t.Context(), SearchRequest{Query: "cpa", Kinds: []SearchObjectKind{SearchKindDataset}}, nil)
	require.NoError(t, projRes.Err)
	assert.Contains(t, fuzzyNames(projRes.Hits), "cpa_ds")
}

func TestFuzzyTierSIMDParity(t *testing.T) {
	t.Parallel()

	// Exercise all vector chunk boundaries (8, 16, 32, 48, 64) and firstPos == 0 / > 0.
	for n := 2; n <= maxFuzzyRunes; n++ {
		term := strings.Repeat("abc_", (n/4)+1)[:n]
		m := newFuzzyMatcher(term)
		require.NotNil(t, m)

		for _, name := range []string{
			strings.ToUpper(term),
			"xx_" + term + "_yy",
			"xx_" + term + "_é" + term,
			"prefix_" + strings.ReplaceAll(term, "_", "-Aa_") + "_tail",
			strings.Repeat("a", n) + term,
		} {
			pos, nonASCII := firstASCIIFuzzyMatch(name, m.asciiTerm[0], m.firstMask)
			require.False(t, nonASCII)
			require.GreaterOrEqual(t, pos, 0)

			gotScore, gotOK := m.tier(name)
			wantScore, wantOK := m.tierASCIIScalar(name, pos)
			require.Equal(t, wantOK, gotOK, "n=%d name=%q", n, name)
			require.Equal(t, wantScore, gotScore, "n=%d name=%q", n, name)
		}
	}

	const alphabet = "abcXYZ_-"
	rng := rand.New(rand.NewPCG(1337, 7331))
	lengths := []int{2, 3, 7, 8, 9, 15, 16, 17, 31, 32, 33, 48, 63, 64}
	for i := range 1000 {
		qLen := lengths[i%len(lengths)]
		var qb strings.Builder
		qb.Grow(qLen)
		for range qLen {
			c := alphabet[rng.IntN(len(alphabet))]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			qb.WriteByte(c)
		}
		m := newFuzzyMatcher(qb.String())
		require.NotNil(t, m)

		candLen := qLen + rng.IntN(160)
		var cb strings.Builder
		cb.Grow(candLen)
		for j := range candLen {
			if j < qLen && rng.IntN(3) == 0 {
				cb.WriteByte(m.asciiTerm[j])
			} else {
				cb.WriteByte(alphabet[rng.IntN(len(alphabet))])
			}
		}
		// Ensure the query appears as a subsequence inside every generated candidate.
		name := cb.String() + "_" + m.asciiTerm
		pos, nonASCII := firstASCIIFuzzyMatch(name, m.asciiTerm[0], m.firstMask)
		require.False(t, nonASCII)
		require.GreaterOrEqual(t, pos, 0)

		gotScore, gotOK := m.tier(name)
		wantScore, wantOK := m.tierASCIIScalar(name, pos)
		require.Equal(t, wantOK, gotOK, "iter=%d q=%q", i, qb.String())
		require.Equal(t, wantScore, gotScore, "iter=%d q=%q name=%q", i, qb.String(), name)
	}
}
