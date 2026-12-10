package formatter_test

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/formatter"
)

func assertFormatIdempotentAndValid(t *testing.T, sql string, checkParse bool) string {
	t.Helper()

	if checkParse {
		require.NoError(t, bqlang.Init())
		_, err := googlesql.ParseScript(sql, bqlang.DefaultParserOptions(), bqlang.DefaultErrorMessageOptions())
		require.NoError(t, err, "input must parse:\n%s", sql)
	}

	out1, err := formatter.Format(sql, nil)
	require.NoError(t, err, "pass 1 Format failed for:\n%s", sql)
	assert.NotContains(t, strings.ToLower(out1), "__bqfmt_tmpl_", "placeholder leaked")

	if checkParse {
		_, err = googlesql.ParseScript(out1, bqlang.DefaultParserOptions(), bqlang.DefaultErrorMessageOptions())
		require.NoError(t, err, "formatted pass 1 must parse:\n%s", out1)
	}

	out2, err := formatter.Format(out1, nil)
	require.NoError(t, err, "pass 2 Format failed for:\n%s", out1)
	assert.Equal(t, out1, out2, "formatting must be idempotent")

	return out1
}

func TestValidationFixes_V1_2_CompositeIdentifiersWithControlOrRawBlocks(t *testing.T) {
	t.Parallel()

	noSpuriousAS := []struct {
		name string
		in   string
		bad  string
	}{
		{
			name: "suffix_if_else",
			in:   "SELECT * FROM events_{% if prod %}prod{% else %}dev{% endif %}",
			bad:  "events_ AS ",
		},
		{
			name: "prefix_if",
			in:   "SELECT {% if pre %}pre_{% endif %}col FROM tbl",
			bad:  " AS col",
		},
		{
			name: "long_var_then_if",
			in:   "SELECT {{ very_long_variable_name_12345 }}{% if v2 %}_v2{% endif %} FROM tbl",
			bad:  " AS {% if",
		},
		{
			name: "raw_block_suffix",
			in:   "SELECT col_{% raw %}RawPart{% endraw %} FROM tbl",
			bad:  "col_ AS ",
		},
		{
			name: "for_block_suffix",
			in:   "SELECT col_{% for s in suffixes %}{{ s }}{% endfor %} FROM tbl",
			bad:  "col_ AS ",
		},
		{
			name: "jinja_comment_inside_table_ident",
			in:   "SELECT * FROM events_{# inline note #}prod",
			bad:  "events_ AS ",
		},
		{
			name: "keyword_branch_or_and_suffix",
			in:   "SELECT op_{% if flag %}or{% else %}and{% endif %} FROM tbl",
			bad:  "op_ {% if",
		},
		{
			name: "keyword_branch_select_update_suffix",
			in:   "SELECT is_{% if flag %}select{% else %}update{% endif %} FROM tbl",
			bad:  "is_ ",
		},
		{
			name: "keyword_branch_join_filter_suffix",
			in:   "SELECT step_{% if flag %}join{% else %}filter{% endif %} FROM tbl",
			bad:  "step_ ",
		},
	}

	for _, tc := range noSpuriousAS {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := assertFormatIdempotentAndValid(t, tc.in, false)
			assert.NotContains(t, got, tc.bad)
		})
	}

	withAliasOrOp := []struct {
		name string
		in   string
	}{
		{"suffix_if_else_with_alias", "SELECT * FROM events_{% if prod %}prod{% else %}dev{% endif %} AS e"},
		{"prefix_if_with_operator", "SELECT {% if pre %}pre_{% endif %}col + 1 FROM tbl"},
		{"long_var_then_if_with_operator", "SELECT {{ very_long_variable_name_12345 }}{% if v2 %}_v2{% endif %} + 1 FROM tbl"},
		{"raw_block_with_operator", "SELECT col_{% raw %}RawPart{% endraw %} + 1 FROM tbl"},
		{"jinja_comment_ident_with_alias", "SELECT * FROM events_{# inline note #}prod AS e"},
		{"raw_block_prefix_with_expr_suffix", "SELECT {% raw %}raw_col{% endraw %}_{{ sfx }} FROM tbl"},
	}

	for _, tc := range withAliasOrOp {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_ = assertFormatIdempotentAndValid(t, tc.in, false)
		})
	}
}

