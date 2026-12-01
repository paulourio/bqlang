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
	})
	seedStore.PutTableList("example.com:corp-proj", "finance", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "example.com:corp-proj", Dataset: "finance", Table: "name_ledger"}, Type: catalog.TableTypeTable},
	})
	require.NoError(t, seedStore.Close())

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Also seed one in-memory table in another project.
	store.PutTable(&catalog.TableMeta{
		Ref:         catalog.TableRef{Project: "mem_proj", Dataset: "mem_ds", Table: "name_mem"},
		Type:        catalog.TableTypeTable,
		Description: "In-memory table doc",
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
		labels := completionLabels(list)
		assert.NotContains(t, labels, "project.dataset.name")
		assert.NotContains(t, labels, "my-proj.sales.name_sales")
	})

	t.Run("unquoted table name suggests qualified tables across all cached projects and datasets", func(t *testing.T) {
		t.Parallel()

		list, src := completeDoc("unquoted_name", "SELECT * FROM name|")
		assert.False(t, list.IsIncomplete)

		exact := findCompletionItem(t, list, "project.dataset.name")
		another := findCompletionItem(t, list, "project.dataset.name_another")
		memItem := findCompletionItem(t, list, "mem_proj.mem_ds.name_mem")
		hyphen := findCompletionItem(t, list, "my-proj.sales.name_sales")
		domain := findCompletionItem(t, list, "example.com:corp-proj.finance.name_ledger")
		wordBoundary := findCompletionItem(t, list, "project.dataset.daily_name")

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
		hyphenOpen := findCompletionItem(t, listOpen, "my-proj.sales.name_sales")
		assert.Equal(t, "SELECT * FROM `my-proj.sales.name_sales", applyCompletionEdit(t, srcOpen, hyphenOpen))

		listClosed, srcClosed := completeDoc("bt_closed", "SELECT * FROM `name|`")
		hyphenClosed := findCompletionItem(t, listClosed, "my-proj.sales.name_sales")
		assert.Equal(t, "SELECT * FROM `my-proj.sales.name_sales`", applyCompletionEdit(t, srcClosed, hyphenClosed))
	})

	t.Run("single character query marks incomplete and matches prefixes only", func(t *testing.T) {
		t.Parallel()

		list, _ := completeDoc("one_char", "SELECT * FROM n|")
		assert.True(t, list.IsIncomplete)
		labels := completionLabels(list)
		assert.Contains(t, labels, "project.dataset.name")
		assert.NotContains(t, labels, "project.dataset.daily_name")
	})

	t.Run("JOIN and INSERT INTO also suggest cross-project cached tables", func(t *testing.T) {
		t.Parallel()

		joinList, joinSrc := completeDoc("join_search", "SELECT * FROM default_tbl JOIN name|")
		joinItem := findCompletionItem(t, joinList, "project.dataset.name")
		assert.Equal(t, "SELECT * FROM default_tbl JOIN project.dataset.name", applyCompletionEdit(t, joinSrc, joinItem))

		intoList, intoSrc := completeDoc("into_search", "INSERT INTO name|")
		intoItem := findCompletionItem(t, intoList, "my-proj.sales.name_sales")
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
			if strings.HasPrefix(it.Label, "p.d.bulk_tbl_") {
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
