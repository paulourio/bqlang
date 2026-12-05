package tokscan_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/tokscan"
)

func TestCursorNavigationAndBinarySearch(t *testing.T) {
	t.Parallel()

	sql := "SELECT /* c */ a.b FROM my_tbl"
	toks := syntax.Scan(sql)
	cur := tokscan.NewCursor(sql, toks)

	first, ok := cur.Peek()
	require.True(t, ok)
	assert.Equal(t, "SELECT", first.Text(sql))

	t1, ok := cur.Next()
	require.True(t, ok)
	assert.Equal(t, "SELECT", t1.Text(sql))

	t2, ok := cur.Next()
	require.True(t, ok)
	assert.Equal(t, "a", t2.Text(sql))

	idx, found := cur.TokenAtOffset(strings.Index(sql, "my_tbl") + 2)
	require.True(t, found)
	assert.Equal(t, "my_tbl", toks[idx].Text(sql))

	// EOF offset matches trailing token.
	eofIdx, foundEOF := cur.TokenAtOffset(len(sql))
	require.True(t, foundEOF)
	assert.Equal(t, "my_tbl", toks[eofIdx].Text(sql))

	assert.True(t, tokscan.IsFollowedByOpenParen("FOO  (1)", 3))
	assert.False(t, tokscan.IsFollowedByOpenParen("FOO  bar", 3))
}

func TestParenScopeIndexO1LookupAndCallClause(t *testing.T) {
	t.Parallel()

	sql := "SELECT EXTRACT(YEAR FROM dt), arr[0], (SELECT 1 FROM t); SELECT (1"
	nt := tokscan.NonTrivia(syntax.Scan(sql))
	idx := tokscan.BuildParenScopeIndex(sql, nt)

	// Find '(' after EXTRACT.
	openExtract := -1
	openSubq := -1
	openBracket := -1
	openUnclosed := -1
	for i, tk := range nt {
		if tk.Kind != syntax.TokenPunct {
			continue
		}
		switch tk.Text(sql) {
		case "(":
			switch {
			case openExtract < 0:
				openExtract = i
			case openSubq < 0:
				openSubq = i
			default:
				openUnclosed = i
			}
		case "[":
			openBracket = i
		}
	}
	require.GreaterOrEqual(t, openExtract, 0)
	require.GreaterOrEqual(t, openSubq, 0)
	require.GreaterOrEqual(t, openBracket, 0)
	require.GreaterOrEqual(t, openUnclosed, 0)

	// EXTRACT(...) scope is marked IsCallClause.
	assert.True(t, idx.ScopeOf(openExtract+1).IsCallClause)
	closeExtract, ok := idx.CloseIdx(openExtract)
	require.True(t, ok)
	assert.Equal(t, ")", nt[closeExtract].Text(sql))
	assert.Equal(t, closeExtract+1, idx.SkipBalanced(sql, nt, openExtract))

	// arr[0] bracket match.
	closeBrk, ok := idx.CloseIdx(openBracket)
	require.True(t, ok)
	assert.Equal(t, "]", nt[closeBrk].Text(sql))
	assert.Equal(t, 1, idx.DepthAt(openBracket+1))

	// Subquery scope is NOT a call clause and matches its close paren.
	assert.False(t, idx.ScopeOf(openSubq+1).IsCallClause)
	assert.Equal(t, openSubq, idx.EnclosingOpen(openSubq+1))
	closeSubq, ok := idx.CloseIdx(openSubq)
	require.True(t, ok)
	assert.Equal(t, ")", nt[closeSubq].Text(sql))

	// Unclosed paren at end returns len(nt) on SkipBalanced and OpenDepthEnd == 1.
	_, ok = idx.CloseIdx(openUnclosed)
	assert.False(t, ok)
	assert.Equal(t, len(nt), idx.SkipBalanced(sql, nt, openUnclosed))
	assert.Equal(t, 1, idx.OpenDepthEnd)
}

