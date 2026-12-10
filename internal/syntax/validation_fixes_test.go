package syntax_test

import (
	"runtime"
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/internal/syntax"
)

func TestValidationFixes_V1_4_ProjectSQLKeywordPaddingAndBlockComposite(t *testing.T) {
	t.Parallel()
	require.NoError(t, bqlang.Init())

	parseShadow := func(t *testing.T, src string) syntax.ProjectedSQL {
		t.Helper()
		proj := syntax.ProjectSQL(src, syntax.Scan(src))
		_, err := googlesql.ParseScript(proj.SQL, bqlang.DefaultParserOptions(), bqlang.DefaultErrorMessageOptions())
		require.NoError(t, err, "ProjectSQL(%q) -> %q", src, proj.SQL)

		return proj
	}

	t.Run("SQL operator and clause keywords after expr placeholder get separated", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			src  string
			want string
		}{
			{"IS_NULL", "SELECT {{ expr }}IS NULL FROM tbl", "__bqpls_expr_0__ IS NULL"},
			{"BETWEEN", "SELECT {{ expr }}BETWEEN 1 AND 2 FROM tbl", "__bqpls_expr_0__ BETWEEN 1 AND 2"},
			{"LIKE", "SELECT {{ expr }}LIKE 'a%' FROM tbl", "__bqpls_expr_0__ LIKE 'a%'"},
			{"IN_UNNEST", "SELECT {{ expr }}IN UNNEST([1, 2]) FROM tbl", "__bqpls_expr_0__ IN UNNEST([1, 2])"},
			{"IN_LIST", "SELECT {{ expr }}IN (1, 2) FROM tbl", "__bqpls_expr_0__ IN (1, 2)"},
			{"NOT_IN", "SELECT {{ expr }}NOT IN (1, 2) FROM tbl", "__bqpls_expr_0__ NOT IN (1, 2)"},
			{"NOT_LIKE", "SELECT {{ expr }}NOT LIKE 'a%' FROM tbl", "__bqpls_expr_0__ NOT LIKE 'a%'"},
			{"IS_NOT_UNKNOWN", "SELECT {{ expr }}IS NOT UNKNOWN FROM tbl", "__bqpls_expr_0__ IS NOT UNKNOWN"},
			{"COLLATE", "SELECT a FROM tbl ORDER BY {{ expr }}COLLATE 'und:ci'", "__bqpls_expr_0__ COLLATE 'und:ci'"},
			{"ASC_NULLS_LAST", "SELECT a FROM tbl ORDER BY {{ expr }}ASC NULLS LAST", "__bqpls_expr_0__ ASC NULLS LAST"},
			{"ORDER_BY", "SELECT {{ expr }}ORDER BY a", "__bqpls_expr_0__ ORDER BY a"},
			{"GROUP_BY", "SELECT {{ expr }}GROUP BY a", "__bqpls_expr_0__ GROUP BY a"},
			{"UPDATE_SET", "UPDATE {{ tbl }}SET a = 1 WHERE TRUE", "__bqpls_expr_0__ SET a = 1"},
			{"UPDATE_SET_JINJA_COL", "UPDATE {{ tbl }}SET {{ col }} = 1 WHERE TRUE", "__bqpls_expr_0__ SET __bqpls_expr_1__ = 1"},
			{"INSERT_VALUES", "INSERT INTO {{ tbl }}VALUES (1)", "__bqpls_expr_0__ VALUES (1)"},
			{"NOT_FOLLOWED_BY_IF_IN", "SELECT {{ expr }}NOT {% if use_in %}IN (1, 2){% else %}LIKE 'a%'{% endif %} FROM tbl", "__bqpls_expr_0__ NOT "},
			{"IS_FOLLOWED_BY_IF_NOT_NULL", "SELECT {{ expr }}IS {% if neg %}NOT {% endif %}NULL FROM tbl", "__bqpls_expr_0__ IS "},
			{"IN_FOLLOWED_BY_IF_TUPLE", "SELECT {{ expr }}IN {% if prod %}(1, 2){% else %}(3, 4){% endif %} FROM tbl", "__bqpls_expr_0__ IN "},
			{"ASC_FOLLOWED_BY_IF_NULLS", "SELECT a FROM tbl ORDER BY {{ expr }}ASC{% if nulls %} NULLS LAST{% endif %}", "__bqpls_expr_0__ ASC"},
			{"CASE_END", "SELECT CASE WHEN a THEN {{ y }}END + 1 FROM tbl", "__bqpls_expr_0__ END + 1"},
			{"TRAILING_TABLESAMPLE", "SELECT * FROM {{ tbl }}TABLESAMPLE SYSTEM (10 PERCENT)", "__bqpls_expr_0__ TABLESAMPLE SYSTEM"},
			{"TRAILING_PIVOT", "SELECT * FROM {{ tbl }}PIVOT(SUM(x) FOR y IN ('a'))", "__bqpls_expr_0__ PIVOT("},
			{"TRAILING_UNPIVOT", "SELECT * FROM {{ tbl }}UNPIVOT(x FOR y IN (a, b))", "__bqpls_expr_0__ UNPIVOT("},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				proj := parseShadow(t, tc.src)
				assert.Contains(t, proj.SQL, tc.want)
				for _, br := range proj.Branches {
					bp := syntax.ProjectBranch(tc.src, nil, br)
					_, err := googlesql.ParseScript(bp.SQL, bqlang.DefaultParserOptions(), bqlang.DefaultErrorMessageOptions())
					require.NoError(t, err, "ProjectBranch(%q) -> %q", tc.src, bp.SQL)
				}
			})
		}

		// Keywords that separate cleanly in ProjectSQL even when BigQuery grammar restricts the surrounding shape.
		for _, tc := range []struct{ src, want string }{
			{"SELECT {{ fn }}OVER (PARTITION BY a) FROM tbl", "__bqpls_expr_0__ OVER (PARTITION BY a)"},
			{"INSERT INTO {{ tbl }}VALUES {{ row_tuple }}", "__bqpls_expr_0__ VALUES __bqpls_expr_1__"},
			{`SELECT x LIKE {{ pat }}ESCAPE '\\' FROM tbl`, `__bqpls_expr_0__ ESCAPE '\\'`},
		} {
			proj := syntax.ProjectSQL(tc.src, syntax.Scan(tc.src))
			assert.Contains(t, proj.SQL, tc.want)
		}
	})

	t.Run("prefix composite identifiers whose suffix matches context-sensitive keyword stay glued", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			src  string
			want string
		}{
			{"expr_order", "SELECT {{ env_prefix }}order + 1 FROM tbl", "__bqpls_expr_0__order + 1"},
			{"expr_group", "SELECT {{ env_prefix }}group + 1 FROM tbl", "__bqpls_expr_0__group + 1"},
			{"expr_set", "SELECT {{ env_prefix }}set + 1 FROM tbl", "__bqpls_expr_0__set + 1"},
			{"expr_values", "SELECT {{ env_prefix }}values + 1 FROM tbl", "__bqpls_expr_0__values + 1"},
			{"table_order", "SELECT * FROM {{ env_prefix }}order", "__bqpls_expr_0__order"},
			{"table_group", "SELECT * FROM {{ env_prefix }}group", "__bqpls_expr_0__group"},
			{"table_set", "SELECT * FROM {{ env_prefix }}set", "__bqpls_expr_0__set"},
			{"table_values", "SELECT * FROM {{ env_prefix }}values", "__bqpls_expr_0__values"},
			{"table_full", "SELECT * FROM {{ env_prefix }}full", "__bqpls_expr_0__full"},
			{"expr_left", "SELECT {{ env_prefix }}left + 1 FROM tbl", "__bqpls_expr_0__left + 1"},
			{"expr_right", "SELECT {{ env_prefix }}right + 1 FROM tbl", "__bqpls_expr_0__right + 1"},
			{"expr_end", "SELECT {{ env_prefix }}end + 1 FROM tbl", "__bqpls_expr_0__end + 1"},
			{"expr_on", "SELECT {{ env_prefix }}on + 1 FROM tbl", "__bqpls_expr_0__on + 1"},
			{"expr_offset", "SELECT {{ env_prefix }}offset + 1 FROM tbl", "__bqpls_expr_0__offset + 1"},
			{"expr_limit", "SELECT {{ env_prefix }}limit + 1 FROM tbl", "__bqpls_expr_0__limit + 1"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				proj := parseShadow(t, tc.src)
				assert.Contains(t, proj.SQL, tc.want)
			})
		}
	})

	t.Run("composite identifiers with inline Jinja if blocks stay contiguous", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			src  string
		}{
			{"suffix_if_else", "SELECT events_{% if prod %}prod{% else %}dev{% endif %} AS e FROM tbl"},
			{"prefix_if", "SELECT {% if pre %}pre_{% endif %}col + 1 FROM tbl"},
			{"expr_then_if", "SELECT {{ a }}{% if v2 %}_v2{% endif %} + 1 FROM tbl"},
			{"digit_bridge_table_alias", "SELECT * FROM events_202{% if y %}6{% else %}5{% endif %}_01 AS e"},
			{"digit_bridge_expr_digits", "SELECT events_202{% if y %}6{% else %}5{% endif %}01 + 1 FROM tbl"},
			{"jinja_comment_in_ident", "SELECT * FROM events_{# note #}prod AS e"},
			{"jinja_comment_inside_if_ident", "SELECT * FROM events_{% if prod %}{# note #}prod{% else %}dev{% endif %} AS e"},
			{"if_suffix_full", "SELECT * FROM load_{% if full %}full{% else %}inc{% endif %}"},
			{"if_suffix_on", "SELECT flag_{% if on %}on{% else %}off{% endif %} + 1 FROM tbl"},
			{"if_suffix_end", "SELECT ts_{% if end %}end{% else %}start{% endif %} + 1 FROM tbl"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				proj := parseShadow(t, tc.src)
				if len(proj.Exprs) == 0 {
					assert.Len(t, proj.SQL, len(tc.src))
				}
				if len(proj.Branches) > 0 {
					brProj := syntax.ProjectBranch(tc.src, nil, proj.Branches[0])
					_, err := googlesql.ParseScript(brProj.SQL, bqlang.DefaultParserOptions(), bqlang.DefaultErrorMessageOptions())
					require.NoError(t, err, "ProjectBranch(%q) -> %q", tc.src, brProj.SQL)
				}
			})
		}
	})
}

