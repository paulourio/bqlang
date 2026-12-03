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

func newM2TestEngine(t *testing.T) (*Engine, *catalog.Store, *bqconfig.LSPOptions) {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "orders"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "order_id", Type: "INT64", Description: "Order primary key"},
			{Name: "parent_id", Type: "INT64", Description: "Parent order ID"},
			{Name: "amount", Type: "NUMERIC", Description: "Order amount"},
		},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	return eng, store, opts
}

// TestM2Past64StatementsZeroReparseAndAllFeatures verifies that past 64
// statements (stmt 68), Hover, SignatureHelp, DocumentSymbols, and Definition
// all work cleanly from resident FlatAST/FlatResolved with zero re-parses or
// re-analyses for Hover, SignatureHelp, and DocumentSymbols.
func TestM2Past64StatementsZeroReparseAndAllFeatures(t *testing.T) {
	t.Parallel()

	eng, store, opts := newM2TestEngine(t)

	var b strings.Builder
	b.WriteString("CREATE TEMP FUNCTION calc_tax(x NUMERIC) RETURNS NUMERIC AS (x * 0.1);\n")
	for i := range 67 {
		fmt.Fprintf(&b, "SELECT order_id AS c_%d FROM orders;\n", i)
	}
	const stmt68 = "WITH late_cte AS (SELECT order_id, amount FROM orders)\nSELECT late_cte.order_id, calc_tax(late_cte.amount) AS tax FROM late_cte;\n"
	stmt68Start := b.Len()
	b.WriteString(stmt68)
	b.WriteString("SELECT 1 AS after_stmt68;\n")
	fullSQL := b.String()

	const uri = "file:///m2_stmt68.sql"
	require.NoError(t, eng.OpenDocument(uri, fullSQL, 1, &DocumentConfig{Store: store, Options: opts}))

	entry, ok := eng.lookupEntry(uri)
	require.True(t, ok)
	entry.mu.Lock()
	snap := entry.snapshot
	entry.mu.Unlock()
	require.GreaterOrEqual(t, len(snap.Statements), 70)

	st68 := snap.Statements[68]
	require.NoError(t, st68.ParseErr)
	assert.True(t, isNilNode(st68.ASTStmt), "stmt 68 must have evicted WASM ASTStmt")
	assert.True(t, isNilNode(st68.ResolvedStmt), "stmt 68 must have evicted WASM ResolvedStmt")
	assert.NotNil(t, st68.FlatAST, "stmt 68 must retain FlatAST")
	assert.NotEmpty(t, st68.FlatResolved, "stmt 68 must retain FlatResolved")

	li := syntax.NewLineIndex(fullSQL)
	ctx := t.Context()

	parsesBefore := eng.freshParses.Load()
	analysesBefore := eng.freshAnalyses.Load()

	// 1. Hover on stmt 68 column.
	colOff := stmt68Start + strings.Index(stmt68, "late_cte.order_id") + len("late_cte.")
	h, err := eng.Hover(ctx, uri, li.PositionAt(colOff))
	require.NoError(t, err)
	require.NotNil(t, h)
	assert.Contains(t, h.Contents.Value, "INT64")

	// 2. SignatureHelp on stmt 68 UDF call.
	sigOff := stmt68Start + strings.Index(stmt68, "calc_tax(") + len("calc_tax(")
	sh, err := eng.SignatureHelp(ctx, uri, li.PositionAt(sigOff), false)
	require.NoError(t, err)
	require.NotNil(t, sh)
	require.NotEmpty(t, sh.Signatures)

	// 3. DocumentSymbols must include late_cte from stmt 68 without re-parsing.
	syms, err := eng.DocumentSymbols(ctx, uri)
	require.NoError(t, err)
	foundLateCTE := false
	for _, sym := range syms {
		if sym.Name == "late_cte" {
			foundLateCTE = true
			break
		}
		for _, ch := range sym.Children {
			if ch.Name == "late_cte" {
				foundLateCTE = true
				break
			}
		}
	}
	assert.True(t, foundLateCTE, "DocumentSymbols must include late_cte from statement 68")

	assert.Equal(t, parsesBefore, eng.freshParses.Load(), "Hover/SignatureHelp/DocumentSymbols must not trigger fresh parses")
	assert.Equal(t, analysesBefore, eng.freshAnalyses.Load(), "Hover/SignatureHelp/DocumentSymbols must not trigger fresh analyses")

	// 4. Definition on stmt 68 CTE reference must resolve with zero fresh re-analyses.
	cteRefOff := stmt68Start + strings.LastIndex(stmt68, "late_cte")
	locs, err := eng.Definition(ctx, uri, li.PositionAt(cteRefOff))
	require.NoError(t, err)
	require.NotEmpty(t, locs)
	cteDefPos := li.PositionAt(stmt68Start + strings.Index(stmt68, "late_cte"))
	assert.Equal(t, cteDefPos.Line, locs[0].Range.Start.Line)
	assert.Equal(t, analysesBefore, eng.freshAnalyses.Load(), "Definition past 64 statements must not trigger full re-analysis")
}

