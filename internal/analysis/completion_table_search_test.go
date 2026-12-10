package analysis_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

func findCompletionByDetail(t *testing.T, list *analysis.CompletionList, detail string) analysis.CompletionItem {
	t.Helper()
	require.NotNil(t, list)

	for _, it := range list.Items {
		if it.Detail == detail {
			return it
		}
	}

	details := make([]string, 0, len(list.Items))
	for _, it := range list.Items {
		details = append(details, it.Label+" -> "+it.Detail)
	}
	t.Fatalf("no completion item with detail %q in %v", detail, details)

	return analysis.CompletionItem{}
}

func TestRootTableCompletionSearchesAllCachedProjectsAndDatasets(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "default_proj"
	opts.DefaultDataset = "default_ds"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = cacheDir
	opts.CacheTTLSeconds = 3600

	// Populate persistent disk cache with tables from other projects/datasets,
	// then close it so the engine opens with cold memory. The listings are
	// ten days old: a dataset listed (opened) recently is in use, and an
	// empty FROM offers its tables.
	seedStore, err := catalog.NewStore(opts, catalog.WithClock(func() time.Time { return time.Now().Add(-10 * 24 * time.Hour) }))
	require.NoError(t, err)
	seedStore.PutTableList("project", "dataset", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "project", Dataset: "dataset", Table: "name"}, Type: catalog.TableTypeTable, FriendlyName: "Primary name table"},
		{Ref: catalog.TableRef{Project: "project", Dataset: "dataset", Table: "name_another"}, Type: catalog.TableTypeView},
		{Ref: catalog.TableRef{Project: "project", Dataset: "dataset", Table: "daily_name"}, Type: catalog.TableTypeTable},
	})
	seedStore.PutTableList("my-proj", "sales", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "my-proj", Dataset: "sales", Table: "name_sales"}, Type: catalog.TableTypeTable},
		{Ref: catalog.TableRef{Project: "my-proj", Dataset: "sales", Table: "shared_tbl"}, Type: catalog.TableTypeTable},
	})
	seedStore.PutTableList("example.com:corp-proj", "finance", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "example.com:corp-proj", Dataset: "finance", Table: "name_ledger"}, Type: catalog.TableTypeTable},
		{Ref: catalog.TableRef{Project: "example.com:corp-proj", Dataset: "finance", Table: "shared_tbl"}, Type: catalog.TableTypeTable},
	})
	require.NoError(t, seedStore.Close())

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Also seed in-memory tables in other projects (including a hyphenated project
	// like bigquery-public-data.samples.shakespeare).
	store.PutTable(&catalog.TableMeta{
		Ref:         catalog.TableRef{Project: "mem_proj", Dataset: "mem_ds", Table: "name_mem"},
		Type:        catalog.TableTypeTable,
		Description: "In-memory table doc",
	})
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "bigquery-public-data", Dataset: "samples", Table: "shakespeare"},
		Type: catalog.TableTypeTable,
	})

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	completeDoc := func(name, doc string) (*analysis.CompletionList, string) {
		cursor := strings.Index(doc, "|")
		require.GreaterOrEqual(t, cursor, 0)
		src := doc[:cursor] + doc[cursor+1:]
		uri := fmt.Sprintf("file:///%s.sql", name)
		eng.OpenDocument(uri, src, 1, nil)
		t.Cleanup(func() { eng.CloseDocument(uri) })

		list, compErr := eng.Complete(t.Context(), uri, syntax.NewLineIndex(src).PositionAt(cursor))
		require.NoError(t, compErr)
		require.NotNil(t, list)

		return list, src
	}

	t.Run("empty root FROM does not dump other-project disk tables and marks incomplete", func(t *testing.T) {
		t.Parallel()

		list, _ := completeDoc("empty_from", "SELECT * FROM |")
		assert.True(t, list.IsIncomplete)
		for _, it := range list.Items {
			assert.NotEqual(t, "project.dataset.name", it.Detail)
			assert.NotEqual(t, "my-proj.sales.name_sales", it.Detail)
		}
	})

	t.Run("in-memory foreign table displays short label and inserts full backticked table id", func(t *testing.T) {
		t.Parallel()

		list, src := completeDoc("shakespeare_mem", "SELECT * FROM shakespeare|")
		var matches []analysis.CompletionItem
		for _, it := range list.Items {
			if it.Label == "shakespeare" {
				matches = append(matches, it)
			}
		}

		require.Len(t, matches, 1, "must not emit an invalid bare shakespeare item alongside the qualified one")
		assert.Equal(t, "bigquery-public-data.samples.shakespeare", matches[0].Detail)
		require.NotNil(t, matches[0].LabelDetails)
		assert.Equal(t, "bigquery-public-data.samples.shakespeare", matches[0].LabelDetails.Description)
		assert.Equal(t, "SELECT * FROM `bigquery-public-data.samples.shakespeare`", applyCompletionEdit(t, src, matches[0]))
	})

	t.Run("same-named tables across different projects both survive deduplication", func(t *testing.T) {
		t.Parallel()

		list, src := completeDoc("same_name_dedup", "SELECT * FROM shared_tbl|")
		sales := findCompletionByDetail(t, list, "my-proj.sales.shared_tbl")
		finance := findCompletionByDetail(t, list, "example.com:corp-proj.finance.shared_tbl")

		assert.Equal(t, "shared_tbl", sales.Label)
		assert.Equal(t, "shared_tbl", finance.Label)
		assert.Equal(t, "SELECT * FROM `my-proj.sales.shared_tbl`", applyCompletionEdit(t, src, sales))
		assert.Equal(t, "SELECT * FROM `example.com:corp-proj.finance.shared_tbl`", applyCompletionEdit(t, src, finance))
	})

	t.Run("unquoted table name suggests qualified tables across all cached projects and datasets", func(t *testing.T) {
		t.Parallel()

		list, src := completeDoc("unquoted_name", "SELECT * FROM name|")
		assert.False(t, list.IsIncomplete)

		exact := findCompletionByDetail(t, list, "project.dataset.name")
		another := findCompletionByDetail(t, list, "project.dataset.name_another")
		memItem := findCompletionByDetail(t, list, "mem_proj.mem_ds.name_mem")
		hyphen := findCompletionByDetail(t, list, "my-proj.sales.name_sales")
		domain := findCompletionByDetail(t, list, "example.com:corp-proj.finance.name_ledger")
		wordBoundary := findCompletionByDetail(t, list, "project.dataset.daily_name")

		// Labels show the concise table name while Detail/LabelDetails carry the full path.
		assert.Equal(t, "name", exact.Label)
		assert.Equal(t, "name_another", another.Label)
		assert.Equal(t, "name_sales", hyphen.Label)

		// Ranking: exact < prefix < word-boundary.
		assert.Less(t, exact.SortText, another.SortText)
		assert.Less(t, another.SortText, wordBoundary.SortText)

		// FilterText starts with the table name so editors match "name" at index 0.
		assert.Equal(t, "name project.dataset.name", exact.FilterText)
		assert.Equal(t, "name_another project.dataset.name_another", another.FilterText)
		assert.Equal(t, "name_sales my-proj.sales.name_sales", hyphen.FilterText)

		// Enriched docs from FriendlyName (disk) and Description (memory).
		require.NotNil(t, exact.Documentation)
		assert.Equal(t, "Primary name table", exact.Documentation.Value)
		require.NotNil(t, memItem.Documentation)
		assert.Equal(t, "In-memory table doc", memItem.Documentation.Value)

		// Plain identifiers insert unquoted; hyphenated and domain-scoped projects
		// are automatically wrapped in backticks.
		assert.Equal(t, "SELECT * FROM project.dataset.name", applyCompletionEdit(t, src, exact))
		assert.Equal(t, "SELECT * FROM project.dataset.name_another", applyCompletionEdit(t, src, another))
		assert.Equal(t, "SELECT * FROM `my-proj.sales.name_sales`", applyCompletionEdit(t, src, hyphen))
		assert.Equal(t, "SELECT * FROM `example.com:corp-proj.finance.name_ledger`", applyCompletionEdit(t, src, domain))
	})

	t.Run("inside backticks inserts qualified path without duplicate backticks", func(t *testing.T) {
		t.Parallel()

		listOpen, srcOpen := completeDoc("bt_open", "SELECT * FROM `name|")
		hyphenOpen := findCompletionByDetail(t, listOpen, "my-proj.sales.name_sales")
		assert.Equal(t, "SELECT * FROM `my-proj.sales.name_sales", applyCompletionEdit(t, srcOpen, hyphenOpen))

		listClosed, srcClosed := completeDoc("bt_closed", "SELECT * FROM `name|`")
		hyphenClosed := findCompletionByDetail(t, listClosed, "my-proj.sales.name_sales")
		assert.Equal(t, "SELECT * FROM `my-proj.sales.name_sales`", applyCompletionEdit(t, srcClosed, hyphenClosed))
	})

	t.Run("single character query marks incomplete and matches prefixes only", func(t *testing.T) {
		t.Parallel()

		list, _ := completeDoc("one_char", "SELECT * FROM n|")
		assert.True(t, list.IsIncomplete)
		var details []string
		for _, it := range list.Items {
			details = append(details, it.Detail)
		}
		assert.Contains(t, details, "project.dataset.name")
		assert.NotContains(t, details, "project.dataset.daily_name")
	})

	t.Run("JOIN and INSERT INTO also suggest cross-project cached tables", func(t *testing.T) {
		t.Parallel()

		joinList, joinSrc := completeDoc("join_search", "SELECT * FROM default_tbl JOIN name|")
		joinItem := findCompletionByDetail(t, joinList, "project.dataset.name")
		assert.Equal(t, "SELECT * FROM default_tbl JOIN project.dataset.name", applyCompletionEdit(t, joinSrc, joinItem))

		intoList, intoSrc := completeDoc("into_search", "INSERT INTO name|")
		intoItem := findCompletionByDetail(t, intoList, "my-proj.sales.name_sales")
		assert.Equal(t, "INSERT INTO `my-proj.sales.name_sales`", applyCompletionEdit(t, intoSrc, intoItem))
	})
}

