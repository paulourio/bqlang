package rules_test

import (
	"slices"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter/rules"
)

// m3IdiomCase drives one BQI rule over a statement analyzed against table
// proj.ds.t. When want > 0 the first finding's first fix is applied and the
// rewritten SQL must parse and analyze cleanly (and equal fixed when set).
type m3IdiomCase struct {
	name  string
	code  string
	sql   string
	opts  bqconfig.RuleOptions
	want  int
	app   rules.Applicability
	fixed string
	noFix bool
	// parseOnly checks only parsing (constructs the test analyzer rejects,
	// such as lambdas or analytic calls without FROM).
	parseOnly bool
	// fixUnchecked skips validating the rewrite (Unsafe rewrites that are
	// expected to change meaning).
	fixUnchecked bool
}

func setupM3IdiomStore(t *testing.T) *catalog.Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	meta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "t"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "a", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "s", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "b", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "c", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "x", Type: "FLOAT64", Mode: catalog.ModeNullable},
			{Name: "y", Type: "FLOAT64", Mode: catalog.ModeNullable},
			{Name: "d", Type: "DATE", Mode: catalog.ModeNullable},
			{Name: "ts", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
			{Name: "p", Type: "BOOL", Mode: catalog.ModeNullable},
		},
	}
	meta.Normalize(meta.Ref)
	store.PutTable(meta)

	return store
}

func applyFixEdits(src string, fx rules.FixSpec) string {
	edits := slices.Clone(fx.Edits)
	slices.SortFunc(edits, func(x, y rules.EditSpec) int { return y.Start - x.Start })
	for _, ed := range edits {
		src = src[:ed.Start] + ed.NewText + src[ed.End:]
	}

	return src
}

func assertParsesAndAnalyzes(t *testing.T, store *catalog.Store, sql string, analyze bool) {
	t.Helper()

	require.NoError(t, parseAndAnalyze(t, store, sql, analyze), "SQL must parse and analyze: %s", sql)
}

// parseAndAnalyze parses sql and, when analyze is set, runs the real
// GoogleSQL analyzer over it, returning the first error.
func parseAndAnalyze(t *testing.T, store *catalog.Store, sql string, analyze bool) error {
	t.Helper()

	require.NoError(t, wasm.Init())
	po, err := wasm.NewParserOptions()
	require.NoError(t, err)
	ao, tf, err := wasm.NewAnalyzerOptions()
	require.NoError(t, err)

	_, err = wasm.WithLockErr(func() (struct{}, error) {
		loc, lErr := googlesql.NewParseResumeLocationFromString(sql)
		if lErr != nil {
			return struct{}{}, lErr
		}

		out, pErr := googlesql.ParseNextScriptStatement(loc, po)
		if pErr != nil {
			return struct{}{}, pErr
		}

		stmt, sErr := out.Statement()
		if sErr != nil {
			return struct{}{}, sErr
		}

		if !analyze {
			return struct{}{}, nil
		}

		cat, cErr := catalog.NewCatalogForAnalysis(store, nil, nil)
		if cErr != nil {
			return struct{}{}, cErr
		}

		_, aErr := googlesql.AnalyzeStatementFromParserAST(stmt, ao, sql, cat.GoogleSQLCatalog(), tf)

		return struct{}{}, aErr
	})
	wasm.MaybeNudgeGC()

	return err
}

func runM3IdiomCases(t *testing.T, cases []m3IdiomCase) {
	t.Helper()

	store := setupM3IdiomStore(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assertParsesAndAnalyzes(t, store, tc.sql, !tc.parseOnly)

			findings := runSingleRuleOnSQL(t, tc.code, tc.sql, nil, tc.opts, nil)
			require.Len(t, findings, tc.want, "findings: %+v", findings)
			if tc.want == 0 {
				return
			}

			if tc.noFix {
				assert.Empty(t, findings[0].Fixes)

				return
			}

			require.NotEmpty(t, findings[0].Fixes)
			fx := findings[0].Fixes[0]
			assert.Equal(t, tc.app, fx.Applicability, "applicability")

			rewritten := applyFixEdits(tc.sql, fx)
			if tc.fixed != "" {
				assert.Equal(t, tc.fixed, rewritten)
			}

			if !tc.fixUnchecked {
				assertParsesAndAnalyzes(t, store, rewritten, !tc.parseOnly)
			}
		})
	}
}

