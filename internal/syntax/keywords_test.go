package syntax_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

func TestKeywordSetsAndSimpleIdent(t *testing.T) {
	t.Parallel()

	assert.True(t, syntax.IsReservedKeyword("select"))
	assert.True(t, syntax.IsReservedKeyword("QUALIFY"))
	assert.False(t, syntax.IsReservedKeyword("table"))
	assert.False(t, syntax.IsReservedKeyword("user_id"))

	assert.True(t, syntax.IsNonReservedKeyword("table"))
	assert.True(t, syntax.IsNonReservedKeyword("SAFE_CAST"))
	assert.False(t, syntax.IsNonReservedKeyword("select"))

	assert.True(t, syntax.IsKeyword("select"))
	assert.True(t, syntax.IsKeyword("table"))
	assert.False(t, syntax.IsKeyword("user_id"))

	assert.True(t, syntax.IsNiladicFunction("current_date"))
	assert.True(t, syntax.IsNiladicFunction("SESSION_USER"))
	assert.False(t, syntax.IsNiladicFunction("select"))

	assert.True(t, syntax.IsPseudoColumn("_partitiondate"))
	assert.True(t, syntax.IsPseudoColumn("_TABLE_SUFFIX"))
	assert.False(t, syntax.IsPseudoColumn("id"))

	assert.True(t, syntax.IsSimpleIdent("user_id"))
	assert.True(t, syntax.IsSimpleIdent("_x1"))
	assert.False(t, syntax.IsSimpleIdent(""))
	assert.False(t, syntax.IsSimpleIdent("1abc"))
	assert.False(t, syntax.IsSimpleIdent("a-b"))
	assert.False(t, syntax.IsSimpleIdent("café"))
}

func TestKeywordLookupsZeroAlloc(t *testing.T) {
	allocs := testing.AllocsPerRun(200, func() {
		_ = syntax.IsKeyword("select")
		_ = syntax.IsKeyword("table")
		_ = syntax.IsKeyword("user_id")
		_ = syntax.IsNiladicFunction("current_timestamp")
		_ = syntax.IsPseudoColumn("_partitiontime")
		_ = syntax.IsSimpleIdent("order_id")
	})
	assert.Zero(t, allocs)
}

func TestTokenHelpersAndJinjaMethods(t *testing.T) {
	t.Parallel()

	src := "SELECT /* c */ a, {#- note -#} {{ x }} {% if ok %} 1 {% endif %}"
	toks := syntax.Scan(src)

	tok, ok := syntax.FirstCodeToken(toks, 0, len(src))
	require.True(t, ok)
	assert.True(t, tok.IsSQLWord(src, "select"))
	assert.True(t, tok.IsSQLCode())

	comma, ok := syntax.FindSQLCodeToken(toks, src, 0, len(src), ",")
	require.True(t, ok)
	assert.True(t, comma.IsSQLPunct(src, ","))

	aTok, ok := syntax.FindSQLWord(toks, src, 0, int(comma.Start), "a")
	require.True(t, ok)
	assert.Equal(t, "a", aTok.Text(src))

	prevIdx := syntax.PrevNonTriviaToken(toks, int(aTok.Start), 0)
	require.GreaterOrEqual(t, prevIdx, 0)
	assert.Equal(t, "SELECT", toks[prevIdx].Text(src))

	nextIdx := syntax.NextNonTriviaToken(toks, int(aTok.End), len(src))
	require.GreaterOrEqual(t, nextIdx, 0)
	assert.Equal(t, ",", toks[nextIdx].Text(src))

	var sawComment, sawExpr, sawBlock bool
	for i, tk := range toks {
		switch tk.Kind {
		case syntax.TokenJinjaComment:
			s, e, valid := tk.JinjaCommentInnerSpan(src)
			require.True(t, valid)
			assert.Equal(t, " note ", src[s:e])
			sawComment = true
		case syntax.TokenJinjaExprOpen:
			assert.True(t, tk.IsJinjaOpen())
			closeIdx := syntax.FindMatchingJinjaClose(toks, i)
			require.Greater(t, closeIdx, i)
			assert.True(t, toks[closeIdx].IsJinjaClose())
			assert.Equal(t, " x ", src[tk.End:toks[closeIdx].Start])
			sawExpr = true
		case syntax.TokenJinjaBlockOpen:
			closeIdx := syntax.FindMatchingJinjaClose(toks, i)
			require.Greater(t, closeIdx, i)
			assert.True(t, toks[closeIdx].IsJinjaClose())
			sawBlock = true
		default:
		}
	}

	assert.True(t, sawComment)
	assert.True(t, sawExpr)
	assert.True(t, sawBlock)

	assert.True(t, syntax.HasJinjaDelimiters("{{ x }}"))
	assert.True(t, syntax.HasJinjaDelimiters("{% if a %}"))
	assert.True(t, syntax.HasJinjaDelimiters("{# c #}"))
	assert.False(t, syntax.HasJinjaDelimiters("SELECT 1"))
}
