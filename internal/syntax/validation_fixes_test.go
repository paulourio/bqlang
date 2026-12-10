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
			{"INSERT_VALUES", "INSERT INTO {{ tbl }}VALUES (1)", "__bqpls_expr_0__ VALUES (1)"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				proj := parseShadow(t, tc.src)
				assert.Contains(t, proj.SQL, tc.want)
			})
		}

		// OVER keyword must still be separated from the placeholder rather than glued.
		overSrc := "SELECT {{ fn }}OVER (PARTITION BY a) FROM tbl"
		overProj := syntax.ProjectSQL(overSrc, syntax.Scan(overSrc))
		assert.Contains(t, overProj.SQL, "__bqpls_expr_0__ OVER (PARTITION BY a)")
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
