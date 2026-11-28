package analysis

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

func TestApplyChangesDefersAnalysis(t *testing.T) {
	t.Parallel()

	_, eng := newMemoryOnlyEngine(t)

	const uri = "untitled:lazy.sql"
	eng.OpenDocument(uri, "SELECT 1 AS a;\nSELECT 2 AS b;", 1, nil)

	entry, ok := eng.lookupEntry(uri)
	require.True(t, ok)

	parses, analyses := eng.freshParses.Load(), eng.freshAnalyses.Load()
	for i := range 5 {
		pos := syntax.Position{Line: 1, Character: len("SELECT 2") + i}
		require.NoError(t, eng.ApplyChanges(uri, i+2, []syntax.TextChange{{
			Range: &syntax.Range{Start: pos, End: pos},
			Text:  "0",
		}}))
	}

	entry.mu.Lock()
	snapshot := entry.snapshot
	entry.mu.Unlock()
	assert.Nil(t, snapshot, "ApplyChanges leaves the snapshot to the next reader")
	assert.Equal(t, parses, eng.freshParses.Load(), "ApplyChanges parses nothing")
	assert.Equal(t, analyses, eng.freshAnalyses.Load(), "ApplyChanges analyzes nothing")

	_, snap, err := eng.ensureSnapshot(uri)
	require.NoError(t, err)
	assert.Equal(t, 6, snap.Version)
	assert.Equal(t, "SELECT 1 AS a;\nSELECT 200000 AS b;", snap.Text)
	require.Len(t, snap.Statements, 2)
	assert.True(t, strings.HasPrefix(snap.Statements[1].SQL, "SELECT 200000"), "statements come from the final text")
	assert.Equal(t, uint64(1), eng.freshParses.Load()-parses, "only the final text of the edited statement is parsed")

	diags, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)
	assert.Empty(t, diags)
}

func TestApplyChangesUnknownDocument(t *testing.T) {
	t.Parallel()

	_, eng := newMemoryOnlyEngine(t)
	require.ErrorIs(t, eng.ApplyChanges("untitled:missing.sql", 2, nil), ErrDocumentNotOpen)
}
