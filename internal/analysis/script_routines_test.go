package analysis_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

func semanticMessages(diags []analysis.Diagnostic) []string {
	var out []string
	for _, d := range diags {
		if d.Code == "semantic" {
			out = append(out, d.Message)
		}
	}

	return out
}

// TestScriptRoutinesAcrossEdits checks that a function a script defines stays
// visible to later statements when the editor reuses the cached analysis of
// the defining statement, and that changing the definition re-analyzes the
// statements that call it.
func TestScriptRoutinesAcrossEdits(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	_, eng := newTestStoreAndEngine(t)
	uri := "file:///routines.sql"

	const def = "CREATE TEMP FUNCTION sq(x FLOAT64) RETURNS FLOAT64 AS (x * x);\n"

	eng.OpenDocument(uri, def+"SELECT sq(1.5) + 1;\n", 1, nil)
	diags, err := eng.Diagnostics(ctx, uri)
	require.NoError(t, err)
	assert.Empty(t, semanticMessages(diags))

	// Only the call changes, so the definition comes from the cache.
	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: def + "SELECT sq(2.5) + 1;\n"}}))
	diags, err = eng.Diagnostics(ctx, uri)
	require.NoError(t, err)
	assert.Empty(t, semanticMessages(diags), "cached definition must still register sq")

	// A definition returning STRING makes the unchanged call invalid.
	require.NoError(t, eng.ChangeDocument(uri, 3, []syntax.TextChange{{
		Text: "CREATE TEMP FUNCTION sq(x FLOAT64) RETURNS STRING AS (CAST(x AS STRING));\nSELECT sq(2.5) + 1;\n",
	}}))
	diags, err = eng.Diagnostics(ctx, uri)
	require.NoError(t, err)
	msgs := semanticMessages(diags)
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0], "operator +")

	// A call before the definition is still an error.
	require.NoError(t, eng.ChangeDocument(uri, 4, []syntax.TextChange{{Text: "SELECT sq(2.5);\n" + def}}))
	diags, err = eng.Diagnostics(ctx, uri)
	require.NoError(t, err)
	msgs = semanticMessages(diags)
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0], "function not found: sq")
}
