package analysis

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

func insertAt(t *testing.T, eng *Engine, uri string, version int, pos syntax.Position, text string) {
	t.Helper()

	require.NoError(t, eng.ChangeDocument(uri, version, []syntax.TextChange{{
		Range: &syntax.Range{Start: pos, End: pos},
		Text:  text,
	}}))
}

func TestEngineCachesEveryLiveStatement(t *testing.T) {
	t.Parallel()

	_, eng := newMemoryOnlyEngine(t)

	const n = 600
	lines := make([]string, n)
	for i := range lines {
		lines[i] = fmt.Sprintf("SELECT %d AS v;", i)
	}
	lines[n-1] = "SELECT no_such_column;"

	const uri = "untitled:live_cache.sql"
	eng.OpenDocument(uri, strings.Join(lines, "\n"), 1, nil)

	parses, analyses := eng.freshParses.Load(), eng.freshAnalyses.Load()
	insertAt(t, eng, uri, 2, syntax.Position{Line: 300, Character: len("SELECT 300")}, "0")
	_, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), eng.freshParses.Load()-parses, "fresh parses for one edited statement")
	assert.Equal(t, uint64(1), eng.freshAnalyses.Load()-analyses, "fresh analyses for one edited statement")

	diagStart := func() syntax.Position {
		diags, diagErr := eng.Diagnostics(t.Context(), uri)
		require.NoError(t, diagErr)
		require.Len(t, diags, 1)

		return diags[0].Range.Start
	}

	before := diagStart()
	parses = eng.freshParses.Load()
	insertAt(t, eng, uri, 3, syntax.Position{Line: n - 1, Character: 0}, "    ")
	after := diagStart()
	assert.Equal(t, parses, eng.freshParses.Load(), "indenting a statement reuses its cached parse")
	assert.Equal(t, before.Line, after.Line)
	assert.Equal(t, before.Character+4, after.Character, "diagnostic follows the indented statement")
}

func TestEngineKeepsJinjaBranchStatementsCached(t *testing.T) {
	t.Parallel()

	_, eng := newMemoryOnlyEngine(t)

	var b strings.Builder
	for i := range 20 {
		fmt.Fprintf(&b, "{%% if flag %%}\nSELECT %d AS a;\n{%% else %%}\nSELECT %d AS b;\n{%% endif %%}\n", i, i)
	}

	const uri = "untitled:jinja_cache.sql"
	eng.OpenDocument(uri, b.String(), 1, nil)
	_, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)

	parses := eng.freshParses.Load()
	eng.InvalidateCatalog(catalogRefForTest())
	_, err = eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)
	assert.Equal(t, parses, eng.freshParses.Load(), "a re-pass over unchanged text parses nothing")
}

func catalogRefForTest() catalog.TableRef {
	return catalog.TableRef{Project: "proj", Dataset: "ds", Table: "any"}
}
