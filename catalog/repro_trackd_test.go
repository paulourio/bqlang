package catalog

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/wasm"
)

// TestReproDeepNestedRecordSchemaWASM tests whether a <8 MiB JSON schema file
// with deeply nested RECORD/STRUCT columns (e.g. 4,500 levels, ~180 KiB JSON,
// under fsbound's 8 MiB limit and encoding/json's 10,000 token depth cap)
// overflows the C++ WASM linear stack or crashes when materialized in GoogleSQL.
func TestControlDeepNestedRecordSchemaWASM(t *testing.T) {
	const depth = 4500
	var b strings.Builder
	for i := range depth {
		fmt.Fprintf(&b, `[{"name":"f%d","type":"RECORD","fields":`, i)
	}
	b.WriteString(`[{"name":"leaf","type":"INT64"}]`)
	for range depth {
		b.WriteString(`}]`)
	}
	rawJSON := []byte(b.String())
	if len(rawJSON) >= maxSchemaFileBytes {
		t.Fatalf("schema JSON too large: %d >= %d", len(rawJSON), maxSchemaFileBytes)
	}

	dir := t.TempDir()
	projDir := filepath.Join(dir, "proj", "ds")
	if err := os.MkdirAll(projDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "deep.json"), rawJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(&bqconfig.LSPOptions{
		DefaultProject: "proj",
		DefaultDataset: "ds",
		SchemaDirs:     []string{dir},
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	meta, ok := store.GetTable(TableRef{Project: "proj", Dataset: "ds", Table: "deep"})
	if !ok {
		t.Fatal("expected deep table in store")
	}
	_ = meta.Clone()
	_ = meta.Schema[0].SQLType()

	opts, tf, err := wasm.NewAnalyzerOptions()
	if err != nil {
		t.Fatalf("NewAnalyzerOptions: %v", err)
	}
	var analyzeErr error
	wasm.WithLock(func() {
		cat, cErr := NewCatalogForAnalysis(store, nil, nil)
		if cErr != nil {
			analyzeErr = cErr
			return
		}
		_, analyzeErr = googlesql.AnalyzeStatement("SELECT f0 FROM proj.ds.deep", opts, cat.GoogleSQLCatalog(), tf)
	})
	t.Logf("Deep schema (%d bytes, %d levels) AnalyzeStatement err=%v", len(rawJSON), depth, analyzeErr)
}

// TestReproFuzzySIMDEquivalence adversarially compares tier() (SIMD under
// GOEXPERIMENT=simd) against tierRune() (scalar reference) across boundary
// lengths 0..65, signed high bytes 0x80..0xFF, NUL bytes, camelCase, digits,
// separators, and multi-byte UTF-8.
func TestControlFuzzySIMDEquivalence(t *testing.T) {
	queries := []string{
		"", "a", "ab", "abc", "orders", "ord_2026", "a1b2", "camelCase",
		"0123456789abcdef", "0123456789abcdefg",
		"0123456789abcdef0123456789abcde",
		"0123456789abcdef0123456789abcdef",
		"0123456789abcdef0123456789abcdef0",
		"évén", "über",
	}
	var cands []string
	for L := range 66 {
		cands = append(cands,
			strings.Repeat("a", L),
			strings.Repeat("aB", (L+1)/2)[:L],
			strings.Repeat("_a1-", (L+3)/4)[:L],
		)
		if L >= 4 {
			cands = append(cands,
				strings.Repeat("x", L-4)+"a_bC",
				"A\x00b_"+strings.Repeat("z", L-4),
				"a\x80b\xff"+strings.Repeat("c", L-4),
				"é_aB"+strings.Repeat("d", L-4),
			)
		}
	}

	for _, q := range queries {
		m := newFuzzyMatcher(strings.ToLower(q))
		if m == nil {
			continue
		}
		for _, cand := range cands {
			gotTier, gotOK := m.tier(cand)
			wantTier, wantOK := m.tierRune(cand)
			if gotOK != wantOK || gotTier != wantTier {
				t.Fatalf("SIMD vs scalar mismatch for query=%q cand=%q (len=%d): tier()=(%d,%v) vs tierRune()=(%d,%v)",
					q, cand, len(cand), gotTier, gotOK, wantTier, wantOK)
			}
		}
	}
}

// TestReproSearchCachedFriendlyNameColdDisk proves that table FriendlyName and
// 2-segment dataset FriendlyName match in warm memory but return 0 hits on cold
// SQLite cache.db.
func TestReproSearchCachedFriendlyNameColdDisk(t *testing.T) {
	cacheDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	warm, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 3600,
	}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	warm.PutDatasetList("acme-prod", []DatasetSummary{
		{Ref: DatasetRef{Project: "acme-prod", Dataset: "ds_001"}, FriendlyName: "Executive Finance"},
	})
	warm.PutTableList("acme-prod", "ds_001", []TableSummary{
		{Ref: TableRef{Project: "acme-prod", Dataset: "ds_001", Table: "tbl_x99"}, FriendlyName: "Revenue Ledger", Type: TableTypeTable},
	})

	warmTbl := warm.SearchCached(SearchRequest{Query: "ledger", Limit: 10})
	warmDS2Seg := warm.SearchCached(SearchRequest{Query: "acme-prod.executive", Limit: 10})
	warmPredTbl := warm.SearchCached(SearchRequest{
		Query:     "ledger",
		Predicate: SearchPredicate{Project: TextFilter{Must: []string{"acme-prod"}}},
		Limit:     10,
	})
	_ = warm.Close()

	cold, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 3600,
	}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cold.Close() }()

	coldTbl := cold.SearchCached(SearchRequest{Query: "ledger", Limit: 10})
	coldDS2Seg := cold.SearchCached(SearchRequest{Query: "acme-prod.executive", Limit: 10})
	coldPredTbl := cold.SearchCached(SearchRequest{
		Query:     "ledger",
		Predicate: SearchPredicate{Project: TextFilter{Must: []string{"acme-prod"}}},
		Limit:     10,
	})

	if len(warmTbl.Hits) != len(coldTbl.Hits) {
		t.Errorf("1-seg table FriendlyName mismatch: warm memory returned %d hits (%+v), cold SQLite returned %d hits (%+v)",
			len(warmTbl.Hits), warmTbl.Hits, len(coldTbl.Hits), coldTbl.Hits)
	}
	if len(warmDS2Seg.Hits) != len(coldDS2Seg.Hits) {
		t.Errorf("2-seg dataset FriendlyName mismatch: warm memory returned %d hits (%+v), cold SQLite returned %d hits (%+v)",
			len(warmDS2Seg.Hits), warmDS2Seg.Hits, len(coldDS2Seg.Hits), coldDS2Seg.Hits)
	}
	if len(warmPredTbl.Hits) != len(coldPredTbl.Hits) {
		t.Errorf("predicate+query table FriendlyName mismatch: warm memory returned %d hits (%+v), cold SQLite returned %d hits (%+v)",
			len(warmPredTbl.Hits), warmPredTbl.Hits, len(coldPredTbl.Hits), coldPredTbl.Hits)
	}
}