func TestRootTableCompletionSearchCapAndIsIncomplete(t *testing.T) {
	t.Parallel()

	newEngineWithCount := func(n int) *analysis.Engine {
		opts := bqconfig.DefaultLSPOptions()
		opts.BigQueryAPIEnabled = false
		opts.CacheDir = ""
		store, err := catalog.NewStore(opts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		tables := make([]catalog.TableSummary, n)
		for i := range n {
			tables[i] = catalog.TableSummary{
				Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("bulk_tbl_%03d", i)},
				Type: catalog.TableTypeTable,
			}
		}
		store.PutTableList("p", "d", tables)

		eng, err := analysis.NewEngine(store, opts)
		require.NoError(t, err)

		return eng
	}

	countQualified := func(list *analysis.CompletionList) int {
		n := 0
		for _, it := range list.Items {
			if strings.HasPrefix(it.Detail, "p.d.bulk_tbl_") {
				n++
			}
		}

		return n
	}

	const sql = "SELECT * FROM bulk_tbl"
	pos := syntax.Position{Line: 0, Character: len(sql)}

	// Control: 50 matching tables fit within the cap and are complete.
	engControl := newEngineWithCount(50)
	engControl.OpenDocument("file:///cap_control.sql", sql, 1, nil)
	listControl, err := engControl.Complete(t.Context(), "file:///cap_control.sql", pos)
	require.NoError(t, err)
	assert.Equal(t, 50, countQualified(listControl))
	assert.False(t, listControl.IsIncomplete)

	// Over the bound: 51 matching tables cap at 50 and mark IsIncomplete so
	// editors re-query as the user types more characters.
	engOver := newEngineWithCount(51)
	engOver.OpenDocument("file:///cap_over.sql", sql, 1, nil)
	listOver, err := engOver.Complete(t.Context(), "file:///cap_over.sql", pos)
	require.NoError(t, err)
	assert.Equal(t, 50, countQualified(listOver))
	assert.True(t, listOver.IsIncomplete)
}