func TestM3IdiomCountIfAndLogicalAgg(t *testing.T) {
	t.Parallel()

	runM3IdiomCases(t, []m3IdiomCase{
		{name: "count_case_safe", code: "BQI002", sql: "SELECT COUNT(CASE WHEN p THEN 1 END) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT COUNTIF(p) AS n FROM t"},
		{name: "count_case_else_null_safe", code: "BQI002", sql: "SELECT COUNT(CASE WHEN b > 1 THEN 'x' ELSE NULL END) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT COUNTIF(b > 1) AS n FROM t"},
		{name: "count_if_window_safe", code: "BQI002", sql: "SELECT COUNT(IF(p, 1, NULL)) OVER (PARTITION BY b) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT COUNTIF(p) OVER (PARTITION BY b) AS n FROM t"},
		{name: "count_paren_cond_safe", code: "BQI002", sql: "SELECT COUNT(CASE WHEN (p OR b > 1) THEN 1 END) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT COUNTIF((p OR b > 1)) AS n FROM t"},
		{name: "sum_ungrouped_unsafe", code: "BQI002", sql: "SELECT SUM(CASE WHEN p THEN 1 ELSE 0 END) AS n FROM t", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "sum_grouped_safe", code: "BQI002", sql: "SELECT b, SUM(CASE WHEN p THEN 1 ELSE 0 END) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT b, COUNTIF(p) AS n FROM t GROUP BY b"},
		{name: "sum_no_else_grouped_unsafe", code: "BQI002", sql: "SELECT b, SUM(CASE WHEN p THEN 1 END) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "sum_ifnull_safe", code: "BQI002", sql: "SELECT IFNULL(SUM(CASE WHEN p THEN 1 END), 0) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT IFNULL(COUNTIF(p), 0) AS n FROM t"},
		{name: "sum_coalesce_if_safe", code: "BQI002", sql: "SELECT COALESCE(SUM(IF(p, 1, 0)), 0) AS n FROM t", want: 1, app: rules.ApplicabilitySafe},
		{name: "sum_window_unsafe", code: "BQI002", sql: "SELECT SUM(CASE WHEN p THEN 1 ELSE 0 END) OVER (ORDER BY b ROWS BETWEEN 3 PRECEDING AND 1 PRECEDING) AS n FROM t", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "sum_group_by_empty_unsafe", code: "BQI002", sql: "SELECT SUM(CASE WHEN p THEN 1 ELSE 0 END) AS n FROM t GROUP BY ()", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "sum_rollup_unsafe", code: "BQI002", sql: "SELECT b, SUM(CASE WHEN p THEN 1 ELSE 0 END) AS n FROM t GROUP BY ROLLUP(b)", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "pipe_aggregate_grouped_safe", code: "BQI002", sql: "FROM t |> AGGREGATE SUM(CASE WHEN p THEN 1 ELSE 0 END) AS n GROUP BY b", want: 1, app: rules.ApplicabilitySafe},
		{name: "pipe_aggregate_ungrouped_unsafe", code: "BQI002", sql: "FROM t |> AGGREGATE SUM(CASE WHEN p THEN 1 ELSE 0 END) AS n", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "query_order_by_in_ungrouped_subquery_unsafe", code: "BQI002", sql: "SELECT (SELECT COUNT(*) FROM t ORDER BY SUM(CASE WHEN p THEN 1 ELSE 0 END) LIMIT 1) AS v FROM t GROUP BY b", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "neg_count_distinct", code: "BQI002", sql: "SELECT COUNT(DISTINCT CASE WHEN p THEN 1 END) AS n FROM t"},
		{name: "neg_count_column_then", code: "BQI002", sql: "SELECT COUNT(CASE WHEN p THEN b END) AS n FROM t"},
		{name: "neg_count_multi_when", code: "BQI002", sql: "SELECT COUNT(CASE WHEN p THEN 1 WHEN b > 0 THEN 1 END) AS n FROM t"},
		{name: "neg_count_else_value", code: "BQI002", sql: "SELECT COUNT(CASE WHEN p THEN 1 ELSE 0 END) AS n FROM t"},
		{name: "neg_sum_then_two", code: "BQI002", sql: "SELECT SUM(CASE WHEN p THEN 2 ELSE 0 END) AS n FROM t"},
		{name: "neg_sum_nested_case", code: "BQI002", sql: "SELECT SUM(CASE WHEN p THEN CASE WHEN b > 0 THEN 1 ELSE 0 END ELSE 0 END) AS n FROM t"},
		{name: "neg_countif_already", code: "BQI002", sql: "SELECT COUNTIF(p) AS n FROM t"},
		{name: "sum_if_is_not_null_grouped_safe", code: "BQI002", sql: "SELECT b, SUM(IF(a IS NOT NULL, 1, 0)) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT b, COUNT(a) AS n FROM t GROUP BY b"},
		{name: "sum_if_is_not_null_ungrouped_unsafe", code: "BQI002", sql: "SELECT SUM(IF(a IS NOT NULL, 1, 0)) AS n FROM t", want: 1, app: rules.ApplicabilityUnsafe, fixed: "SELECT COUNT(a) AS n FROM t"},
		{name: "sum_if_is_not_null_ifnull_safe", code: "BQI002", sql: "SELECT IFNULL(SUM(IF(a IS NOT NULL, 1, 0)), 0) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT IFNULL(COUNT(a), 0) AS n FROM t"},
		{name: "sum_if_is_not_null_coalesce_window_safe", code: "BQI002", sql: "SELECT COALESCE(SUM(IF(a IS NOT NULL, 1, 0)) OVER (PARTITION BY b), 0) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT COALESCE(COUNT(a) OVER (PARTITION BY b), 0) AS n FROM t"},
		{name: "sum_if_is_not_null_window_unsafe", code: "BQI002", sql: "SELECT SUM(IF(a IS NOT NULL, 1, 0)) OVER (PARTITION BY b) AS n FROM t", want: 1, app: rules.ApplicabilityUnsafe, fixed: "SELECT COUNT(a) OVER (PARTITION BY b) AS n FROM t"},
		{name: "sum_if_is_not_null_else_null_grouped_unsafe", code: "BQI002", sql: "SELECT b, SUM(IF(a IS NOT NULL, 1, NULL)) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilityUnsafe, fixed: "SELECT b, COUNT(a) AS n FROM t GROUP BY b"},
		{name: "sum_case_is_not_null_grouped_safe", code: "BQI002", sql: "SELECT b, SUM(CASE WHEN a IS NOT NULL THEN 1 ELSE 0 END) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT b, COUNT(a) AS n FROM t GROUP BY b"},
		{name: "sum_if_is_null_flipped_grouped_safe", code: "BQI002", sql: "SELECT b, SUM(IF(a IS NULL, 0, 1)) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT b, COUNT(a) AS n FROM t GROUP BY b"},
		{name: "sum_if_is_null_flipped_ungrouped_unsafe", code: "BQI002", sql: "SELECT SUM(IF(a IS NULL, 0, 1)) AS n FROM t", want: 1, app: rules.ApplicabilityUnsafe, fixed: "SELECT COUNT(a) AS n FROM t"},
		{name: "sum_case_is_null_flipped_else_one_grouped_safe", code: "BQI002", sql: "SELECT b, SUM(CASE WHEN a IS NULL THEN 0 ELSE 1 END) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT b, COUNT(a) AS n FROM t GROUP BY b"},
		{name: "sum_if_is_null_flipped_then_null_grouped_unsafe", code: "BQI002", sql: "SELECT b, SUM(IF(a IS NULL, NULL, 1)) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilityUnsafe, fixed: "SELECT b, COUNT(a) AS n FROM t GROUP BY b"},
		{name: "sum_if_is_null_flipped_then_null_ifnull_safe", code: "BQI002", sql: "SELECT IFNULL(SUM(IF(a IS NULL, NULL, 1)), 0) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT IFNULL(COUNT(a), 0) AS n FROM t"},
		{name: "count_case_is_not_null_safe", code: "BQI002", sql: "SELECT COUNT(CASE WHEN a IS NOT NULL THEN 1 END) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT COUNT(a) AS n FROM t"},
		{name: "count_if_is_not_null_safe", code: "BQI002", sql: "SELECT COUNT(IF(a IS NOT NULL, 1, NULL)) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT COUNT(a) AS n FROM t"},
		{name: "count_if_is_null_flipped_safe", code: "BQI002", sql: "SELECT COUNT(IF(a IS NULL, NULL, 1)) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT COUNT(a) AS n FROM t"},
		{name: "count_case_is_null_flipped_safe", code: "BQI002", sql: "SELECT COUNT(CASE WHEN a IS NULL THEN NULL ELSE 'x' END) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT COUNT(a) AS n FROM t"},
		{name: "countif_is_not_null_safe", code: "BQI002", sql: "SELECT COUNTIF(a IS NOT NULL) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT COUNT(a) AS n FROM t"},
		{name: "countif_not_is_null_safe", code: "BQI002", sql: "SELECT COUNTIF(NOT (a IS NULL)) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT COUNT(a) AS n FROM t"},
		{name: "countif_is_not_null_window_safe", code: "BQI002", sql: "SELECT COUNTIF(a IS NOT NULL) OVER (PARTITION BY b) AS n FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT COUNT(a) OVER (PARTITION BY b) AS n FROM t"},
		{name: "sum_if_is_not_null_expr_types", code: "BQI002", sql: "SELECT b, SUM(IF((x + y) IS NOT NULL, 1, 0)) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT b, COUNT((x + y)) AS n FROM t GROUP BY b"},
		{name: "sum_if_is_not_null_bool_col", code: "BQI002", sql: "SELECT b, SUM(IF(p IS NOT NULL, 1, 0)) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT b, COUNT(p) AS n FROM t GROUP BY b"},
		{name: "sum_if_is_not_null_struct_parens", code: "BQI002", sql: "SELECT b, SUM(IF((a, x) IS NOT NULL, 1, 0)) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT b, COUNT((a, x)) AS n FROM t GROUP BY b"},
		{name: "sum_if_is_not_null_paren_cond", code: "BQI002", sql: "SELECT b, SUM(IF((a IS NOT NULL), 1, 0)) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT b, COUNT(a) AS n FROM t GROUP BY b"},
		{name: "sum_if_is_not_null_null_literal", code: "BQI002", sql: "SELECT b, SUM(IF(NULL IS NOT NULL, 1, 0)) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT b, COUNT(NULL) AS n FROM t GROUP BY b"},
		{name: "sum_if_is_not_null_pipe_grouped_safe", code: "BQI002", sql: "FROM t |> AGGREGATE SUM(IF(a IS NOT NULL, 1, 0)) AS n GROUP BY b", want: 1, app: rules.ApplicabilitySafe, fixed: "FROM t |> AGGREGATE COUNT(a) AS n GROUP BY b"},
		{name: "sum_if_is_not_null_comment_downgrades_unsafe", code: "BQI002", sql: "SELECT b, SUM(IF(a /* keep */ IS NOT NULL, 1, 0)) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilityUnsafe, fixed: "SELECT b, COUNT(a) AS n FROM t GROUP BY b"},
		{name: "sum_if_is_null_not_flipped_uses_countif", code: "BQI002", sql: "SELECT b, SUM(IF(a IS NULL, 1, 0)) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT b, COUNTIF(a IS NULL) AS n FROM t GROUP BY b"},
		{name: "sum_if_compound_and_is_not_null_uses_countif", code: "BQI002", sql: "SELECT b, SUM(IF(p AND a IS NOT NULL, 1, 0)) AS n FROM t GROUP BY b", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT b, COUNTIF(p AND a IS NOT NULL) AS n FROM t GROUP BY b"},
		{name: "neg_countif_is_null", code: "BQI002", sql: "SELECT COUNTIF(a IS NULL) AS n FROM t"},
		{name: "neg_countif_is_distinct_from_null", code: "BQI002", sql: "SELECT COUNTIF(a IS DISTINCT FROM NULL) AS n FROM t"},
		{name: "neg_count_if_is_null_zero_one", code: "BQI002", sql: "SELECT COUNT(IF(a IS NULL, 0, 1)) AS n FROM t"},
		{name: "neg_sum_distinct_is_not_null", code: "BQI002", sql: "SELECT SUM(DISTINCT IF(a IS NOT NULL, 1, 0)) AS n FROM t"},
		{name: "neg_sum_float_is_not_null", code: "BQI002", sql: "SELECT b, SUM(IF(a IS NOT NULL, 1.0, 0.0)) AS n FROM t GROUP BY b"},
		{name: "neg_count_already", code: "BQI002", sql: "SELECT COUNT(a) AS n FROM t"},

		{name: "max_eq_one_unsafe", code: "BQI003", sql: "SELECT b FROM t GROUP BY b HAVING MAX(CASE WHEN p THEN 1 ELSE 0 END) = 1", want: 1, app: rules.ApplicabilityUnsafe, fixed: "SELECT b FROM t GROUP BY b HAVING LOGICAL_OR(p)"},
		{name: "one_eq_min_if_unsafe", code: "BQI003", sql: "SELECT b, 1 = MIN(IF(a = 'x', 1, 0)) AS all_x FROM t GROUP BY b", want: 1, app: rules.ApplicabilityUnsafe, fixed: "SELECT b, LOGICAL_AND(a = 'x') AS all_x FROM t GROUP BY b"},
		{name: "neg_max_eq_zero", code: "BQI003", sql: "SELECT MAX(CASE WHEN p THEN 1 ELSE 0 END) = 0 AS v FROM t"},
		{name: "neg_max_no_else", code: "BQI003", sql: "SELECT MAX(CASE WHEN p THEN 1 END) = 1 AS v FROM t"},
		{name: "neg_max_window", code: "BQI003", sql: "SELECT MAX(CASE WHEN p THEN 1 ELSE 0 END) OVER () = 1 AS v FROM t"},
		{name: "neg_max_not_equal", code: "BQI003", sql: "SELECT MAX(CASE WHEN p THEN 1 ELSE 0 END) != 1 AS v FROM t"},
	})
}

func TestM3IdiomGroupByAll(t *testing.T) {
	t.Parallel()

	runM3IdiomCases(t, []m3IdiomCase{
		{name: "ordinals_safe", code: "BQI004", sql: "SELECT a, b, COUNT(*) AS n FROM t GROUP BY 1, 2", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT a, b, COUNT(*) AS n FROM t GROUP BY ALL"},
		{name: "ordinals_unordered_safe", code: "BQI004", sql: "SELECT COUNT(*) AS n, a, UPPER(s) AS us FROM t GROUP BY 3, 2", want: 1, app: rules.ApplicabilitySafe},
		{name: "keys_unsafe", code: "BQI004", sql: "SELECT a, b, COUNT(*) AS n FROM t GROUP BY a, b", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "alias_key_unsafe", code: "BQI004", sql: "SELECT UPPER(a) AS k, SUM(x) AS v FROM t GROUP BY k", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "subquery_ordinals_unsafe", code: "BQI004", sql: "SELECT (SELECT COUNT(*) FROM (SELECT a, COUNT(*) AS n FROM t GROUP BY 1)) AS r", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "joined_derived_table_unsafe", code: "BQI004", sql: "SELECT * FROM t AS o, (SELECT a, COUNT(*) AS n FROM t GROUP BY 1) AS g", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "neg_missing_key", code: "BQI004", sql: "SELECT a, b, COUNT(*) AS n FROM t GROUP BY 1, 2, c"},
		{name: "neg_constant_item", code: "BQI004", sql: "SELECT a, 1 AS one, COUNT(*) AS n FROM t GROUP BY 1, 2"},
		{name: "neg_rollup", code: "BQI004", sql: "SELECT a, COUNT(*) AS n FROM t GROUP BY ROLLUP(a)"},
		{name: "neg_volatile", code: "BQI004", sql: "SELECT a, RAND() AS r, COUNT(*) AS n FROM t GROUP BY 1, 2"},
		{name: "neg_already_all", code: "BQI004", sql: "SELECT a, COUNT(*) AS n FROM t GROUP BY ALL"},
		{name: "neg_distinct", code: "BQI004", sql: "SELECT DISTINCT a, COUNT(*) AS n FROM t GROUP BY 1"},
		{name: "neg_pipe_aggregate", code: "BQI004", sql: "FROM t |> AGGREGATE COUNT(*) AS n GROUP BY a"},
	})
}

func TestM3IdiomChainedCalls(t *testing.T) {
	t.Parallel()

	runM3IdiomCases(t, []m3IdiomCase{
		{name: "string_pyramid", code: "BQI005", sql: "SELECT UPPER(TRIM(LOWER(a))) AS v FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT LOWER(a).TRIM().UPPER() AS v FROM t"},
		{name: "corpus_margin", code: "BQI005", sql: "SELECT ROUND(GREATEST(IFNULL(SAFE_DIVIDE(x, y), 0.0), 0.0), 4) AS v FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT SAFE_DIVIDE(x, y).IFNULL(0.0).GREATEST(0.0).ROUND(4) AS v FROM t"},
		{name: "safe_prefix_mid_chain", code: "BQI005", sql: "SELECT SAFE.ROUND(ABS(SAFE.LOG10(x)), 2) AS v FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT SAFE.LOG10(x).ABS().(SAFE.ROUND)(2) AS v FROM t"},
		{name: "parenthesized_args", code: "BQI005", sql: "SELECT ROUND((ABS(FLOOR(x))), 2) AS v FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT (FLOOR(x).ABS()).ROUND(2) AS v FROM t"},
		{name: "date_parts_and_interval", code: "BQI005", sql: "SELECT DATE_TRUNC(DATE_ADD(DATE(ts), INTERVAL 1 DAY), MONTH) AS v FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT DATE(ts).DATE_ADD(INTERVAL 1 DAY).DATE_TRUNC(MONTH) AS v FROM t"},
		{name: "analytic_root", code: "BQI005", sql: "SELECT IFNULL(GREATEST(ROUND(SUM(x) OVER (), 2), 0), 0) AS v FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT ROUND(SUM(x) OVER (), 2).GREATEST(0).IFNULL(0) AS v FROM t"},
		{name: "multiline_args", code: "BQI005", sql: "SELECT ROUND(\n  GREATEST(\n    ABS(x),\n    0.0\n  ),\n  2\n) AS v FROM t", want: 1, app: rules.ApplicabilitySafe},
		{name: "aggregate_root_depth_two_opt", code: "BQI005", sql: "SELECT ROUND(MAX(x), 2) AS v FROM t", opts: bqconfig.RuleOptions{"min_nesting_depth": 2}, want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT MAX(x).ROUND(2) AS v FROM t"},
		{name: "existing_chain_counts_links", code: "BQI005", sql: "SELECT ROUND(ABS(x).FLOOR(), 2) AS v FROM t", opts: bqconfig.RuleOptions{"min_nesting_depth": 2, "min_chain_depth": 2}, want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT ABS(x).FLOOR().ROUND(2) AS v FROM t"},
		{name: "neg_min_chain_depth", code: "BQI005", sql: "SELECT UPPER(TRIM(LOWER(a))) AS v FROM t", opts: bqconfig.RuleOptions{"min_chain_depth": 3}},
		{name: "neg_depth_two_default", code: "BQI005", sql: "SELECT ROUND(ABS(x), 2) AS v FROM t"},
		{name: "neg_peer_operands", code: "BQI005", sql: "SELECT COALESCE(UPPER(TRIM(a)), s) AS v FROM t"},
		{name: "neg_aggregate_spine", code: "BQI005", sql: "SELECT SUM(ABS(ROUND(x, 2))) AS v FROM t"},
		{name: "neg_already_chained", code: "BQI005", sql: "SELECT LOWER(a).TRIM().UPPER() AS v FROM t"},
		{name: "neg_column_param", code: "BQI005", sql: "SELECT ROUND(GREATEST(ABS(x), y), 2) AS v FROM t"},
	})
}

func TestM3IdiomWithExpressionAndNamedWindow(t *testing.T) {
	t.Parallel()

	runM3IdiomCases(t, []m3IdiomCase{
		{name: "duplicated_aggregate_difference", code: "BQI006", sql: "SELECT ROUND(SAFE_DIVIDE((SUM(x) - SUM(y)) - SUM(c), SUM(x) - SUM(y)), 4) AS m FROM t", want: 1, app: rules.ApplicabilityDisplayOnly, fixed: "SELECT WITH(v AS SUM(x) - SUM(y), ROUND(SAFE_DIVIDE((v) - SUM(c), v), 4)) AS m FROM t"},
		{name: "duplicated_row_expression_where", code: "BQI006", sql: "SELECT a FROM t WHERE (x * 2 + b) > 0 AND (x * 2 + b) < 9", want: 1, app: rules.ApplicabilityDisplayOnly},
		{name: "neg_min_nodes_option", code: "BQI006", sql: "SELECT (x * 2 + b) + (x * 2 + b) AS v FROM t", opts: bqconfig.RuleOptions{"min_nodes": 12}},
		{name: "neg_small_subtree", code: "BQI006", sql: "SELECT SUM(x) / SUM(x) AS v FROM t"},
		{name: "neg_inside_aggregate", code: "BQI006", sql: "SELECT SUM(x * 2 + b) + MAX(x * 2 + b) AS v FROM t"},
		{name: "neg_volatile", code: "BQI006", sql: "SELECT (RAND() * 2 + 1) - (RAND() * 2 + 1) AS v FROM t"},
		{name: "neg_lambda_scope", code: "BQI006", sql: "SELECT ARRAY_FILTER([1, 2], e -> e * 2 + b > 0 AND e * 2 + b < 9) AS v FROM t", parseOnly: true},

		{name: "repeated_spec", code: "BQI007", sql: "SELECT SUM(x) OVER (PARTITION BY b ORDER BY c) AS s1, AVG(x) OVER (PARTITION BY b ORDER BY c) AS s2 FROM t", want: 1, app: rules.ApplicabilityUnsafe, fixed: "SELECT SUM(x) OVER w AS s1, AVG(x) OVER w AS s2 FROM t WINDOW w AS (PARTITION BY b ORDER BY c)"},
		{name: "repeated_spec_with_qualify_and_order", code: "BQI007", sql: "SELECT SUM(x) OVER (PARTITION BY b) AS s1, AVG(x) OVER (PARTITION BY b) AS s2 FROM t QUALIFY s1 > 0 ORDER BY s1", want: 1, app: rules.ApplicabilityUnsafe, fixed: "SELECT SUM(x) OVER w AS s1, AVG(x) OVER w AS s2 FROM t QUALIFY s1 > 0 WINDOW w AS (PARTITION BY b) ORDER BY s1"},
		{name: "existing_window_clause", code: "BQI007", sql: "SELECT SUM(x) OVER (w ORDER BY c) AS s1, AVG(x) OVER (w ORDER BY c) AS s2 FROM t WINDOW w AS (PARTITION BY b)", want: 1, app: rules.ApplicabilityUnsafe, fixed: "SELECT SUM(x) OVER w1 AS s1, AVG(x) OVER w1 AS s2 FROM t WINDOW w AS (PARTITION BY b), w1 AS (w ORDER BY c)"},
		{name: "pipe_extend", code: "BQI007", sql: "FROM t |> EXTEND SUM(x) OVER (PARTITION BY b) AS s1, AVG(x) OVER (PARTITION BY b) AS s2", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "window_spec_ends_select", code: "BQI007", sql: "SELECT SUM(1) OVER (PARTITION BY 1) AS s1, AVG(1) OVER (PARTITION BY 1)", want: 1, app: rules.ApplicabilityUnsafe, fixed: "SELECT SUM(1) OVER w AS s1, AVG(1) OVER w WINDOW w AS (PARTITION BY 1)", parseOnly: true},
		{name: "neg_empty_over", code: "BQI007", sql: "SELECT COUNT(*) OVER () AS c1, SUM(x) OVER () AS c2 FROM t"},
		{name: "neg_distinct_specs", code: "BQI007", sql: "SELECT SUM(x) OVER (PARTITION BY b) AS s1, SUM(x) OVER (PARTITION BY c) AS s2 FROM t"},
	})
}

func TestM3IdiomIfTypedLiteralAndExtend(t *testing.T) {
	t.Parallel()

	runM3IdiomCases(t, []m3IdiomCase{
		{name: "case_to_if", code: "BQI008", sql: "SELECT CASE WHEN b > 0 THEN 'pos' ELSE 'neg' END AS v FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT IF(b > 0, 'pos', 'neg') AS v FROM t"},
		{name: "case_null_branch", code: "BQI008", sql: "SELECT CASE WHEN p THEN NULL ELSE (x + 1) END AS v FROM t", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT IF(p, NULL, (x + 1)) AS v FROM t"},
		{name: "neg_case_value_form", code: "BQI008", sql: "SELECT CASE b WHEN 1 THEN 'a' ELSE 'b' END AS v FROM t"},
		{name: "neg_case_no_else", code: "BQI008", sql: "SELECT CASE WHEN p THEN 1 END AS v FROM t"},
		{name: "neg_case_two_branches", code: "BQI008", sql: "SELECT CASE WHEN p THEN 1 WHEN b > 0 THEN 2 ELSE 3 END AS v FROM t"},

		{name: "date_literal", code: "BQI010", sql: "SELECT CAST('2026-03-01' AS DATE) AS v", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT DATE '2026-03-01' AS v"},
		{name: "raw_lowercase_type", code: "BQI010", sql: "SELECT CAST(r'2026-03-01' AS date) AS v", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT DATE r'2026-03-01' AS v"},
		{name: "timestamp_offset", code: "BQI010", sql: "SELECT CAST('2026-03-01 10:00:00+05:30' AS TIMESTAMP) AS v", want: 1, app: rules.ApplicabilitySafe},
		{name: "timestamp_no_zone_unsafe", code: "BQI010", sql: "SELECT CAST('2026-03-01 10:00:00' AS TIMESTAMP) AS v", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "datetime_time_numeric", code: "BQI010", sql: "SELECT CAST('-12.500' AS BIGNUMERIC) AS v", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT BIGNUMERIC '-12.500' AS v"},
		{name: "decimal_alias", code: "BQI010", sql: "SELECT CAST('1.5' AS DECIMAL) AS v", want: 1, app: rules.ApplicabilitySafe, fixed: "SELECT NUMERIC '1.5' AS v", parseOnly: true},
		{name: "neg_safe_cast", code: "BQI010", sql: "SELECT SAFE_CAST('2026-03-01' AS DATE) AS v"},
		{name: "neg_invalid_date", code: "BQI010", sql: "SELECT CAST('2026-02-30' AS DATE) AS v"},
		{name: "neg_format_clause", code: "BQI010", sql: "SELECT CAST('2026/03/01' AS DATE FORMAT 'YYYY/MM/DD') AS v"},
		{name: "neg_parameterized_type", code: "BQI010", sql: "SELECT CAST('1.5' AS NUMERIC(10, 2)) AS v"},
		{name: "neg_numeric_scale", code: "BQI010", sql: "SELECT CAST('1.1234567891' AS NUMERIC) AS v"},
		{name: "neg_column_operand", code: "BQI010", sql: "SELECT CAST(a AS DATE) AS v FROM t"},
		{name: "neg_escape_sequence", code: "BQI010", sql: "SELECT CAST('2026-03-0\\x31' AS DATE) AS v"},

		{name: "extend_safe", code: "BQI009", sql: "FROM t |> SELECT *, UPPER(a) AS ua", want: 1, app: rules.ApplicabilitySafe, fixed: "FROM t |> EXTEND UPPER(a) AS ua"},
		{name: "extend_window_safe", code: "BQI009", sql: "FROM t AS q |> WHERE b > 0 |> SELECT *, SUM(x) OVER w AS sx WINDOW w AS (PARTITION BY b) |> WHERE sx > 0", want: 1, app: rules.ApplicabilitySafe},
		{name: "extend_later_range_var_unsafe", code: "BQI009", sql: "FROM t AS a |> SELECT *, 1 AS z |> WHERE a = 'x'", want: 1, app: rules.ApplicabilityUnsafe, fixUnchecked: true},
		{name: "extend_alias_shadows_table_unsafe", code: "BQI009", sql: "FROM t |> SELECT *, 1 AS t |> SELECT t + 1 AS u", want: 1, app: rules.ApplicabilityUnsafe, fixUnchecked: true},
		{name: "extend_value_table_unsafe", code: "BQI009", sql: "FROM UNNEST([STRUCT(1 AS f)]) AS e |> SELECT *, 1 AS z", want: 1, app: rules.ApplicabilityUnsafe},
		{name: "extend_value_cte_indirection_unsafe", code: "BQI009", sql: "WITH v AS (SELECT AS STRUCT 1 AS a, 2 AS b), c AS (FROM v) FROM c |> SELECT *, a + 1 AS z", want: 1, app: rules.ApplicabilityUnsafe, fixUnchecked: true},
		{name: "extend_value_cte_table_chain_unsafe", code: "BQI009", sql: "WITH v AS (SELECT AS VALUE STRUCT(1 AS a, 2 AS b)), c AS (FROM v |> WHERE a > 0), d AS (FROM (FROM c) AS e) FROM d |> SELECT *, a + 1 AS z", want: 1, app: rules.ApplicabilityUnsafe, fixUnchecked: true},
		{name: "extend_value_cte_select_from_unsafe", code: "BQI009", sql: "WITH v AS (SELECT AS STRUCT 1 AS a, 2 AS b), c AS (SELECT * FROM v WHERE a > 0) FROM c |> SELECT *, a + 1 AS z", want: 1, app: rules.ApplicabilityUnsafe, fixUnchecked: true},
		{name: "extend_plain_cte_safe", code: "BQI009", sql: "WITH c AS (SELECT a, b FROM t) FROM c |> SELECT *, b + 1 AS z", want: 1, app: rules.ApplicabilitySafe, fixed: "WITH c AS (SELECT a, b FROM t) FROM c |> EXTEND b + 1 AS z"},
		{name: "neg_star_except", code: "BQI009", sql: "FROM t |> SELECT * EXCEPT (a), 1 AS z"},
		{name: "neg_dot_star", code: "BQI009", sql: "FROM t |> SELECT t.*, 1 AS z"},
		{name: "neg_star_not_first", code: "BQI009", sql: "FROM t |> SELECT 1 AS z, *"},
		{name: "neg_star_only", code: "BQI009", sql: "FROM t |> SELECT *"},
		{name: "neg_distinct", code: "BQI009", sql: "FROM t |> SELECT DISTINCT *, 1 AS z"},
	})
}

func TestM3IdiomPreferQualify(t *testing.T) {
	t.Parallel()

	runM3IdiomCases(t, []m3IdiomCase{
		{name: "explicit_column", code: "BQI001", sql: "SELECT a FROM (SELECT a, ROW_NUMBER() OVER (ORDER BY b) AS rn FROM t) WHERE rn = 1", want: 1, app: rules.ApplicabilityDisplayOnly, fixed: "SELECT a FROM t QUALIFY ROW_NUMBER() OVER (ORDER BY b) = 1"},
		{name: "star_except_qualified", code: "BQI001", sql: "SELECT * EXCEPT (rn) FROM (SELECT a, b, RANK() OVER (PARTITION BY a ORDER BY b DESC) AS rn FROM t) AS s WHERE s.rn <= 3", want: 1, app: rules.ApplicabilityDisplayOnly, fixed: "SELECT a, b FROM t QUALIFY RANK() OVER (PARTITION BY a ORDER BY b DESC) <= 3"},
		{name: "star_keeps_window", code: "BQI001", sql: "SELECT * FROM (SELECT a, ROW_NUMBER() OVER (ORDER BY b) AS rn FROM t WHERE p) WHERE rn = 1 AND a = 'x'", want: 1, app: rules.ApplicabilityDisplayOnly, fixed: "SELECT a, ROW_NUMBER() OVER (ORDER BY b) AS rn FROM t WHERE p QUALIFY ROW_NUMBER() OVER (ORDER BY b) = 1 AND a = 'x'"},
		{name: "renamed_column_no_fix", code: "BQI001", sql: "SELECT * FROM (SELECT s AS a, ROW_NUMBER() OVER (ORDER BY a) AS rn FROM t) WHERE rn = 1", want: 1, noFix: true},
		{name: "neg_inner_limit", code: "BQI001", sql: "SELECT * FROM (SELECT a, ROW_NUMBER() OVER (ORDER BY b) AS rn FROM t LIMIT 10) WHERE rn = 1"},
		{name: "neg_join", code: "BQI001", sql: "SELECT q.a FROM (SELECT a, ROW_NUMBER() OVER (ORDER BY b) AS rn FROM t) AS q JOIN t AS u ON q.a = u.a WHERE rn = 1"},
		{name: "neg_non_window_filter", code: "BQI001", sql: "SELECT * FROM (SELECT a, b, ROW_NUMBER() OVER (ORDER BY b) AS rn FROM t) WHERE b = 1"},
		{name: "neg_cte", code: "BQI001", sql: "WITH r AS (SELECT a, ROW_NUMBER() OVER (ORDER BY b) AS rn FROM t) SELECT a FROM r WHERE rn = 1"},
	})
}

// TestBQI010TimestampLiteralOracle pins the BQI010 TIMESTAMP literal grammar
// and checks every reported rewrite against the real analyzer: a literal the
// analyzer rejects must never be offered as a fix (Safe or Unsafe).
func TestBQI010TimestampLiteralOracle(t *testing.T) {
	t.Parallel()

	const (
		none   = rules.ApplicabilityNone
		safe   = rules.ApplicabilitySafe
		unsafe = rules.ApplicabilityUnsafe
	)

	samples := []struct {
		lit      string
		want     rules.Applicability
		accepted bool // analyzer verdict on TIMESTAMP '<lit>'
	}{
		{"2020-01-01 00:00:00+00", safe, true},
		{"2020-01-01 00:00:00+5", safe, true},
		{"2020-01-01 00:00:00+05:30", safe, true},
		{"2020-01-01 00:00:00-12:00", safe, true},
		{"2020-01-01 00:00:00+14", safe, true},
		{"2020-01-01 00:00:00+14:00", safe, true},
		{"2020-01-01 00:00:00-14:00", safe, true},
		{"2020-01-01 00:00:00+13:59", safe, true},
		{"2020-01-01 00:00:00Z", safe, true},
		{"2020-01-01 00:00:00z", safe, true},
		{"2020-01-01T00:00:00Z", safe, true},
		{"2020-01-01 00:00:00 UTC", safe, true},
		{"2020-01-01T00:00:00 UTC", safe, true},
		{"2020-01-01 00:00:00.123456 UTC", safe, true},
		{"0001-01-01 00:00:00+00", safe, true},
		{"9999-12-31 23:59:59.999999+00", safe, true},
		{"2020-01-01 00:00:00", unsafe, true},
		{"2020-01-01", unsafe, true},
		{"2020-01-01T00:00:00", unsafe, true},
		{"9999-12-31", unsafe, true},
		// Rejected by the analyzer: never offered.
		{"2020-01-01 UTC", none, false},
		{"2020-01-01UTC", none, false},
		{"2020-01-01 Z", none, false},
		{"2020-01-01Z", none, false},
		{"2020-01-01+00", none, false},
		{"2020-01-01 00:00:00UTC", none, false},
		{"2020-01-01 00:00:00 utc", none, false},
		{"2020-01-01 00:00:00  UTC", none, false},
		{"2020-01-01 00:00:00 Z", none, false},
		{"2020-01-01 00:00:00 +05:30", none, false},
		{"2020-01-01 00:00:00 -05:30", none, false},
		{"2020-01-01 00:00:00 +00", none, false},
		{"2020-01-01 00:00:00+15", none, false},
		{"2020-01-01 00:00:00-15", none, false},
		{"2020-01-01 00:00:00+99", none, false},
		{"2020-01-01 00:00:00+14:59", none, false},
		{"2020-01-01 00:00:00-14:01", none, false},
		{"2020-01-01 00:00:00+05:60", none, false},
		{"2020-01-01 00:00:00+00:00:00", none, false},
		{"2020-01-01 00:00:00+00:00 UTC", none, false},
		{"2020-01-01 00:00:00.1234567+00", none, false},
		{"2020-01-01 00:00:00.+00", none, false},
		{"2020-01-01 24:00:00+00", none, false},
		{"2020-01-01 00:00+00", none, false},
		{"2020-01-01 00:00:00 Foo/Bar", none, false},
		{"0001-01-01 00:00:00+01", none, false},
		{"9999-12-31 23:59:59.999999-01", none, false},
		{"9999-12-31 23:59:59", none, false},
		// Accepted by the analyzer but outside the strict grammar: not
		// reported (named zones, compact offsets, single-digit fields,
		// zoneless literals at the range edges).
		{"2020-01-01 00:00:00 America/Los_Angeles", none, true},
		{"2020-01-01 00:00:00 UTC+3", none, true},
		{"2020-01-01 00:00:00+0530", none, true},
		{"2020-01-01 +00", none, true},
		{"2020-1-1 0:0:0+00", none, true},
		{"0001-01-01 00:00:00", none, true},
	}

	store := setupM3IdiomStore(t)
	for _, tc := range samples {
		t.Run(tc.lit, func(t *testing.T) {
			t.Parallel()

			typed := "SELECT TIMESTAMP '" + tc.lit + "' AS v"
			aErr := parseAndAnalyze(t, store, typed, true)
			require.Equal(t, tc.accepted, aErr == nil, "analyzer verdict for %s: %v", typed, aErr)

			findings := runSingleRuleOnSQL(t, "BQI010", "SELECT CAST('"+tc.lit+"' AS TIMESTAMP) AS v", nil, nil, nil)
			if tc.want == none {
				assert.Empty(t, findings)

				return
			}

			require.Len(t, findings, 1)
			require.Len(t, findings[0].Fixes, 1)
			assert.Equal(t, tc.want, findings[0].Fixes[0].Applicability)
			require.NoError(t, aErr, "BQI010 offered a fix the analyzer rejects: %s", typed)
		})
	}
}