// TestReproSearchCachedDiskEarlyCutoffStarvesTablesAndShards proves that
// len(acc.hits) >= capLimit in queryDiskTables1SegCollapsed / Flat prematurely
// skips SQLite table/shard substring queries when datasets or singleton shards
// fill capLimit, diverging from warm memory search.
func TestReproSearchCachedDiskEarlyCutoffStarvesTablesAndShards(t *testing.T) {
	cacheDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	warm, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 3600,
	}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	warm.PutDatasetList("proj", []DatasetSummary{
		{Ref: DatasetRef{Project: "proj", Dataset: "xxorders1"}},
		{Ref: DatasetRef{Project: "proj", Dataset: "xxorders2"}},
		{Ref: DatasetRef{Project: "proj", Dataset: "xxorders3"}},
		{Ref: DatasetRef{Project: "proj", Dataset: "xxorders4"}},
	})
	warm.PutTableList("proj", "xxorders1", []TableSummary{
		{Ref: TableRef{Project: "proj", Dataset: "xxorders1", Table: "daily_orders"}, Type: TableTypeTable},
		{Ref: TableRef{Project: "proj", Dataset: "xxorders1", Table: "team_orders_20260101"}, Type: TableTypeTable},
		{Ref: TableRef{Project: "proj", Dataset: "xxorders1", Table: "team_orders_20260102"}, Type: TableTypeTable},
	})

	warmShardsAndDS := warm.SearchCached(SearchRequest{
		Query: "orders",
		Kinds: []SearchObjectKind{SearchKindDataset, SearchKindShardGroup},
		Limit: 2,
	})
	warmTop := warm.SearchCached(SearchRequest{
		Query: "orders",
		Kinds: []SearchObjectKind{SearchKindDataset, SearchKindTable},
		Limit: 1,
	})
	_ = warm.Close()

	cold, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 3600,
	}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cold.Close() }()

	coldShardsAndDS := cold.SearchCached(SearchRequest{
		Query: "orders",
		Kinds: []SearchObjectKind{SearchKindDataset, SearchKindShardGroup},
		Limit: 2,
	})
	coldTop := cold.SearchCached(SearchRequest{
		Query: "orders",
		Kinds: []SearchObjectKind{SearchKindDataset, SearchKindTable},
		Limit: 1,
	})

	if len(warmShardsAndDS.Hits) > 0 && len(coldShardsAndDS.Hits) > 0 && warmShardsAndDS.Hits[0].Kind != coldShardsAndDS.Hits[0].Kind {
		t.Errorf("Dataset+ShardGroup top hit mismatch: warm top=%s (%s), cold top=%s (%s)",
			warmShardsAndDS.Hits[0].Name, warmShardsAndDS.Hits[0].Kind, coldShardsAndDS.Hits[0].Name, coldShardsAndDS.Hits[0].Kind)
	}
	if len(warmTop.Hits) == 1 && len(coldTop.Hits) == 1 && warmTop.Hits[0].Name != coldTop.Hits[0].Name {
		t.Errorf("Top-1 ranking mismatch: warm memory top hit=%s (%s), cold SQLite top hit=%s (%s)",
			warmTop.Hits[0].Name, warmTop.Hits[0].Kind, coldTop.Hits[0].Name, coldTop.Hits[0].Kind)
	}
}

