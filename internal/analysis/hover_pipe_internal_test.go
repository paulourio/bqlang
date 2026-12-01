package analysis

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

func newPipeHoverEngine(t *testing.T) *Engine {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.BigQueryAPIEnabled = false
	opts.DefaultProject, opts.DefaultDataset = "p", "d"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref: catalog.TableRef{Project: "p", Dataset: "d", Table: "t"}, Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{{Name: "a", Type: "INT64"}, {Name: "b", Type: "STRING"}, {Name: "arr", Type: "INT64", Mode: catalog.ModeRepeated}},
	})
	store.PutTable(&catalog.TableMeta{
		Ref: catalog.TableRef{Project: "p", Dataset: "d", Table: "u"}, Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{{Name: "a", Type: "INT64"}, {Name: "c", Type: "DATE"}},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	return eng
}

// TestHoverPipeOperatorsAndFromShowRows hovers pipe operators and FROM
// keywords and checks the rows the card lists, in order, against what the
// query produces at that point. It is not parallel, since it analyzes on
// the shared WASM runtime.
func TestHoverPipeOperatorsAndFromShowRows(t *testing.T) {
	eng := newPipeHoverEngine(t)

	const pipe = "FROM t\n|> WHERE a > 1\n|> EXTEND a * 2 AS d\n|> AGGREGATE COUNT(*) AS n GROUP BY b\n|> SELECT n"
	const join = "FROM t |> JOIN u USING (a) |> DROP b, arr |> RENAME c AS day |> ORDER BY a |> LIMIT 5"

	cases := []struct {
		name, sql, at, label string
		cols                 []string // "name type", in order
	}{
		{"leading FROM", pipe, "FROM", "FROM", []string{"a INT64", "b STRING", "arr ARRAY<INT64>"}},
		{"on |>", pipe, "|> EXTEND", "|> EXTEND", []string{"a INT64", "b STRING", "arr ARRAY<INT64>", "d INT64"}},
		{"on the operator word", pipe, "AGGREGATE", "|> AGGREGATE", []string{"b STRING", "n INT64"}},
		{"WHERE keeps the columns", pipe, "WHERE", "|> WHERE", []string{"a INT64", "b STRING", "arr ARRAY<INT64>"}},
		{"JOIN USING merges the key", join, "|> JOIN", "|> JOIN", []string{"a INT64", "b STRING", "arr ARRAY<INT64>", "c DATE"}},
		{"DROP removes columns", join, "DROP", "|> DROP", []string{"a INT64", "c DATE"}},
		{"RENAME renames", join, "RENAME", "|> RENAME", []string{"a INT64", "day DATE"}},
		{"ORDER BY label", join, "ORDER", "|> ORDER BY", []string{"a INT64", "day DATE"}},
		{"join kind label", "FROM t |> LEFT OUTER JOIN u USING (a)", "LEFT", "|> LEFT OUTER JOIN", []string{"a INT64", "b STRING", "arr ARRAY<INT64>", "c DATE"}},
		{"pipe SELECT mid-chain", "FROM t |> SELECT a, b |> WHERE a > 0 |> SELECT b", "SELECT a", "|> SELECT", []string{"a INT64", "b STRING"}},
		{"SELECT before pipes shows its own rows", "SELECT a, b FROM t |> WHERE a > 0 |> SELECT b", "SELECT a", "SELECT", []string{"a INT64", "b STRING"}},
		{"FROM of a SELECT", "SELECT a FROM t JOIN u USING (a) WHERE a > 0", "FROM", "FROM", []string{"a INT64", "b STRING", "arr ARRAY<INT64>", "c DATE"}},
		{"pipe in a CTE body", "WITH c AS (FROM t |> EXTEND a + 1 AS x) SELECT * FROM c", "|> EXTEND", "|> EXTEND", []string{"a INT64", "b STRING", "arr ARRAY<INT64>", "x INT64"}},
		{"CTE reading an earlier CTE", "WITH c AS (SELECT 1 AS k), d AS (FROM c |> EXTEND k + 1 AS z) SELECT * FROM d", "|> EXTEND", "|> EXTEND", []string{"k INT64", "z INT64"}},
		{"pipe after a query with WITH", "WITH c AS (SELECT a FROM t) SELECT * FROM c |> EXTEND a + 1 AS y", "|> EXTEND", "|> EXTEND", []string{"a INT64", "y INT64"}},
		{"pipe in a table subquery", "SELECT x FROM (FROM t |> EXTEND a + 1 AS x)", "|> EXTEND", "|> EXTEND", []string{"a INT64", "b STRING", "arr ARRAY<INT64>", "x INT64"}},
		{"pipe in a CTE with triple-quoted string", "WITH c AS (FROM t |> EXTEND '''a)b''' AS s |> WHERE a > 0) SELECT * FROM c", "|> WHERE", "|> WHERE", []string{"a INT64", "b STRING", "arr ARRAY<INT64>", "s STRING"}},
		{"pipe in a CTE with raw string", `WITH c AS (FROM t |> EXTEND r'a)b\\' AS s |> WHERE a > 0) SELECT * FROM c`, "|> WHERE", "|> WHERE", []string{"a INT64", "b STRING", "arr ARRAY<INT64>", "s STRING"}},
	}

	for i, tc := range cases {
		uri := fmt.Sprintf("untitled:pipe_hover_%d.sql", i)
		eng.OpenDocument(uri, tc.sql, 1, nil)

		off := strings.Index(tc.sql, tc.at)
		require.GreaterOrEqual(t, off, 0, tc.name)

		h, err := eng.Hover(t.Context(), uri, syntax.NewLineIndex(tc.sql).PositionAt(off))
		require.NoError(t, err, tc.name)
		require.NotNil(t, h, tc.name)

		var want strings.Builder
		fmt.Fprintf(&want, "**`%s`** → %d column", tc.label, len(tc.cols))
		assert.Contains(t, h.Contents.Value, want.String(), tc.name)

		var rows []string
		for line := range strings.SplitSeq(h.Contents.Value, "\n") {
			if strings.HasPrefix(line, "| `") {
				f := strings.Split(line, "`")
				rows = append(rows, f[1]+" "+f[3])
			}
		}
		assert.Equal(t, tc.cols, rows, tc.name)
	}
}

// TestHoverPipeControls checks what keeps its previous hover: a column
// inside a pipe operator, and a FROM whose clause only analyzes with its
// enclosing query, as a correlated UNNEST does.
func TestHoverPipeControls(t *testing.T) {
	eng := newPipeHoverEngine(t)

	sql := "FROM t |> WHERE a > 1"
	eng.OpenDocument("untitled:col.sql", sql, 1, nil)
	h, err := eng.Hover(t.Context(), "untitled:col.sql", syntax.NewLineIndex(sql).PositionAt(strings.Index(sql, "a >")))
	require.NoError(t, err)
	require.NotNil(t, h)
	assert.Contains(t, h.Contents.Value, "**`a`** : `INT64`")
	assert.NotContains(t, h.Contents.Value, "per row")

	corr := "SELECT (SELECT x FROM UNNEST(t.arr) AS x LIMIT 1) AS first FROM t"
	eng.OpenDocument("untitled:corr.sql", corr, 1, nil)
	h, err = eng.Hover(t.Context(), "untitled:corr.sql", syntax.NewLineIndex(corr).PositionAt(strings.Index(corr, "FROM UNNEST")))
	require.NoError(t, err)
	if h != nil {
		assert.NotContains(t, h.Contents.Value, "per row")
	}
}

func TestPipeOperatorLabel(t *testing.T) {
	t.Parallel()

	for text, want := range map[string]string{
		"|> WHERE a > 1":                   "|> WHERE",
		"|>where a":                        "|> WHERE",
		"|> ORDER BY a":                    "|> ORDER BY",
		"|> AGGREGATE COUNT(*) GROUP BY b": "|> AGGREGATE",
		"|> LEFT OUTER JOIN u USING (a)":   "|> LEFT OUTER JOIN",
		"|> CROSS JOIN u":                  "|> CROSS JOIN",
		"|> JOIN u ON TRUE":                "|> JOIN",
		"|>":                               "|>",
	} {
		assert.Equal(t, want, pipeOperatorLabel(text), text)
	}
}

func TestWrapsInParens(t *testing.T) {
	t.Parallel()

	for sql, want := range map[string]bool{
		"(FROM t |> WHERE x)":                     true,
		"(FROM t) |> WHERE (x)":                   false,
		"(SELECT ')' AS p)":                       true,
		"(SELECT '''a)b''' AS p)":                 true,
		`(SELECT """a)b""" AS p)`:                 true,
		`(SELECT r'a)b\\' AS p)`:                  true,
		`(SELECT rb"a)b\\" AS p)`:                 true,
		"(SELECT 1 # )\n)":                        true,
		"(SELECT 1 -- )\n)":                       true,
		"(SELECT 1 /* ) */)":                      true,
		"(SELECT 1 /* unclosed)":                  false,
		"(SELECT 1 {# ) #})":                      true,
		"(SELECT 1 {% if ')' %} + 2 {% endif %})": true,
		"(SELECT 1) UNION ALL (SELECT 2)":         false,
		"FROM t":                                  false,
	} {
		assert.Equal(t, want, wrapsInParens(sql, 0, len(sql)), sql)
	}
}