func TestValidationFixes_V3_2_LineCommentJinjaSinglePass(t *testing.T) {
	t.Run("WalkLineCommentJinjaTags parses tags and skips strings and dicts", func(t *testing.T) {
		src := "-- {{ {'a': '%}'} }} {# {% ignored %} #} {% set x = '%}' %} {% if a == 1 %}{% endif %}"
		toks := syntax.Scan(src)
		require.Len(t, toks, 1)

		var got []syntax.LineCommentJinjaTag
		errOff, errKind := syntax.WalkLineCommentJinjaTags(src, toks[0], func(tag syntax.LineCommentJinjaTag) bool {
			got = append(got, tag)

			return true
		})
		assert.Equal(t, syntax.LineCommentJinjaOK, errKind)
		assert.Equal(t, 0, errOff)
		require.Len(t, got, 3)
		assert.Equal(t, "set", got[0].Keyword)
		assert.True(t, got[0].HasAssign)
		assert.Equal(t, "if", got[1].Keyword)
		assert.False(t, got[1].HasAssign)
		assert.Equal(t, "endif", got[2].Keyword)
	})

	t.Run("ProjectSQL 1000 tags on one line comment stays O(N)", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("{% if outer %}\n-- ")
		for range 1000 {
			sb.WriteString("{% if x %}{% endif %}")
		}
		sb.WriteString("\nSELECT 1;\n{% endif %}\n")
		src := sb.String()
		toks := syntax.Scan(src)

		// Warm up once, then measure deterministic TotalAlloc for one call.
		_ = syntax.ProjectSQL(src, toks)
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		proj := syntax.ProjectSQL(src, toks)
		runtime.ReadMemStats(&m1)

		allocBytes := m1.TotalAlloc - m0.TotalAlloc
		assert.Contains(t, proj.SQL, "SELECT 1;")
		assert.Less(t, allocBytes, uint64(2*1024*1024),
			"1000-tag comment line should allocate O(N) (< 2 MiB, was 755 MiB), got %d B", allocBytes)
	})
}
