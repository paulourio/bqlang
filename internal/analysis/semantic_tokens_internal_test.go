package analysis

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveOverlapsPreservesSplitTails(t *testing.T) {
	t.Parallel()

	in := []ByteSemanticToken{
		{Start: 0, End: 10, Type: TokenString, Priority: priorityScanner},
		{Start: 3, End: 7, Type: TokenVariable, Priority: priorityAST},
		{Start: 5, End: 8, Type: TokenProperty, Modifiers: ModPartitioned, Priority: priorityResolved},
	}

	got := resolveOverlaps(in)
	want := []ByteSemanticToken{
		{Start: 0, End: 3, Type: TokenString, Priority: priorityScanner},
		{Start: 3, End: 5, Type: TokenVariable, Priority: priorityAST},
		{Start: 5, End: 8, Type: TokenProperty, Modifiers: ModPartitioned, Priority: priorityResolved},
		{Start: 8, End: 10, Type: TokenString, Priority: priorityScanner},
	}

	assert.Equal(t, want, got)
}

func TestFlatASTTokensNestedDMLWhereNotClassModification(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(nil, nil)
	require.NoError(t, err)

	findToken := func(t *testing.T, sql string, toks []ByteSemanticToken, needle string) ByteSemanticToken {
		t.Helper()

		start := strings.Index(sql, needle)
		require.GreaterOrEqual(t, start, 0, "needle %q not in %q", needle, sql)
		end := start + len(needle)

		for _, tok := range toks {
			if tok.Start == start && tok.End == end {
				return tok
			}
		}

		t.Fatalf("no AST semantic token at [%d,%d) (%q) in %+v", start, end, needle, toks)

		return ByteSemanticToken{}
	}

	openFlatTokens := func(t *testing.T, uri, sql string) []ByteSemanticToken {
		t.Helper()

		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))
		entry, ok := eng.lookupEntry(uri)
		require.True(t, ok)
		entry.mu.Lock()
		snap := entry.snapshot
		entry.mu.Unlock()

		require.Len(t, snap.Statements, 1)
		require.NoError(t, snap.Statements[0].ParseErr)
		require.NotNil(t, snap.Statements[0].FlatAST)

		return extractFlatASTTokens(snap.Statements[0].FlatAST)
	}

	t.Run("nested_array_delete_where_predicate", func(t *testing.T) {
		t.Parallel()

		const sql = "UPDATE t SET (DELETE t.arr[OFFSET(0)].items WHERE is_expired) WHERE TRUE"
		toks := openFlatTokens(t, "file:///nested_dml_delete.sql", sql)

		// Top-level UPDATE target remains Class|Modification.
		targetTok := findToken(t, sql, toks, "t")
		assert.Equal(t, TokenClass, targetTok.Type)
		assert.Equal(t, ModModification, targetTok.Modifiers)

		// Nested DELETE target is ASTDotIdentifier, so WHERE is_expired must
		// NOT be misclassified as a modified table target (TokenClass|ModModification).
		whereTok := findToken(t, sql, toks, "is_expired")
		assert.Equal(t, TokenProperty, whereTok.Type)
		assert.Equal(t, SemanticTokenModifier(0), whereTok.Modifiers)
	})

	t.Run("nested_array_update_where_predicate", func(t *testing.T) {
		t.Parallel()

		const sql = "UPDATE t SET (UPDATE t.arr[OFFSET(0)].items SET x = 1 WHERE is_expired) WHERE TRUE"
		toks := openFlatTokens(t, "file:///nested_dml_update.sql", sql)

		whereTok := findToken(t, sql, toks, "is_expired")
		assert.Equal(t, TokenProperty, whereTok.Type)
		assert.Equal(t, SemanticTokenModifier(0), whereTok.Modifiers)
	})

	t.Run("top_level_delete_target_path", func(t *testing.T) {
		t.Parallel()

		const sql = "DELETE FROM proj.ds.events WHERE is_expired"
		toks := openFlatTokens(t, "file:///top_level_delete.sql", sql)

		projTok := findToken(t, sql, toks, "proj")
		assert.Equal(t, TokenNamespace, projTok.Type)
		assert.Equal(t, ModModification, projTok.Modifiers)

		tblTok := findToken(t, sql, toks, "events")
		assert.Equal(t, TokenClass, tblTok.Type)
		assert.Equal(t, ModModification, tblTok.Modifiers)

		whereTok := findToken(t, sql, toks, "is_expired")
		assert.Equal(t, TokenProperty, whereTok.Type)
		assert.Equal(t, SemanticTokenModifier(0), whereTok.Modifiers)
	})
}