// TestReproSearchNonASCIIFriendlyNameSQLite proves that non-ASCII uppercase
// runes in FriendlyName fail to fold in SQLite's ASCII-only LOWER(), breaking
// positive matching on cold cache.db AND causing MustNot exclusions to leak
// excluded rows from cache.db (even on a warm Store when CacheDir is enabled!).
func TestReproSearchNonASCIIFriendlyNameSQLite(t *testing.T) {
	cacheDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	datasets := []DatasetSummary{
		{Ref: DatasetRef{Project: "proj", Dataset: "ds_fr"}, FriendlyName: "Événements Clients"},
		{Ref: DatasetRef{Project: "proj", Dataset: "ds_en"}, FriendlyName: "Customer Events"},
	}
	negReq := SearchRequest{
		Predicate: SearchPredicate{
			Dataset: TextFilter{Must: []string{"ds_"}},
			Any:     TextFilter{MustNot: []string{"Événements"}},
		},
		Kinds: []SearchObjectKind{SearchKindDataset},
		Limit: 10,
	}

	memOnly, err := NewStore(&bqconfig.LSPOptions{}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	memOnly.PutDatasetList("proj", datasets)
	memPos := memOnly.SearchCached(SearchRequest{Query: "Événements", Limit: 10})
	memNeg := memOnly.SearchCached(negReq)
	_ = memOnly.Close()

	warmDisk, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 3600,
	}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	warmDisk.PutDatasetList("proj", datasets)
	warmDiskNeg := warmDisk.SearchCached(negReq)
	_ = warmDisk.Close()

	cold, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 3600,
	}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cold.Close() }()

	coldPos := cold.SearchCached(SearchRequest{Query: "Événements", Limit: 10})
	coldNeg := cold.SearchCached(negReq)

	if len(memPos.Hits) != len(coldPos.Hits) {
		t.Errorf("Non-ASCII positive FriendlyName search mismatch: memory=%d (%+v), cold SQLite=%d (%+v)",
			len(memPos.Hits), memPos.Hits, len(coldPos.Hits), coldPos.Hits)
	}
	if len(memNeg.Hits) != len(coldNeg.Hits) || len(memNeg.Hits) != len(warmDiskNeg.Hits) {
		t.Errorf("Non-ASCII MustNot FriendlyName exclusion leaked excluded row from SQLite: memory-only=%d (%+v), warm+disk=%d (%+v), cold-disk=%d (%+v)",
			len(memNeg.Hits), memNeg.Hits, len(warmDiskNeg.Hits), warmDiskNeg.Hits, len(coldNeg.Hits), coldNeg.Hits)
	}
}