func TestCompletionNumberedAndDigitLeadingProjectIDs(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = false
	opts.DefaultProject = "def-proj"
	opts.DefaultDataset = "def_ds"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "acme-analytics-419203", Dataset: "raw", Table: "events"},
		Type: catalog.TableTypeTable,
	})
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "corp-2a", Dataset: "raw", Table: "orders"},
		Type: catalog.TableTypeTable,
	})

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	tests := []struct {
		name      string
		sql       string
		wantLabel string
	}{
		{
			name:      "numbered project trailing dot lists datasets",
			sql:       "SELECT * FROM acme-analytics-419203.",
			wantLabel: "raw",
		},
		{
			name:      "numbered project partial dataset",
			sql:       "SELECT * FROM acme-analytics-419203.ra",
			wantLabel: "raw",
		},
		{
			name:      "numbered project dataset trailing dot lists tables",
			sql:       "SELECT * FROM acme-analytics-419203.raw.",
			wantLabel: "events",
		},
		{
			name:      "digit-leading hyphenated project trailing dot lists datasets",
			sql:       "SELECT * FROM corp-2a.",
			wantLabel: "raw",
		},
		{
			name:      "digit-leading hyphenated project dataset trailing dot lists tables",
			sql:       "SELECT * FROM corp-2a.raw.",
			wantLabel: "orders",
		},
	}

	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			uri := fmt.Sprintf("file:///maj01_comp_%d.sql", i)
			require.NoError(t, eng.OpenDocument(uri, tc.sql, 1, nil))

			list, compErr := eng.Complete(t.Context(), uri, syntax.Position{Line: 0, Character: len(tc.sql)})
			require.NoError(t, compErr)
			require.NotNil(t, list)

			var labels []string
			for _, it := range list.Items {
				labels = append(labels, it.Label)
			}
			assert.Contains(t, labels, tc.wantLabel)
		})
	}
}