func TestParenScopeIndexMismatchedBracketsStayInSync(t *testing.T) {
	t.Parallel()

	sql := "SELECT [(a]) b"
	nt := tokscan.NonTrivia(syntax.Scan(sql))
	idx := tokscan.BuildParenScopeIndex(sql, nt)

	// Tokens: SELECT(0) [(1) ((2) a(3) ](4) )(5) b(6)
	require.Len(t, nt, 7)

	// ']' at 4 matches '[' at 1 and closes the discarded '(' scope at 2.
	closeBrk, ok := idx.CloseIdx(1)
	require.True(t, ok)
	assert.Equal(t, 4, closeBrk)

	// Inner '(' scope at 2 was closed at ']' (End == nt[4].End) without CloseIdx.
	innerScope := idx.ScopeOf(3)
	assert.Equal(t, 1, innerScope.Depth)
	assert.Equal(t, int(nt[4].End), innerScope.End)
	assert.Equal(t, -1, innerScope.CloseIdx)

	// After ']' and unmatched ')', scopeStack is back at root (scope 0, depth 0).
	assert.Equal(t, 0, idx.TokScopeID[4])
	assert.Equal(t, 0, idx.TokScopeID[5])
	assert.Equal(t, 0, idx.TokScopeID[6])
	assert.Equal(t, 0, idx.DepthAt(6))
	assert.Equal(t, 0, idx.OpenDepthEnd)
}

func TestReadDottedPathsAndTablePath(t *testing.T) {
	t.Parallel()

	sql := "SELECT `p.d`.tbl.col, fn_ns.sub_fn(1) FROM acme-analytics-419203.raw.events"
	toks := syntax.Scan(sql)
	nt := tokscan.NonTrivia(toks)

	cur := tokscan.NewCursor(sql, nt)
	cur.SetPos(1)
	dp, ok := tokscan.ReadDottedPath(&cur, nil)
	require.True(t, ok)
	assert.Equal(t, []string{"p", "d", "tbl", "col"}, dp.Parts)
	assert.True(t, dp.FirstQuoted)
	assert.False(t, dp.TrailingDot)

	// Backward path before '('.
	openParen := -1
	for i, tk := range toks {
		if tk.Kind == syntax.TokenPunct && tk.Text(sql) == "(" {
			openParen = i
			break
		}
	}
	require.Positive(t, openParen)
	callee, _ := tokscan.ReadDottedPathBackward(sql, toks, openParen-1)
	assert.Equal(t, []string{"fn_ns", "sub_fn"}, callee)

	// Dotted path around offset.
	around, ok := tokscan.ReadDottedPathAround(sql, toks, strings.Index(sql, "sub_fn")+2)
	require.True(t, ok)
	assert.Equal(t, []string{"fn_ns", "sub_fn"}, around.Parts)

	// Hyphenated project table path.
	fromIdx := -1
	for i, tk := range nt {
		if strings.EqualFold(tk.Text(sql), "FROM") {
			fromIdx = i
			break
		}
	}
	require.Positive(t, fromIdx)
	tblParts, nextIdx, quoted := tokscan.ReadTablePath(sql, nt, fromIdx+1, nil)
	assert.Equal(t, []string{"acme-analytics-419203", "raw", "events"}, tblParts)
	assert.Equal(t, len(nt), nextIdx)
	assert.False(t, quoted)
}

