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

// symbolCorpusDocument covers every outline shape: named DDL with nested
// CTEs, DECLARE lists, labeled and unlabeled blocks, pipe syntax, Jinja
// macros and a statement that maps only partly to the original text.
func symbolCorpusDocument() string {
	return strings.Join([]string{
		"{% macro m(a) %}{{ a }}{% endmacro %}",
		"DECLARE a, b INT64 DEFAULT 1;",
		"CREATE TEMP TABLE t1 AS WITH c1 AS (SELECT 1 AS x), c2 AS (WITH inner_c AS (SELECT 2) SELECT * FROM inner_c) SELECT * FROM c1, c2;",
		"CREATE VIEW p.d.v1 AS SELECT 1 AS y;",
		"CREATE TEMP FUNCTION f1(x INT64) AS (x + 1);",
		"CREATE PROCEDURE p.d.proc1() BEGIN DECLARE z INT64; CREATE TEMP TABLE t2 AS SELECT 1 AS q; END;",
		"lbl: BEGIN DECLARE w STRING; END;",
		"BEGIN CREATE TEMP TABLE t3 AS SELECT 1 AS r; EXCEPTION WHEN ERROR THEN CREATE TEMP TABLE t4 AS SELECT 2 AS s; END;",
		"BEGIN SELECT 1; END;",
		"FROM t1 |> WHERE x > 0;",
		"CREATE TEMP TABLE {{ name }} AS WITH c3 AS (SELECT 3) SELECT * FROM c3;",
		"WITH c4 AS (SELECT 4) SELECT * FROM c4;",
	}, "\n")
}

func newSymbolTestEngine(t *testing.T) *Engine {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	return eng
}

func freshDocumentSymbols(t *testing.T, text string) []DocumentSymbol {
	t.Helper()

	eng := newSymbolTestEngine(t)
	eng.OpenDocument("untitled:fresh.sql", text, 1, nil)
	syms, err := eng.DocumentSymbols(t.Context(), "untitled:fresh.sql")
	require.NoError(t, err)

	return syms
}

// TestDocumentSymbolsAfterEditsMatchFreshDocument edits a document so that
// statements shift lines and columns, change, disappear and return, and
// checks after every edit that the outline equals the outline of a fresh
// engine opened on the same text. Cached outlines are statement-local, so
// a stale absolute position would show up here.
func TestDocumentSymbolsAfterEditsMatchFreshDocument(t *testing.T) {
	t.Parallel()

	eng := newSymbolTestEngine(t)
	const uri = "untitled:symbols.sql"
	text := symbolCorpusDocument()
	eng.OpenDocument(uri, text, 1, nil)

	initial, err := eng.DocumentSymbols(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, initial, 11, "the corpus outline changed; update the test")

	edits := []struct {
		name string
		edit func(cur string) (start, end int, insert string)
	}{
		{"prepend line", func(string) (int, int, string) { return 0, 0, "SELECT 0;\n" }},
		{"indent DECLARE", func(cur string) (int, int, string) {
			i := strings.Index(cur, "DECLARE a")
			return i, i, "   "
		}},
		{"rename view", func(cur string) (int, int, string) {
			i := strings.Index(cur, "v1 AS")
			return i, i + 2, "view_renamed"
		}},
		{"break procedure", func(cur string) (int, int, string) {
			i := strings.Index(cur, "BEGIN DECLARE z")
			return i, i + len("BEGIN"), "BEGN"
		}},
		{"repair procedure", func(cur string) (int, int, string) {
			i := strings.Index(cur, "BEGN DECLARE z")
			return i, i + len("BEGN"), "BEGIN"
		}},
		{"delete first CTE statement", func(cur string) (int, int, string) {
			i := strings.Index(cur, "CREATE TEMP TABLE t1")
			j := strings.Index(cur[i:], "\n")
			return i, i + j + 1, ""
		}},
		{"move a statement into a Jinja block", func(cur string) (int, int, string) {
			i := strings.Index(cur, "WITH c4")
			return i, i, "{% if x %}SELECT 9;{% endif %}\n"
		}},
		{"join two lines", func(cur string) (int, int, string) {
			i := strings.Index(cur, "\nlbl:")
			return i, i + 1, " "
		}},
	}

	cur := text
	for i, ed := range edits {
		start, end, insert := ed.edit(cur)
		require.GreaterOrEqual(t, start, 0, ed.name)

		idx := syntax.NewLineIndex(cur)
		rng := syntax.Range{Start: idx.PositionAt(start), End: idx.PositionAt(end)}
		require.NoError(t, eng.ChangeDocument(uri, i+2, []syntax.TextChange{{Range: &rng, Text: insert}}), ed.name)
		cur = cur[:start] + insert + cur[end:]

		got, err := eng.DocumentSymbols(t.Context(), uri)
		require.NoError(t, err, ed.name)
		assert.Equal(t, freshDocumentSymbols(t, cur), got, ed.name)
	}
}

// TestDocumentSymbolsWalkOnlyChangedStatements checks that a keystroke
// walks the AST of the changed statement only, not of every statement.
func TestDocumentSymbolsWalkOnlyChangedStatements(t *testing.T) {
	t.Parallel()

	const stmts = 200

	eng := newSymbolTestEngine(t)
	const uri = "untitled:walks.sql"
	text := perfDocument(stmts, false)
	eng.OpenDocument(uri, text, 1, nil)

	_, err := eng.DocumentSymbols(t.Context(), uri)
	require.NoError(t, err)
	assert.Equal(t, uint64(stmts), eng.symbolWalks.Load())

	marker := fmt.Sprintf("col_%d,", stmts/2)
	off := strings.Index(text, marker) + len(marker) - 1
	pos := syntax.NewLineIndex(text).PositionAt(off)

	const keys = 5
	for v := 2; v < keys+2; v++ {
		require.NoError(t, eng.ChangeDocument(uri, v, []syntax.TextChange{
			{Range: &syntax.Range{Start: pos, End: pos}, Text: "x"},
		}))
		_, err = eng.DocumentSymbols(t.Context(), uri)
		require.NoError(t, err)
		_, err = eng.DocumentSymbols(t.Context(), uri)
		require.NoError(t, err)
	}

	assert.Equal(t, uint64(stmts+keys), eng.symbolWalks.Load())
}
