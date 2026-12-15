package analysis_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/analysis"
)

// completeByKind completes at the end of the first occurrence of after in
// sql and returns the labels by kind.
func completeByKind(
	t *testing.T,
	eng *analysis.Engine,
	cfg *analysis.DocumentConfig,
	sql, after string,
) map[analysis.CompletionItemKind][]string {
	t.Helper()

	uri := fmt.Sprintf("file:///%s.sql", strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()))
	eng.OpenDocument(uri, sql, 1, cfg)
	t.Cleanup(func() { eng.CloseDocument(uri) })

	list, err := eng.Complete(t.Context(), uri, utf16PosAfter(t, sql, after))
	require.NoError(t, err)

	out := map[analysis.CompletionItemKind][]string{}
	for _, it := range list.Items {
		out[it.Kind] = append(out[it.Kind], it.Label)
	}

	return out
}

// TestCompletionFollowsConfiguredCase checks that completion inserts names as
// bqfmt would print them, except inside backticks, and that table and dataset
// names keep their catalog case.
func TestCompletionFollowsConfiguredCase(t *testing.T) {
	t.Parallel()

	store, eng := newTestStoreAndEngine(t)
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "Sales", Table: "DailyOrders"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "OrderID", Type: "STRING"},
			{Name: "Amount", Type: "INT64"},
		},
	})

	lower := formatter.DefaultPrintOptions()
	lower.KeywordStyle = formatter.LowerCase
	lower.BuiltinFunctionNameStyle = formatter.LowerCase
	lower.IdentifierStyle = formatter.LowerCase
	lowerCfg := &analysis.DocumentConfig{Store: store, PrintOptions: lower}
	defaultCfg := &analysis.DocumentConfig{Store: store}

	const from = " FROM `proj.Sales.DailyOrders` AS d"

	t.Run("columns take identifier_style", func(t *testing.T) {
		t.Parallel()

		got := completeByKind(t, eng, lowerCfg, "SELECT d."+from, "d.")
		assert.ElementsMatch(t, []string{"amount", "orderid"}, got[analysis.CompletionKindField])
	})

	t.Run("names inside backticks keep their case", func(t *testing.T) {
		t.Parallel()

		got := completeByKind(t, eng, lowerCfg, "SELECT d.`Ord`"+from, "d.`Ord")
		assert.ElementsMatch(t, []string{"Amount", "OrderID"}, got[analysis.CompletionKindField])
	})

	t.Run("tables and datasets keep catalog case", func(t *testing.T) {
		t.Parallel()

		got := completeByKind(t, eng, lowerCfg, "SELECT x FROM proj.Sales.", "proj.Sales.")
		assert.Equal(t, []string{"DailyOrders"}, got[analysis.CompletionKindClass])

		uri := "file:///case_daily_orders.sql"
		sql := "SELECT x FROM Dai"
		eng.OpenDocument(uri, sql, 1, lowerCfg)
		t.Cleanup(func() { eng.CloseDocument(uri) })

		list, err := eng.Complete(t.Context(), uri, utf16PosAfter(t, sql, "FROM Dai"))
		require.NoError(t, err)
		daily := findCompletionByDetail(t, list, "proj.Sales.DailyOrders")
		assert.Equal(t, "DailyOrders", daily.Label)
		require.NotNil(t, daily.TextEdit)
		assert.Equal(t, "proj.Sales.DailyOrders", daily.TextEdit.NewText)
	})

	t.Run("keywords and built-in functions take their styles", func(t *testing.T) {
		t.Parallel()

		gotKW := completeByKind(t, eng, lowerCfg, "SELECT d.OrderID"+from+" WH", "d WH")
		require.NotEmpty(t, gotKW[analysis.CompletionKindKeyword])
		for _, kw := range gotKW[analysis.CompletionKindKeyword] {
			assert.Equal(t, strings.ToLower(kw), kw, "keyword %q", kw)
		}
		assert.Empty(t, gotKW[analysis.CompletionKindFunction], "post-FROM clause must not suggest functions")

		gotExpr := completeByKind(t, eng, lowerCfg, "SELECT d.OrderID"+from+" WHERE ", "WHERE ")
		assert.Contains(t, gotExpr[analysis.CompletionKindFunction], "array_agg")
		assert.NotContains(t, gotExpr[analysis.CompletionKindFunction], "ARRAY_AGG")
	})

	t.Run("namespace members are cased as the qualified name", func(t *testing.T) {
		t.Parallel()

		got := completeByKind(t, eng, lowerCfg, "SELECT ML."+from, "ML.")
		assert.Contains(t, got[analysis.CompletionKindFunction], "predict")
		assert.NotContains(t, got[analysis.CompletionKindFunction], "PREDICT")
	})

	t.Run("SAFE. offers scalar functions only", func(t *testing.T) {
		t.Parallel()

		got := completeByKind(t, eng, lowerCfg, "SELECT SAFE."+from, "SAFE.")[analysis.CompletionKindFunction]
		for _, want := range []string{"abs", "parse_date", "date_bucket", "net.host", "st_distance"} {
			assert.Contains(t, got, want)
		}

		for _, notScalar := range []string{"count", "sum", "row_number", "st_union_agg", "st_extent", "appends", "range_sessionize", "ai.generate"} {
			assert.NotContains(t, got, notScalar)
		}
	})

	t.Run("SAFE.<namespace>. offers that namespace cased as the full name", func(t *testing.T) {
		t.Parallel()

		got := completeByKind(t, eng, lowerCfg, "SELECT SAFE.NET."+from, "SAFE.NET.")[analysis.CompletionKindFunction]
		assert.Contains(t, got, "host")
		assert.Contains(t, got, "format_ip")
		assert.NotContains(t, got, "HOST")
		assert.NotContains(t, got, "abs")
	})

	t.Run("default styles leave labels unchanged", func(t *testing.T) {
		t.Parallel()

		got := completeByKind(t, eng, defaultCfg, "SELECT d."+from, "d.")
		assert.ElementsMatch(t, []string{"Amount", "OrderID"}, got[analysis.CompletionKindField])

		got = completeByKind(t, eng, defaultCfg, "SELECT ML."+from, "ML.")
		assert.Contains(t, got[analysis.CompletionKindFunction], "PREDICT")

		got = completeByKind(t, eng, defaultCfg, "SELECT d.OrderID"+from+" WH", "d WH")
		assert.Contains(t, got[analysis.CompletionKindKeyword], "WHERE")
	})

	t.Run("unambiguous case-folded table references complete columns in configured case", func(t *testing.T) {
		t.Parallel()

		gotWhere := completeByKind(t, eng, lowerCfg, "SELECT *\n  FROM proj.sales.dailyorders\nWHERE ", "WHERE ")
		assert.Contains(t, gotWhere[analysis.CompletionKindField], "orderid")
		assert.Contains(t, gotWhere[analysis.CompletionKindField], "amount")

		gotSelect := completeByKind(t, eng, lowerCfg, "SELECT \n  FROM proj.sales.dailyorders", "SELECT ")
		assert.Contains(t, gotSelect[analysis.CompletionKindField], "orderid")
		assert.Contains(t, gotSelect[analysis.CompletionKindField], "amount")
	})
}
