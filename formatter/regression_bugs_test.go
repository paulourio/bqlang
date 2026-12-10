package formatter_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

func TestRegressionBugFixesIdempotenceAndEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("P1-01 composite identifiers idempotence, long vars, and params", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			in   string
			opts *formatter.PrintOptions
			want string
		}{
			{
				name: "suffix composite",
				in:   "SELECT * FROM events_{{ ds_nodash }} AS e",
				want: "SELECT *\n  FROM events_{{ ds_nodash }} AS e\n",
			},
			{
				name: "prefix composite",
				in:   "SELECT {{ prefix }}_col + 1 FROM tbl",
				want: "SELECT {{ prefix }}_col + 1\n  FROM tbl\n",
			},
			{
				name: "long prefix composite without padding leak",
				in:   "SELECT {{ very_long_jinja_variable_name_here }}_col + 1 FROM tbl",
				want: "SELECT {{ very_long_jinja_variable_name_here }}_col + 1\n  FROM tbl\n",
			},
			{
				name: "adjacent jinja expressions",
				in:   "SELECT {{ a }}{{ b }} FROM tbl",
				want: "SELECT {{ a }}{{ b }}\n  FROM tbl\n",
			},
			{
				name: "parameter with jinja expr",
				in:   "SELECT * FROM t WHERE x = @{{ param_name }}",
				want: "SELECT *\n  FROM t\n WHERE x = @{{ param_name }}\n",
			},
			{
				name: "uppercase identifier style preserves jinja tag verbatim",
				in:   "SELECT events_{{ ds_nodash }} FROM tbl",
				opts: func() *formatter.PrintOptions {
					o := formatter.DefaultPrintOptions()
					o.IdentifierStyle = formatter.UpperCase

					return o
				}(),
				want: "SELECT EVENTS_{{ ds_nodash }}\n  FROM TBL\n",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				out1, err := formatter.Format(tc.in, tc.opts)
				require.NoError(t, err)
				assert.Equal(t, tc.want, out1)

				out2, err := formatter.Format(out1, tc.opts)
				require.NoError(t, err)
				assert.Equal(t, out1, out2)
			})
		}
	})

	t.Run("P1-02 control blocks and standalone tags idempotence", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			in       string
			forbidAS bool
		}{
			{"SELECT\n{% for c in cols %}\n  {{ c }}, -- keep\n{% endfor %}\n  id\nFROM tbl", true},
			{"SELECT a {% if c1 %}{% if c2 %}, b{% endif %}{% endif %} FROM tbl", true},
			{"SELECT a {% if c %}{% do log('hi') %}, b{% endif %} FROM tbl", true},
			{"SELECT a {% if c %}{% set q %}x{% endset %}, b{% endif %} FROM tbl", true},
			{"SELECT 1;\n{% if run_extra %}\nSELECT 2;\n{% endif %}\nSELECT 3;", true},
			{"{% if create_tbl %}\nCREATE TABLE t (x INT64);\n{% endif %}\nSELECT * FROM t;", true},
			{"{% if load %}\nINSERT INTO t VALUES (1);\n{% endif %}", true},
			{"WITH cte1 AS (SELECT 1)\n{% if cond %}\n, cte2 AS (SELECT 2)\n{% endif %}\nSELECT * FROM cte1", false},
			{"WITH\n{% if cond %}\ncte1 AS (SELECT 1),\n{% endif %}\ncte2 AS (SELECT 2)\nSELECT * FROM cte2", false},
			{"SELECT a FROM tbl WHERE 1 = 1 {% if c1 %}{% if c2 %}AND b = 1{% endif %}{% endif %}", true},
			{"SELECT a FROM tbl WHERE 1 = 1 {% if cond %}AND b = 1 -- inline note{% endif %}", true},
			{"  {{ config(materialized='table') }}\nSELECT 1;", true},
			{"{% set x = 1 %} -- trailing comment\nSELECT {{ x }};", true},
		}

		for _, tc := range cases {
			out1, err := formatter.Format(tc.in, nil)
			require.NoError(t, err, "pass 1 failed for %q", tc.in)
			if tc.forbidAS {
				assert.NotContains(t, out1, " AS ", "unexpected AS in %q", out1)
			}

			out2, err := formatter.Format(out1, nil)
			require.NoError(t, err, "pass 2 failed for %q", out1)
			assert.Equal(t, out1, out2, "non-idempotent output for %q", tc.in)
		}
	})

	t.Run("P1-03 format off with trailing comment and bare CR multiline", func(t *testing.T) {
		t.Parallel()

		in := "-- bqlang: format off\nSELECT   {{ very_long_jinja_variable_name_here }}; -- keep\n-- bqlang: format on\nSELECT   2;\n"
		out1, err := formatter.Format(in, nil)
		require.NoError(t, err)
		assert.Contains(t, out1, "SELECT   {{ very_long_jinja_variable_name_here }}; -- keep\n")
		assert.Contains(t, out1, "SELECT 2;\n")

		out2, err := formatter.Format(out1, nil)
		require.NoError(t, err)
		assert.Equal(t, out1, out2)

		cr := "-- bqlang: format off\rSELECT   1;\r-- bqlang: format on\rSELECT   2;"
		crOut1, err := formatter.Format(cr, nil)
		require.NoError(t, err)
		assert.Equal(t, 2, strings.Count(strings.ToUpper(crOut1), "SELECT"))

		crOut2, err := formatter.Format(crOut1, nil)
		require.NoError(t, err)
		assert.Equal(t, crOut1, crOut2)
	})

	t.Run("P1-04 IS UNKNOWN comparison and nested parens idempotence", func(t *testing.T) {
		t.Parallel()

		cases := []string{
			"SELECT (a IS UNKNOWN) = (b IS UNKNOWN)",
			"SELECT (a IS UNKNOWN) IS NOT UNKNOWN",
			"SELECT -(a IS UNKNOWN)",
			"SELECT (a IS UNKNOWN) AND b",
		}

		for _, in := range cases {
			out1, err := formatter.Format(in, nil)
			require.NoError(t, err)
			mustParseGoogleSQL(t, "formatted "+in, out1)

			out2, err := formatter.Format(out1, nil)
			require.NoError(t, err)
			assert.Equal(t, out1, out2)
		}
	})

	t.Run("P1-05 multi-entry hint and multi-arg function with line comments", func(t *testing.T) {
		t.Parallel()

		cases := []string{
			"SELECT @{a=1 + (2 -- c\n), b=2} 1",
			"SELECT f(1 + (2 -- c\n), 3)",
			"SELECT f(1 + (2 -- c\n)) @{x=1}",
			"SELECT (1 IN (1 + (2 -- c\n)))",
		}

		for _, in := range cases {
			mustParseGoogleSQL(t, "input "+in, in)
			out1, err := formatter.Format(in, nil)
			require.NoError(t, err)
			mustParseGoogleSQL(t, "pass 1 "+in, out1)

			out2, err := formatter.Format(out1, nil)
			require.NoError(t, err)
			assert.Equal(t, out1, out2)
		}
	})

	t.Run("P2-11 CREATE PROCEDURE escaped language idempotence", func(t *testing.T) {
		t.Parallel()

		in := "CREATE PROCEDURE p() LANGUAGE `js\\`x` AS 'return 1;';"
		out1, err := formatter.Format(in, nil)
		require.NoError(t, err)
		mustParseGoogleSQL(t, "pass 1", out1)

		out2, err := formatter.Format(out1, nil)
		require.NoError(t, err)
		assert.Equal(t, out1, out2)
	})

	t.Run("P2-13 literal CR inside triple-quoted string and bytes literals protected", func(t *testing.T) {
		t.Parallel()

		in := "SELECT '''line1\r\nline2\rline3''', b'''a   \rb''', /* c1\r\nc2\rc3 */ 1 -- end\r\n"
		out, err := formatter.Format(in, nil)
		require.NoError(t, err)
		assert.Contains(t, out, "'''line1\r\nline2\rline3'''")
		assert.Contains(t, out, "b'''a   \rb'''")
		assert.Contains(t, out, "/* c1\nc2\nc3 */")
		assert.NotContains(t, out, "-- end\r")

		lt := formatter.NewLineTracker("a\rb\r\nc\n")
		assert.Equal(t, []int{1, 4, 6}, lt.StartPos)
		assert.Equal(t, 0, lt.LineOf(0))
		assert.Equal(t, 1, lt.LineOf(2))
		assert.Equal(t, 2, lt.LineOf(5))
	})

	t.Run("P2-15 procedural CASE WITH clause still aligns CTEs", func(t *testing.T) {
		t.Parallel()

		procCase := "CASE x\n  WHEN 1 THEN\n    WITH c AS (\n      SELECT 1\n    )\n    SELECT *\n      FROM c;\n  WHEN 2 THEN\n    SELECT 2;\nEND CASE;"
		layout, ok := formatter.LineLayout(procCase, 0, strings.Index(procCase, "      FROM c"), nil)
		require.True(t, ok)
		assert.Equal(t, 6, layout.Column)
	})
}