func TestTablePathCompletionUsesCatalogSearchIndex(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	now := time.Now()
	seedClock := now.Add(-2 * time.Hour)

	seedOpts := bqconfig.DefaultLSPOptions()
	seedOpts.DefaultProject = "proj-a"
	seedOpts.DefaultDataset = ""
	seedOpts.BigQueryAPIEnabled = false
	seedOpts.CacheDir = cacheDir
	seedOpts.CacheTTLSeconds = 300 // 5-minute TTL; SWR retention is 30 days.

	seedStore, err := catalog.NewStore(seedOpts, catalog.WithClock(func() time.Time { return seedClock }))
	require.NoError(t, err)
	seedStore.PutProjects([]catalog.ProjectSummary{
		{ID: "proj-a"},
		{ID: "proj-b"},
		{ID: "z-prio"},
		{ID: "m-star"},
		{ID: "a-normal"},
	})
	seedStore.PutDatasetList("proj-a", []catalog.DatasetSummary{
		{Ref: catalog.DatasetRef{Project: "proj-a", Dataset: "analytics"}},
	})
	seedStore.PutDatasetList("proj-b", []catalog.DatasetSummary{
		{Ref: catalog.DatasetRef{Project: "proj-b", Dataset: "sales"}},
	})
	seedStore.PutTableList("proj-a", "analytics", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "proj-a", Dataset: "analytics", Table: "accounts"}, Type: catalog.TableTypeTable},
		{Ref: catalog.TableRef{Project: "proj-a", Dataset: "analytics", Table: "prod_ds_orders"}, Type: catalog.TableTypeTable},
		{Ref: catalog.TableRef{Project: "proj-a", Dataset: "analytics", Table: "events_20260101"}, Type: catalog.TableTypeTable},
		{Ref: catalog.TableRef{Project: "proj-a", Dataset: "analytics", Table: "events_20260102"}, Type: catalog.TableTypeTable},
		{Ref: catalog.TableRef{Project: "proj-a", Dataset: "analytics", Table: "events_20260103"}, Type: catalog.TableTypeTable},
	})
	seedStore.PutTableList("proj-b", "sales", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "proj-b", Dataset: "sales", Table: "audit_log"}, Type: catalog.TableTypeTable},
	})
	seedStore.PutTableList("a-normal", "ds", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "a-normal", Dataset: "ds", Table: "shared_metric"}, Type: catalog.TableTypeTable},
	})
	seedStore.PutTableList("z-prio", "ds", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "z-prio", Dataset: "ds", Table: "shared_metric"}, Type: catalog.TableTypeTable},
	})
	seedStore.PutTableList("m-star", "hot", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "m-star", Dataset: "hot", Table: "shared_metric"}, Type: catalog.TableTypeTable},
	})
	require.NoError(t, seedStore.Close())

	// Reopen 2 hours later: legacy SearchCachedTables returns nothing because
	// 2h > 5m cache_ttl_seconds, while M19 SWR index retains entries for 30 days.
	liveStore, err := catalog.NewStore(seedOpts, catalog.WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = liveStore.Close() })

	liveStore.SetIndexConfig(catalog.IndexConfig{
		PriorityProjects: []string{"z-prio"},
		PriorityDatasets: []catalog.DatasetRef{{Project: "m-star", Dataset: "hot"}},
	})
	require.Empty(t, liveStore.SearchCachedTables("a", 50), "control: legacy SearchCachedTables expires after cache_ttl_seconds")

	eng, err := analysis.NewEngine(liveStore, seedOpts)
	require.NoError(t, err)

	completeDoc := func(name, doc string) (*analysis.CompletionList, string) {
		cursor := strings.Index(doc, "|")
		require.GreaterOrEqual(t, cursor, 0)
		src := doc[:cursor] + doc[cursor+1:]
		uri := fmt.Sprintf("file:///idx_%s.sql", name)
		eng.OpenDocument(uri, src, 1, nil)
		t.Cleanup(func() { eng.CloseDocument(uri) })

		list, compErr := eng.Complete(t.Context(), uri, syntax.NewLineIndex(src).PositionAt(cursor))
		require.NoError(t, compErr)
		require.NotNil(t, list)

		return list, src
	}

	t.Run("SWR index powers both unquoted FROM a and backticked FROM `a past cache_ttl_seconds", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name string
			doc  string
			want string
		}{
			{"unquoted", "SELECT * FROM a|", "SELECT * FROM `proj-b.sales.audit_log`"},
			{"backticked", "SELECT * FROM `a|", "SELECT * FROM `proj-b.sales.audit_log"},
		} {
			list, src := completeDoc(tc.name, tc.doc)
			audit := findCompletionByDetail(t, list, "proj-b.sales.audit_log")
			_ = findCompletionByDetail(t, list, "proj-a.analytics.accounts")
			assert.Equal(t, tc.want, applyCompletionEdit(t, src, audit))
		}
	})

	t.Run("cross-project one-segment dataset path rewrites full path", func(t *testing.T) {
		t.Parallel()

		listUnq, srcUnq := completeDoc("sales_unq", "SELECT * FROM sales.a|")
		auditUnq := findCompletionByDetail(t, listUnq, "proj-b.sales.audit_log")
		assert.Equal(t, "SELECT * FROM `proj-b.sales.audit_log`", applyCompletionEdit(t, srcUnq, auditUnq))
		assert.True(t, strings.HasPrefix(auditUnq.FilterText, "sales.audit_log"))

		listBT, srcBT := completeDoc("sales_bt", "SELECT * FROM `sales.a|")
		auditBT := findCompletionByDetail(t, listBT, "proj-b.sales.audit_log")
		assert.Equal(t, "SELECT * FROM `proj-b.sales.audit_log", applyCompletionEdit(t, srcBT, auditBT))
		assert.True(t, strings.HasPrefix(auditBT.FilterText, "sales.audit_log"))
	})

	t.Run("two-segment qualified path reads SWR index past cache_ttl_seconds", func(t *testing.T) {
		t.Parallel()

		list, src := completeDoc("two_seg_swr", "SELECT * FROM proj-b.sales.a|")
		audit := findCompletionByDetail(t, list, "proj-b.sales.audit_log (TABLE)")
		assert.Equal(t, "SELECT * FROM proj-b.sales.audit_log", applyCompletionEdit(t, src, audit))
	})

	t.Run("subsequence abbreviation matches indexed tables", func(t *testing.T) {
		t.Parallel()

		list, src := completeDoc("fuzzy_abbr", "SELECT * FROM pdsord|")
		item := findCompletionByDetail(t, list, "proj-a.analytics.prod_ds_orders")
		assert.Equal(t, "SELECT * FROM `proj-a.analytics.prod_ds_orders`", applyCompletionEdit(t, src, item))
	})

	t.Run("date-sharded tables collapse into wildcard group and expand on digit query", func(t *testing.T) {
		t.Parallel()

		listRoot, srcRoot := completeDoc("shard_root", "SELECT * FROM events|")
		grp := findCompletionByDetail(t, listRoot, "proj-a.analytics.events_*")
		assert.Equal(t, "events_*", grp.Label)
		assert.Equal(t, "SELECT * FROM `proj-a.analytics.events_*`", applyCompletionEdit(t, srcRoot, grp))

		listQualUnq, srcQualUnq := completeDoc("shard_qual_unq", "SELECT * FROM proj-a.analytics.ev|")
		grpUnq := findCompletionByDetail(t, listQualUnq, "proj-a.analytics.events_*")
		assert.Equal(t, "SELECT * FROM `proj-a.analytics.events_*`", applyCompletionEdit(t, srcQualUnq, grpUnq))

		listQualBT, srcQualBT := completeDoc("shard_qual_bt", "SELECT * FROM `proj-a.analytics.ev|")
		grpBT := findCompletionByDetail(t, listQualBT, "proj-a.analytics.events_*")
		assert.Equal(t, "SELECT * FROM `proj-a.analytics.events_*", applyCompletionEdit(t, srcQualBT, grpBT))

		listDigits, _ := completeDoc("shard_digits", "SELECT * FROM events_2026|")
		_ = findCompletionByDetail(t, listDigits, "proj-a.analytics.events_20260103")
	})

	t.Run("priority datasets and priority projects rank ahead of normal projects", func(t *testing.T) {
		t.Parallel()

		list, _ := completeDoc("priority_rank", "SELECT * FROM shared_metric|")
		star := findCompletionByDetail(t, list, "m-star.hot.shared_metric")
		prio := findCompletionByDetail(t, list, "z-prio.ds.shared_metric")
		norm := findCompletionByDetail(t, list, "a-normal.ds.shared_metric")

		assert.Less(t, star.SortText, prio.SortText)
		assert.Less(t, prio.SortText, norm.SortText)
	})

	t.Run("CompleteWithHooks reports catalog search progress and coverage", func(t *testing.T) {
		t.Parallel()

		const src = "SELECT * FROM a"
		uri := "file:///idx_hooks.sql"
		eng.OpenDocument(uri, src, 1, nil)
		t.Cleanup(func() { eng.CloseDocument(uri) })

		snap, snapErr := eng.Snapshot(uri)
		require.NoError(t, snapErr)

		var events []analysis.CatalogSearchProgress
		_, compErr := snap.CompleteWithHooks(context.Background(), syntax.Position{Line: 0, Character: len(src)}, analysis.CompletionHooks{
			OnCatalogSearch: func(p analysis.CatalogSearchProgress) {
				events = append(events, p)
			},
		})
		require.NoError(t, compErr)
		require.Len(t, events, 1)
		assert.Equal(t, "a", events[0].Query)
		assert.Equal(t, catalog.SearchPhaseDone, events[0].Phase)
		assert.GreaterOrEqual(t, events[0].Matches, 2)
		assert.GreaterOrEqual(t, events[0].Coverage.IndexedDatasets, 2)
	})
}