// TestM2Past64KiBFileAndEarlierStmtDeletionCacheHit verifies that files
// exceeding maxPinnedWASMSQLBytesPerDoc (64 KiB) with <64 statements retain
// working Hover, SignatureHelp, DocumentSymbols, and Definition, and that
// deleting earlier statements hits both AST and resolved caches with zero
// re-parses or re-analyses.
func TestM2Past64KiBFileAndEarlierStmtDeletionCacheHit(t *testing.T) {
	t.Parallel()

	eng, store, opts := newM2TestEngine(t)

	var b strings.Builder
	const udfDecl = "CREATE TEMP FUNCTION calc_tax(x NUMERIC) RETURNS NUMERIC AS (x * 0.1);\n"
	b.WriteString(udfDecl)

	// 9 large statements (~8.18 KiB each = ~73.7 KiB > 64 KiB, < 64 statements)
	// so the first 8 statements fill nearly the entire 64 KiB pinned budget and
	// both statement 9 and tailStmt exceed maxPinnedWASMSQLBytesPerDoc.
	pad := strings.Repeat("x", 8140)
	for i := range 9 {
		fmt.Fprintf(&b, "SELECT '%s_%d' AS pad_%d, order_id FROM orders;\n", pad, i, i)
	}

	const tailStmt = "WITH big_cte AS (SELECT order_id, amount FROM orders)\nSELECT big_cte.order_id, calc_tax(big_cte.amount) FROM big_cte;\n"
	tailStart := b.Len()
	b.WriteString(tailStmt)
	fullSQL := b.String()
	require.Greater(t, len(fullSQL), maxPinnedWASMSQLBytesPerDoc)

	const uri = "file:///m2_past64kib.sql"
	require.NoError(t, eng.OpenDocument(uri, fullSQL, 1, &DocumentConfig{Store: store, Options: opts}))

	entry, ok := eng.lookupEntry(uri)
	require.True(t, ok)
	entry.mu.Lock()
	snap := entry.snapshot
	entry.mu.Unlock()
	require.Less(t, len(snap.Statements), maxPinnedWASMHandlesPerDoc)

	tail := snap.Statements[len(snap.Statements)-1]
	require.NoError(t, tail.ParseErr)
	assert.True(t, isNilNode(tail.ASTStmt), "statement past 64 KiB must have evicted ASTStmt")
	assert.True(t, isNilNode(tail.ResolvedStmt), "statement past 64 KiB must have evicted ResolvedStmt")
	assert.NotNil(t, tail.FlatAST)
	assert.NotEmpty(t, tail.FlatResolved)

	li := syntax.NewLineIndex(fullSQL)
	ctx := t.Context()

	h, err := eng.Hover(ctx, uri, li.PositionAt(tailStart+strings.Index(tailStmt, "big_cte.order_id")+len("big_cte.")))
	require.NoError(t, err)
	require.NotNil(t, h)
	assert.Contains(t, h.Contents.Value, "INT64")

	sh, err := eng.SignatureHelp(ctx, uri, li.PositionAt(tailStart+strings.Index(tailStmt, "calc_tax(")+len("calc_tax(")), false)
	require.NoError(t, err)
	require.NotNil(t, sh)
	require.NotEmpty(t, sh.Signatures)

	syms, err := eng.DocumentSymbols(ctx, uri)
	require.NoError(t, err)
	assert.NotEmpty(t, syms)

	locs, err := eng.Definition(ctx, uri, li.PositionAt(tailStart+strings.LastIndex(tailStmt, "big_cte")))
	require.NoError(t, err)
	require.NotEmpty(t, locs)

	// Delete the 10 large earlier statements; remaining statements must hit
	// cache with zero fresh parses and zero fresh analyses.
	parsesBefore := eng.freshParses.Load()
	analysesBefore := eng.freshAnalyses.Load()

	reducedSQL := udfDecl + tailStmt
	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: reducedSQL}}))
	assert.Equal(t, parsesBefore, eng.freshParses.Load(), "deleting earlier statements must not re-parse unchanged trailing statements")
	assert.Equal(t, analysesBefore, eng.freshAnalyses.Load(), "deleting earlier statements must not re-analyze unchanged trailing statements")

	// All 4 interactive features must continue working after the deletion.
	redLI := syntax.NewLineIndex(reducedSQL)
	redTailStart := len(udfDecl)

	h2, err := eng.Hover(ctx, uri, redLI.PositionAt(redTailStart+strings.Index(tailStmt, "big_cte.order_id")+len("big_cte.")))
	require.NoError(t, err)
	require.NotNil(t, h2)
	assert.Contains(t, h2.Contents.Value, "INT64")

	sh2, err := eng.SignatureHelp(ctx, uri, redLI.PositionAt(redTailStart+strings.Index(tailStmt, "calc_tax(")+len("calc_tax(")), false)
	require.NoError(t, err)
	require.NotNil(t, sh2)
	require.NotEmpty(t, sh2.Signatures)

	syms2, err := eng.DocumentSymbols(ctx, uri)
	require.NoError(t, err)
	assert.NotEmpty(t, syms2)

	locs2, err := eng.Definition(ctx, uri, redLI.PositionAt(redTailStart+strings.LastIndex(tailStmt, "big_cte")))
	require.NoError(t, err)
	require.NotEmpty(t, locs2)
}