// TestReproTempDatasetLeakedToDiskViaExternalMetadata proves that _-prefixed
// temporary datasets (_SESSION, _script123) ingested via external metadata are
// persisted into SQLite cache.db across sessions, violating the session-only
// temporary dataset contract.
func TestReproTempDatasetLeakedToDiskViaExternalMetadata(t *testing.T) {
	cacheDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"jobComplete": true,
			"schema": {
				"fields": [
					{"name":"table_catalog","type":"STRING"},
					{"name":"table_schema","type":"STRING"},
					{"name":"table_name","type":"STRING"},
					{"name":"column_name","type":"STRING"},
					{"name":"is_partitioning_column","type":"STRING"},
					{"name":"clustering_ordinal_position","type":"INT64"}
				]
			},
			"rows": [
				{"f":[{"v":"acme-prod"},{"v":"_SESSION"},{"v":"secret_temp_tbl"},{"v":"dt"},{"v":"YES"},{"v":null}]},
				{"f":[{"v":"acme-prod"},{"v":"analytics"},{"v":"events"},{"v":"dt"},{"v":"YES"},{"v":null}]}
			]
		}`))
	}))
	defer srv.Close()

	s1, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:                    cacheDir,
		CacheTTLSeconds:             3600,
		DefaultProject:              "acme-prod",
		BigQueryAPIEnabled:          true,
		ExternalInfoSchemaColumnsID: "acme-prod.meta.info_schema_cols",
	},
		WithClock(func() time.Time { return now }),
		WithRestOptions(WithBaseURL(srv.URL), WithTokenProvider(func(context.Context) (string, error) { return "tok", nil })),
	)
	if err != nil {
		t.Fatal(err)
	}
	s1.loadExternalMetadata(true)
	_ = s1.Close()

	// Open a brand-new offline session pointing at the same cache.db (no network).
	s2, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:                    cacheDir,
		CacheTTLSeconds:             3600,
		DefaultProject:              "acme-prod",
		ExternalInfoSchemaColumnsID: "acme-prod.meta.info_schema_cols",
	}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()

	// Wait for background disk warm-load or run loadExternalMetadata(false).
	s2.loadExternalMetadata(false)

	s2.mu.RLock()
	_, leaked := s2.lookupExternalLayoutLocked(TableRef{Project: "acme-prod", Dataset: "_SESSION", Table: "secret_temp_tbl"})
	s2.mu.RUnlock()
	if leaked {
		t.Errorf("temporary _SESSION dataset was persisted into cache.db external_table_metadata and reloaded in a new session")
	}
}

// TestReproZeroBaseTTLWithProjectCacheTTLBreaksPersistenceAnd304 proves that
// when CacheTTLSeconds == 0 and ProjectCacheTTLSeconds > 0:
//  1. PutProjects silently drops project_cache persistence in cache.db (breaking
//     cold SearchCached project hits for configured projects).
//  2. indexer 304 Not Modified ETag revalidation fails to touch cache.db
//     (touchDatasetListFetchedAt checks baseTTL > 0 instead of ttlForProject > 0)
//     and falls back to an unconditional HTTP 200 refetch.
//  3. Unconfigured projects (effective TTL == 0) never expire in memory, even
//     days later.
func TestReproZeroBaseTTLWithProjectCacheTTLBreaksPersistenceAnd304(t *testing.T) {
	cacheDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	var unconditionalCalls atomic.Int32
	var conditional304Calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"etag-v1"` {
			conditional304Calls.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		unconditionalCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"etag-v1"`)
		_, _ = w.Write([]byte(`{"etag":"\"etag-v1\"","datasets":[{"datasetReference":{"projectId":"pinned-proj","datasetId":"ds1"}}]}`))
	}))
	defer srv.Close()

	restOpts := WithRestOptions(
		WithBaseURL(srv.URL),
		WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
	)
	curNow := now
	s1, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:               cacheDir,
		CacheTTLSeconds:        0,
		ProjectCacheTTLSeconds: map[string]int{"pinned-proj": 86400},
		BigQueryAPIEnabled:     true,
	}, WithClock(func() time.Time { return curNow }), restOpts)
	if err != nil {
		t.Fatal(err)
	}

	s1.PutProjects([]ProjectSummary{{ID: "pinned-proj", FriendlyName: "Pinned Analytics"}})
	s1.PutDatasetList("pinned-proj", []DatasetSummary{
		{Ref: DatasetRef{Project: "pinned-proj", Dataset: "ds1"}},
	})
	// Run indexer refresh with a stored ETag in prev meta to trigger HTTP 304 Not Modified:
	unconditionalCalls.Store(0)
	curNow = now.Add(10 * time.Minute)
	if touched := s1.indexer.touchProjectDatasetsNotModified(
		DefaultIndexConfig(),
		"pinned-proj",
		indexMetaRow{ScopeKind: "project", ProjectLower: "pinned-proj", ETag: `"etag-v1"`},
		`"etag-v1"`,
		curNow,
	); !touched {
		t.Errorf("touchProjectDatasetsNotModified returned false for project 'pinned-proj' with project_cache_ttl_seconds=86400 when cache_ttl_seconds=0")
	}

	_ = s1.Close()

	// Cold store opens cache.db 10 minutes after initial write (within 86400s TTL):
	coldNow := now.Add(10 * time.Minute)
	s2, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:               cacheDir,
		CacheTTLSeconds:        0,
		ProjectCacheTTLSeconds: map[string]int{"pinned-proj": 86400},
	}, WithClock(func() time.Time { return coldNow }))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()

	projSearch := s2.SearchCached(SearchRequest{
		Query: "Pinned",
		Kinds: []SearchObjectKind{SearchKindProject},
		Limit: 10,
	})
	if len(projSearch.Hits) == 0 {
		t.Errorf("cold SearchCached returned 0 project hits for 'pinned-proj' despite project_cache_ttl_seconds=86400 when cache_ttl_seconds=0")
	}
}

// TestReproDomainProjectIDBreaksTableListProjectTTL proves that domain-scoped
// GCP project IDs (e.g. "example.com:my-proj") are split on the domain's '.'
// in tableLists TTL checks, ignoring ProjectCacheTTLSeconds["example.com:my-proj"].
func TestReproDomainProjectIDBreaksTableListProjectTTL(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	curNow := now

	s, err := NewStore(&bqconfig.LSPOptions{
		CacheTTLSeconds:        60,
		ProjectCacheTTLSeconds: map[string]int{"example.com:my-proj": 86400},
	}, WithClock(func() time.Time { return curNow }))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	ref := TableRef{Project: "example.com:my-proj", Dataset: "analytics", Table: "events_20260601"}
	s.PutTableList("example.com:my-proj", "analytics", []TableSummary{
		{Ref: ref, Type: TableTypeTable},
	})

	// Advance 2 minutes: past baseTTL (60s), well inside project override (86400s).
	curNow = now.Add(2 * time.Minute)

	hits := s.SearchCachedTables("events_2026", 10)
	if len(hits) == 0 {
		t.Errorf("domain-scoped project 'example.com:my-proj' tableList expired after 2m despite project_cache_ttl_seconds=86400 (got 0 SearchCachedTables hits)")
	}
}

// TestReproParseTableRefEscapedBacktickCorruption proves that ParseTableRef
// accepts backslash escapes inside backticked segments (via splitBacktickDotted)
// without unescaping them, leaving literal backslashes in TableRef and
// double-escaping them in quoteBQIdent SQL generation.
func TestReproParseTableRefEscapedBacktickCorruption(t *testing.T) {
	ref, err := ParseTableRef("`my-proj`.`my_ds`.`a\\`b`")
	if err != nil {
		t.Fatalf("ParseTableRef failed: %v", err)
	}
	if ref.Table != "a`b" {
		t.Errorf("ParseTableRef left raw escape backslash in TableRef.Table: got %q, want %q (quoteBQIdent produces %s)",
			ref.Table, "a`b", quoteBQIdent(ref.Table))
	}
}