func TestQualifiedTableCompletionCapAndIsIncomplete(t *testing.T) {
	t.Parallel()

	newEngineWithCount := func(n int) *analysis.Engine {
		opts := bqconfig.DefaultLSPOptions()
		opts.BigQueryAPIEnabled = false
		opts.CacheDir = ""
		store, err := catalog.NewStore(opts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		tables := make([]catalog.TableSummary, n)
		for i := range n {
			tables[i] = catalog.TableSummary{
				Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("tbl_%03d", i)},
				Type: catalog.TableTypeTable,
			}
		}
		store.PutTableList("p", "d", tables)

		eng, err := analysis.NewEngine(store, opts)
		require.NoError(t, err)

		return eng
	}

	const sql = "SELECT * FROM p.d."
	pos := syntax.Position{Line: 0, Character: len(sql)}

	// Control at the bound: 200 tables fit within the cap and are complete.
	engControl := newEngineWithCount(200)
	engControl.OpenDocument("file:///qcap_control.sql", sql, 1, nil)
	listControl, err := engControl.Complete(t.Context(), "file:///qcap_control.sql", pos)
	require.NoError(t, err)
	assert.Len(t, listControl.Items, 200)
	assert.False(t, listControl.IsIncomplete)

	// Over the bound: 201 tables cap at 200 and mark IsIncomplete.
	engOver := newEngineWithCount(201)
	engOver.OpenDocument("file:///qcap_over.sql", sql, 1, nil)
	listOver, err := engOver.Complete(t.Context(), "file:///qcap_over.sql", pos)
	require.NoError(t, err)
	assert.Len(t, listOver.Items, 200)
	assert.True(t, listOver.IsIncomplete)
}

