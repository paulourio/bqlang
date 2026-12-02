package analysis_test

import (
	"fmt"
	"strings"
	"testing"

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
	// then close it so the engine opens with cold memory.
	seedStore, err := catalog.NewStore(opts)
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
