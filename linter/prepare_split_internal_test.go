package linter

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

// TestNonBlankStatementSpansReusesSourceTokens checks that splitting with
// the source's tokens gives the spans of a fresh split, for sources whose
// projection is the source itself and for sources with comments, Jinja and
// script blocks, whose projection differs; and that a plain source is not
// scanned again. It is not parallel, because it counts allocations.
func TestNonBlankStatementSpansReusesSourceTokens(t *testing.T) {
	plain := strings.Repeat("SELECT a, b FROM t WHERE c = 1;\n", 200)
	sources := map[string]string{
		"plain":   plain,
		"comment": "SELECT 1; -- note\nSELECT 2;\n/* block */ SELECT 3;",
		"jinja":   "SELECT {{ col }} FROM t;\n{% if x %}SELECT 2;{% endif %}",
		"script":  "BEGIN\n  SELECT 1;\n  IF x THEN SELECT 2; END IF;\nEND;\nSELECT 3;\n\n;",
	}

	for name, src := range sources {
		tokens, _ := syntax.ScanWithFlags(src)
		proj := syntax.ProjectSQL(src, tokens)

		var want []syntax.StatementSpan
		for _, sp := range syntax.SplitStatements(proj.SQL, nil) {
			if strings.TrimSpace(proj.SQL[sp.Start:sp.End]) != "" {
				want = append(want, sp)
			}
		}

		require.Equal(t, want, nonBlankStatementSpans(proj.SQL, src, tokens), name)
	}

	tokens, _ := syntax.ScanWithFlags(plain)
	proj := syntax.ProjectSQL(plain, tokens)
	require.Equal(t, plain, proj.SQL)

	reused := testing.AllocsPerRun(5, func() { _ = nonBlankStatementSpans(proj.SQL, plain, tokens) })
	rescanned := testing.AllocsPerRun(5, func() { _ = nonBlankStatementSpans(proj.SQL, plain, nil) })
	assert.Less(t, reused, rescanned, "a plain source is split with its own tokens")
}

// TestTableRefsIncludeTVFTableArguments checks that the tables passed as
// TABLE arguments are prewarmed with the rest: ML.PREDICT(MODEL m, TABLE
// users) reads users, which the scope index does not list.
func TestTableRefsIncludeTVFTableArguments(t *testing.T) {
	l, err := New()
	require.NoError(t, err)

	parsed, err := l.ParseInput(t.Context(), "SELECT * FROM ML.PREDICT(MODEL wh.m, TABLE users)\n", CheckOptions{Filename: "x.sql"}) //nolint:unqueryvet // SQL test fixture
	require.NoError(t, err)
	assert.Equal(t, []catalog.TableRef{{Project: "p", Dataset: "wh", Table: "users"}}, parsed.TableRefs("p", "wh"))
	assert.Equal(t, []catalog.TableRef{{Project: "p", Dataset: "wh", Table: "m"}}, parsed.ModelRefs("p", "wh"))
}