func TestRootTableCompletionAlwaysSearchesBeyondCacheWhenAPIEnabled(t *testing.T) {
	t.Parallel()

	var apiCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/proj-a/datasets":
			_, _ = w.Write([]byte(`{"datasets":[
				{"datasetReference":{"projectId":"proj-a","datasetId":"analytics"}},
				{"datasetReference":{"projectId":"proj-a","datasetId":"billing"}}
			]}`))
		case "/projects/proj-a/datasets/billing/tables":
			_, _ = w.Write([]byte(`{"tables":[
				{"tableReference":{"projectId":"proj-a","datasetId":"billing","tableId":"a2"},"type":"TABLE"}
			]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj-a"
	opts.DefaultDataset = "analytics"
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600
	opts.BigQueryAPIEnabled = true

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

	// Only table a1 is cached locally; a2 lives in uncached dataset billing.
	store.PutTableList("proj-a", "analytics", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "proj-a", Dataset: "analytics", Table: "a1"}, Type: catalog.TableTypeTable},
	})

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	// Empty prefix stays cache-only (zero API calls).
	const emptySQL = "SELECT * FROM "
	require.NoError(t, eng.OpenDocument("file:///live_empty.sql", emptySQL, 1, nil))
	emptyList, err := eng.Complete(t.Context(), "file:///live_empty.sql", syntax.Position{Line: 0, Character: len(emptySQL)})
	require.NoError(t, err)
	assert.True(t, emptyList.IsIncomplete)
	assert.Zero(t, apiCalls.Load(), "empty prefix must not send API requests")

	// Non-empty prefix "a" searches beyond cache even though a1 already matched locally.
	const oneCharSQL = "SELECT * FROM a"
	require.NoError(t, eng.OpenDocument("file:///live_a.sql", oneCharSQL, 1, nil))
	liveList, err := eng.Complete(t.Context(), "file:///live_a.sql", syntax.Position{Line: 0, Character: len(oneCharSQL)})
	require.NoError(t, err)
	assert.True(t, liveList.IsIncomplete)

	var labels []string
	for _, it := range liveList.Items {
		labels = append(labels, it.Label)
	}
	assert.Contains(t, labels, "a1")
	assert.Contains(t, labels, "a2")
	assert.Positive(t, apiCalls.Load())
}
