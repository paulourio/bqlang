package analysis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

// TestDefinitionAfterDeclarationMoves checks go-to-definition on script
// symbols whose declaring statement moved without changing, so its analysis
// comes from the statement cache.
func TestDefinitionAfterDeclarationMoves(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		text string
		use  syntax.Position // position of the use, after the edit
		def  syntax.Range    // expected definition, after the edit
	}{
		{
			name: "DECLARE",
			text: "DECLARE x INT64 DEFAULT 1;\nSELECT x;",
			use:  syntax.Position{Line: 3, Character: 7},
			def:  syntax.Range{Start: syntax.Position{Line: 2, Character: 8}, End: syntax.Position{Line: 2, Character: 9}},
		},
		{
			name: "CREATE TEMP TABLE",
			text: "CREATE TEMP TABLE tmp AS SELECT 1 AS v;\nSELECT v FROM tmp;",
			use:  syntax.Position{Line: 3, Character: 15},
			def:  syntax.Range{Start: syntax.Position{Line: 2, Character: 18}, End: syntax.Position{Line: 2, Character: 21}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, eng := newMemoryOnlyEngine(t)
			const uri = "untitled:moved_decl.sql"
			eng.OpenDocument(uri, tc.text, 1, nil)

			start := syntax.Position{}
			require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{
				Range: &syntax.Range{Start: start, End: start},
				Text:  "\n\n",
			}}))

			parses := eng.freshParses.Load()
			locs, err := eng.Definition(t.Context(), uri, tc.use)
			require.NoError(t, err)
			require.Len(t, locs, 1)
			assert.Equal(t, tc.def, locs[0].Range)
			assert.Equal(t, parses, eng.freshParses.Load(), "Definition reuses the analysis")
		})
	}
}