func TestScanCTEsAndFromItems(t *testing.T) {
	t.Parallel()

	sql := "WITH RECURSIVE c1(x) AS (SELECT 1), c2 AS (SELECT 2) SELECT * FROM p.d.orders o JOIN (SELECT 1) sub ON TRUE, UNNEST([1]) u, `p.d.users` AS usr WHERE o.id = 1"
	nt := tokscan.NonTrivia(syntax.Scan(sql))
	idx := tokscan.BuildParenScopeIndex(sql, nt)

	ctes := tokscan.ScanCTEs(sql, nt, &idx, nil)
	require.Len(t, ctes, 2)
	assert.Equal(t, "c1", ctes[0].Name)
	assert.True(t, ctes[0].Recursive)
	assert.Greater(t, ctes[0].BodyCloseIdx, ctes[0].BodyOpenIdx)
	assert.Equal(t, "c2", ctes[1].Name)

	fromIdx, whereIdx := -1, -1
	for i, tk := range nt {
		if idx.DepthAt(i) != 0 {
			continue
		}
		switch strings.ToUpper(tk.Text(sql)) {
		case "FROM":
			fromIdx = i
		case "WHERE":
			whereIdx = i
		}
	}
	require.Positive(t, fromIdx)
	require.Greater(t, whereIdx, fromIdx)

	isKW := func(w string) bool {
		switch strings.ToUpper(w) {
		case "JOIN", "ON", "WHERE", "AS", "FROM", "SELECT":
			return true
		default:
			return false
		}
	}

	items, ok := tokscan.ScanFromItems(sql, nt, &idx, fromIdx+1, whereIdx, isKW, isKW)
	require.True(t, ok)
	require.Len(t, items, 2)
	assert.Equal(t, []string{"p", "d", "orders"}, items[0].Parts)
	assert.Equal(t, "o", items[0].Alias)
	assert.False(t, items[0].Explicit)
	assert.Equal(t, []string{"p", "d", "users"}, items[1].Parts)
	assert.Equal(t, "usr", items[1].Alias)
	assert.True(t, items[1].Explicit)

	foundParts := tokscan.FindTablePartsForAlias(sql, nt, "usr", isKW)
	assert.Equal(t, []string{"p", "d", "users"}, foundParts)
}

func TestParenScopeBufAndScanFromItemsIntoZeroAlloc(t *testing.T) {
	sql := "SELECT o.id FROM p.d.orders o JOIN p.d.users AS usr ON o.uid = usr.id"
	nt := tokscan.NonTrivia(syntax.Scan(sql))

	fromIdx, joinOnIdx := -1, len(nt)
	for i, tk := range nt {
		if strings.EqualFold(tk.Text(sql), "FROM") {
			fromIdx = i
			break
		}
	}
	require.Positive(t, fromIdx)

	isStop := func(w string) bool {
		return strings.EqualFold(w, "JOIN") || strings.EqualFold(w, "ON") || strings.EqualFold(w, "AS")
	}

	allocs := testing.AllocsPerRun(50, func() {
		var scopeBuf tokscan.ParenScopeBuf
		idx := scopeBuf.Build(sql, nt)

		var itemBuf [4]tokscan.FromItemSpan
		var partBuf [8]string
		items, parts, ok := tokscan.ScanFromItemsFlat(itemBuf[:0], partBuf[:0], sql, nt, &idx, fromIdx+1, joinOnIdx, isStop, isStop)
		if !ok || len(items) != 2 || len(parts) != 6 {
			t.Fatalf("unexpected items: ok=%v len=%d parts=%d", ok, len(items), len(parts))
		}
	})
	assert.Zero(t, allocs)

	// Verify overflow (> 64 non-trivia tokens) falls back cleanly and matches BuildParenScopeIndex.
	var longSQL strings.Builder
	longSQL.WriteString("SELECT ")
	for i := range 40 {
		if i > 0 {
			longSQL.WriteString(", ")
		}
		longSQL.WriteString("(a + b)")
	}
	longStr := longSQL.String()
	longNT := tokscan.NonTrivia(syntax.Scan(longStr))
	require.Greater(t, len(longNT), 64)

	var buf tokscan.ParenScopeBuf
	got := buf.Build(longStr, longNT)
	want := tokscan.BuildParenScopeIndex(longStr, longNT)
	assert.Equal(t, want, got)
}