func TestValidationFixes_V1_3_GQLDelimitersAndParenSubqueryIdempotence(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		sql  string
	}{
		{"graph_node_where_dash_comment", "SELECT * FROM GRAPH_TABLE (g MATCH (n WHERE 1 = 1 + (2 -- c\n)) COLUMNS (1 AS x))"},
		{"graph_node_where_hash_comment", "SELECT * FROM GRAPH_TABLE (g MATCH (n WHERE 1 = 1 + (2 # c\n)) COLUMNS (1 AS x))"},
		{"graph_edge_where_line_comment", "SELECT * FROM GRAPH_TABLE (g MATCH (a)-[e WHERE 1 = 1 + (2 -- c\n)]->(b) COLUMNS (1 AS x))"},
		{"graph_property_spec_line_comment", "SELECT * FROM GRAPH_TABLE (g MATCH (n {k: 1 + (2 -- c\n)}) COLUMNS (1 AS x))"},
		{"set_struct_assignment_line_comment", "SET (a, b -- c\n) = (1, 2);"},
		{"parenthesized_binary_nested", "SELECT (1 + (2 -- c\n))"},
		{"parenthesized_binary_simple", "SELECT (1 + 2 -- c\n)"},
		{"array_subquery_nested", "SELECT ARRAY(SELECT 1 + (2 -- c\n))"},
		{"array_subquery_simple", "SELECT ARRAY(SELECT 1 -- c\n)"},
		{"exists_subquery_nested", "SELECT EXISTS(SELECT 1 + (2 -- c\n))"},
		{"exists_subquery_simple", "SELECT EXISTS(SELECT 1 -- c\n)"},
		{"scalar_subquery_nested", "SELECT (SELECT 1 + (2 -- c\n))"},
		{"scalar_subquery_simple", "SELECT (SELECT 1 -- c\n)"},
		{"column_default_nested", "CREATE TABLE t (x INT64 DEFAULT (1 + (2 -- c\n)))"},
		{"column_default_simple", "CREATE TABLE t (x INT64 DEFAULT (1 + 2 -- c\n))"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_ = assertFormatIdempotentAndValid(t, tc.sql, true)
		})
	}
}

func TestValidationFixes_V1_7_FormatOffPreservesLeadingIndentedComments(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "stmt0_indented_leading_comment",
			in:   "-- bqlang: format off\n   -- preserve 3-space indent\nSELECT   1;\n-- bqlang: format on\n",
			want: "-- bqlang: format off\n   -- preserve 3-space indent\nSELECT   1;\n-- bqlang: format on\n",
		},
		{
			name: "mid_file_indented_leading_and_trailing_comments",
			in:   "select a from t1;\n\n-- bqlang: format off\n    -- leading 4 spaces\nselect   b   from   t2;\n    -- trailing 4 spaces\n-- bqlang: format on\n\nselect c from t3;\n",
			want: "SELECT a\n  FROM t1;\n\n-- bqlang: format off\n    -- leading 4 spaces\nselect   b   from   t2;\n    -- trailing 4 spaces\n-- bqlang: format on\n\nSELECT c\n  FROM t3;\n",
		},
		{
			name: "header_comment_before_format_off_with_indented_inner_comment",
			in:   "-- file header\n\n-- bqlang: format off\n   -- inner indent\nSELECT   1;\n-- bqlang: format on\n",
			want: "-- file header\n\n-- bqlang: format off\n   -- inner indent\nSELECT   1;\n-- bqlang: format on\n",
		},
		{
			name: "semi_on_own_line_after_comment_inside_format_off",
			in:   "-- bqlang: format off\nSELECT   1\n  -- comment before semi\n;\n-- bqlang: format on\nSELECT 2;\n",
			want: "-- bqlang: format off\nSELECT   1\n  -- comment before semi\n;\n-- bqlang: format on\n\nSELECT 2;\n",
		},
		{
			name: "unclosed_format_off_preserves_trailing_indented_comment",
			in:   "-- bqlang: format off\n    -- leading 4 spaces\nselect   b   from   t2;\n    -- trailing 4 spaces\n",
			want: "-- bqlang: format off\n    -- leading 4 spaces\nselect   b   from   t2;\n    -- trailing 4 spaces\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := assertFormatIdempotentAndValid(t, tc.in, true)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestValidationFixes_P2_2_DeepNestedStandaloneBlockPreservedVerbatim(t *testing.T) {
	t.Parallel()

	buildNested := func(depth int) string {
		var pre, post strings.Builder
		for range depth {
			pre.WriteString("{% if c %}\n")
			post.WriteString("{% endif %}\n")
		}

		return pre.String() + "select   1   from   tbl;\n" + post.String()
	}

	for _, depth := range []int{32, 33, 40} {
		t.Run(fmt.Sprintf("depth_%d", depth), func(t *testing.T) {
			t.Parallel()
			in := buildNested(depth)
			got := assertFormatIdempotentAndValid(t, in, false)
			assert.Equal(t, in, got)
		})
	}
}

func TestValidationFixes_V3_3_StandaloneJinjaLinearScaling(t *testing.T) {
	buildScript := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "{%% set v_%d = %d %%} -- comment %d\n", i, i, i)
		}
		b.WriteString("SELECT 1;\n")

		return b.String()
	}

	measureBytes := func(sql string) uint64 {
		_, err := formatter.Format(sql, nil)
		require.NoError(t, err)
		var m0, m1 runtime.MemStats
		const runs = 3
		runtime.ReadMemStats(&m0)
		for range runs {
			_, err := formatter.Format(sql, nil)
			require.NoError(t, err)
		}
		runtime.ReadMemStats(&m1)

		return (m1.TotalAlloc - m0.TotalAlloc) / runs
	}

	b50 := measureBytes(buildScript(50))
	b200 := measureBytes(buildScript(200))
	ratio := float64(b200) / float64(max(b50, 1))
	assert.Less(t, ratio, 7.0,
		"4x standalone Jinja tags (50 -> 200) should scale linearly (ratio=%.2fx, %d -> %d B/op)", ratio, b50, b200)
}