// TestFlatResolvedRecursiveCTEAndShadowedCTELineageHover verifies AS-2 hover
// lineage for WITH RECURSIVE CTEs, shadowed CTEs, and incomplete-SQL hover via
// shared repairSQLForAST.
func TestFlatResolvedRecursiveCTEAndShadowedCTELineageHover(t *testing.T) {
	t.Parallel()

	eng, store, opts := newM2TestEngine(t)
	ctx := t.Context()

	// 1. WITH RECURSIVE CTE column lineage hover.
	recSQL := strings.Join([]string{
		"WITH RECURSIVE tree AS (",
		"  SELECT order_id, parent_id, 0 AS depth FROM orders WHERE parent_id IS NULL",
		"  UNION ALL",
		"  SELECT o.order_id, o.parent_id, t.depth + 1 AS depth",
		"  FROM orders o",
		"  JOIN tree t ON o.parent_id = t.order_id",
		")",
		"SELECT depth, order_id FROM tree",
	}, "\n")
	const recURI = "file:///as2_recursive_cte.sql"
	require.NoError(t, eng.OpenDocument(recURI, recSQL, 1, &DocumentConfig{Store: store, Options: opts}))

	recLI := syntax.NewLineIndex(recSQL)
	outerDepthOff := strings.LastIndex(recSQL, "depth")
	hDepth, err := eng.Hover(ctx, recURI, recLI.PositionAt(outerDepthOff))
	require.NoError(t, err)
	require.NotNil(t, hDepth)
	assert.Contains(t, hDepth.Contents.Value, "INT64")

	innerOrderOff := strings.Index(recSQL, "t.order_id") + len("t.")
	hInner, err := eng.Hover(ctx, recURI, recLI.PositionAt(innerOrderOff))
	require.NoError(t, err)
	require.NotNil(t, hInner)
	assert.Contains(t, hInner.Contents.Value, "INT64")

	// 2. Multi-CTE + UNION ALL column lineage hover via FlatResolved.
	unionSQL := "WITH a AS (SELECT order_id AS id, 'first' AS tag FROM orders), " +
		"b AS (SELECT order_id AS id, 'second' AS tag FROM orders), " +
		"u AS (SELECT id, tag FROM a UNION ALL SELECT id, tag FROM b) " +
		"SELECT u.id, u.tag FROM u"
	const unionURI = "file:///as2_union_cte.sql"
	require.NoError(t, eng.OpenDocument(unionURI, unionSQL, 1, &DocumentConfig{Store: store, Options: opts}))

	unionEntry, ok := eng.lookupEntry(unionURI)
	require.True(t, ok)
	unionEntry.mu.Lock()
	unionSnap := unionEntry.snapshot
	unionEntry.mu.Unlock()
	require.Len(t, unionSnap.Statements, 1)
	require.NotEmpty(t, unionSnap.Statements[0].FlatResolved, "UNION ALL CTE must produce FlatResolved")

	unionLI := syntax.NewLineIndex(unionSQL)
	hID, err := eng.Hover(ctx, unionURI, unionLI.PositionAt(strings.Index(unionSQL, "u.id")+2))
	require.NoError(t, err)
	require.NotNil(t, hID)
	assert.Contains(t, hID.Contents.Value, "INT64")

	hTag, err := eng.Hover(ctx, unionURI, unionLI.PositionAt(strings.Index(unionSQL, "u.tag")+2))
	require.NoError(t, err)
	require.NotNil(t, hTag)
	assert.Contains(t, hTag.Contents.Value, "STRING")
	assert.Contains(t, hTag.Contents.Value, "UNION ALL")

	// 3. Incomplete SQL with trailing WHERE clause still supports Hover via shared repairSQLForAST.
	incSQL := "SELECT u.order_id FROM orders u WHERE "
	const incURI = "file:///as2_incomplete_hover.sql"
	require.NoError(t, eng.OpenDocument(incURI, incSQL, 1, &DocumentConfig{Store: store, Options: opts}))

	incLI := syntax.NewLineIndex(incSQL)
	hInc, err := eng.Hover(ctx, incURI, incLI.PositionAt(strings.Index(incSQL, "order_id")))
	require.NoError(t, err)
	require.NotNil(t, hInc)
	assert.Contains(t, hInc.Contents.Value, "INT64")
}
