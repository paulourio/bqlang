package analysis

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
	_ "github.com/paulourio/bqlang/linter/rules"
)

// TestSnapshotFixAllPassesStoreAndResolveMode checks C5-analysis:
// Snapshot.FixAll forwards snap.Store and ResolveModeTrue to linter.FixPrepared
// so resolution-required rules (such as RF03 qualification) and I4 semantic
// rollback run with full catalog resolution.
func TestSnapshotFixAllPassesStoreAndResolveMode(t *testing.T) {
	t.Parallel()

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
			{Name: "order_id", Type: "INT64"},
			{Name: "amount", Type: "FLOAT64"},
		},
	})
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "customers"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "customer_id", Type: "INT64"},
			{Name: "name", Type: "STRING"},
		},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	loadedCfg := &bqconfig.LoadedConfig{
		LSP: opts,
		Lint: &bqconfig.LintOptions{
			Select:  []string{"RF03"},
			Fixable: []string{"ALL"},
		},
	}

	const uri = "file:///c5_fixall.sql"
	// RF03 (resolution-required) qualifies unambiguous columns in multi-table joins.
	const src = "SELECT order_id, name FROM orders JOIN customers ON orders.order_id = customers.customer_id\n"
	require.NoError(t, eng.OpenDocument(uri, src, 1, &DocumentConfig{
		Store:        store,
		Options:      opts,
		LoadedConfig: loadedCfg,
	}))

	res, err := eng.FixAll(t.Context(), uri)
	require.NoError(t, err)
	assert.True(t, res.Changed, "Snapshot.FixAll must forward Store and ResolveModeTrue so resolution-required RF03 runs")
	assert.Contains(t, res.Fixed, "orders.order_id")
	assert.Contains(t, res.Fixed, "customers.name")
}

// TestPreparedInputForForwardsStoreAndResolveModeForBQL001 checks C5 end-to-end
// across internal/analysis and linter: Diagnostics -> CheckPrepared must flag
// an unused `-- noqa: BQP001` directive when a catalog store is attached.
func TestPreparedInputForForwardsStoreAndResolveModeForBQL001(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "p", Dataset: "d", Table: "t"},
		Type:   catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{{Name: "id", Type: "INT64"}},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	loadedCfg := &bqconfig.LoadedConfig{
		LSP: opts,
		Lint: &bqconfig.LintOptions{
			Select:  []string{"BQP001", "BQL001"},
			Resolve: bqconfig.ResolveModeTrue,
		},
	}

	const uri = "file:///c5_bql001.sql"
	const src = "SELECT id FROM `p.d.t` -- noqa: BQP001\n"
	require.NoError(t, eng.OpenDocument(uri, src, 1, &DocumentConfig{
		Store:        store,
		Options:      opts,
		LoadedConfig: loadedCfg,
	}))

	diags, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)

	var codes []string
	for _, d := range diags {
		codes = append(codes, d.Code)
	}
	assert.Contains(t, codes, "BQL001", "CheckPrepared via preparedInputFor must verify ResolutionRequired noqa targets")
}

// TestCachePassReleaseReportsSQLBytes checks C7/M1-analysis:
// releaseWASMIfPresent and capPinnedWASMHandles report actual SQL byte lengths
// rather than hardcoded 512.
func TestCachePassReleaseReportsSQLBytes(t *testing.T) {
	t.Parallel()

	sqlA := strings.Repeat("a", 1800)
	sqlB := strings.Repeat("b", 2400)

	eng, err := NewEngine(nil, nil)
	require.NoError(t, err)

	var (
		cA *cachedAST
		cB *cachedAST
	)
	wasm.WithLock(func() {
		outA, stmtA, errA := eng.parseSingleStatementWASM("SELECT '" + sqlA + "'")
		require.NoError(t, errA)
		cA = &cachedAST{sql: "SELECT '" + sqlA + "'", parserOut: outA, astStmt: stmtA}

		outB, stmtB, errB := eng.parseSingleStatementWASM("SELECT '" + sqlB + "'")
		require.NoError(t, errB)
		cB = &cachedAST{sql: "SELECT '" + sqlB + "'", parserOut: outB, astStmt: stmtB}
	})

	wantA := len(cA.sql)
	assert.Greater(t, wantA, 1800)
	assert.Equal(t, wantA, releaseWASMIfPresent(cA))
	assert.False(t, cA.hasWASM())
	assert.Equal(t, 0, releaseWASMIfPresent(cA))

	wantB := len(cB.sql)
	cache := map[int]*cachedAST{1: cB}
	released := capPinnedWASMHandles(cache, []int{1}, 0)
	assert.Equal(t, wantB, released)
	assert.False(t, cB.hasWASM())

	// Also verify cachedResolved reports its stored sqlBytes.
	res := &cachedResolved{
		sqlBytes: 3333,
		catalog:  &catalog.Catalog{},
	}
	assert.Equal(t, 3333, releaseWASMIfPresent(res))
	assert.False(t, res.hasWASM())
}

// TestHoverSignatureHelpDefinitionPast64StatementsAndShrinkRecovery checks M2:
// statements past maxPinnedWASMHandlesPerDoc (64) retain working Hover,
// SignatureHelp, and Definition via ephemeral WASM re-parse/analyze, and
// shrinking the document below the cap restores pinned WASM handles on cache hits.
func TestHoverSignatureHelpDefinitionPast64StatementsAndShrinkRecovery(t *testing.T) {
	t.Parallel()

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
		},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	var b strings.Builder
	b.WriteString("CREATE TEMP FUNCTION my_double(x INT64) RETURNS INT64 AS (x * 2);\n")
	for i := range 66 {
		fmt.Fprintf(&b, "SELECT order_id AS c_%d FROM orders;\n", i)
	}
	const tailStmt = "WITH target_cte AS (SELECT order_id FROM orders)\nSELECT target_cte.order_id, my_double(target_cte.order_id) FROM target_cte;\n"
	tailStart := b.Len()
	b.WriteString(tailStmt)
	fullSQL := b.String()

	const uri = "file:///m2_past64.sql"
	require.NoError(t, eng.OpenDocument(uri, fullSQL, 1, &DocumentConfig{Store: store, Options: opts}))

	entry, ok := eng.lookupEntry(uri)
	require.True(t, ok)
	entry.mu.Lock()
	snap := entry.snapshot
	entry.mu.Unlock()
	require.Greater(t, len(snap.Statements), maxPinnedWASMHandlesPerDoc)

	lastIdx := len(snap.Statements) - 1
	lastStmt := snap.Statements[lastIdx]
	require.NoError(t, lastStmt.ParseErr)
	assert.True(t, isNilNode(lastStmt.ASTStmt), "statement past 64 must have evicted ASTStmt")
	assert.True(t, isNilNode(lastStmt.ResolvedStmt), "statement past 64 must have evicted ResolvedStmt")

	li := syntax.NewLineIndex(fullSQL)
	ctx := t.Context()

	// 1. Hover on column in statement >64 must succeed.
	colOff := tailStart + strings.Index(tailStmt, "target_cte.order_id") + len("target_cte.")
	h, err := eng.Hover(ctx, uri, li.PositionAt(colOff))
	require.NoError(t, err)
	require.NotNil(t, h, "Hover past 64 statements must not return nil")
	assert.Contains(t, h.Contents.Value, "INT64")

	// 2. Definition on CTE reference in statement >64 must resolve to the CTE definition.
	cteRefOff := tailStart + strings.LastIndex(tailStmt, "target_cte")
	locs, err := eng.Definition(ctx, uri, li.PositionAt(cteRefOff))
	require.NoError(t, err)
	require.NotEmpty(t, locs, "Definition past 64 statements must resolve CTE reference")
	cteDefPos := li.PositionAt(tailStart + strings.Index(tailStmt, "target_cte"))
	assert.Equal(t, cteDefPos.Line, locs[0].Range.Start.Line)

	// 3. SignatureHelp on script UDF call in statement >64 must succeed.
	sigOff := tailStart + strings.Index(tailStmt, "my_double(") + len("my_double(")
	sh, err := eng.SignatureHelp(ctx, uri, li.PositionAt(sigOff), false)
	require.NoError(t, err)
	require.NotNil(t, sh, "SignatureHelp past 64 statements must not return nil")
	require.NotEmpty(t, sh.Signatures)

	// 4. Shrinking the document to just the UDF + tail statement must reuse
	// cached FlatAST/FlatResolved with zero reparses/reanalyses and keep all
	// interactive features working.
	prevParses := eng.freshParses.Load()
	prevAnalyses := eng.freshAnalyses.Load()
	shrunkSQL := "CREATE TEMP FUNCTION my_double(x INT64) RETURNS INT64 AS (x * 2);\n" + tailStmt
	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: shrunkSQL}}))
	assert.Equal(t, prevParses, eng.freshParses.Load(), "shrinking must hit AST cache without re-parsing")
	assert.Equal(t, prevAnalyses, eng.freshAnalyses.Load(), "shrinking must hit resolved cache without re-analyzing")

	entry.mu.Lock()
	shrunkSnap := entry.snapshot
	entry.mu.Unlock()
	require.Len(t, shrunkSnap.Statements, 2)
	assert.NotNil(t, shrunkSnap.Statements[1].FlatAST, "FlatAST must remain resident on cache hit")
	assert.NotEmpty(t, shrunkSnap.Statements[1].FlatResolved, "FlatResolved must remain resident on cache hit")

	shrunkLI := syntax.NewLineIndex(shrunkSQL)
	shrunkTailStart := strings.Index(shrunkSQL, tailStmt)
	h2, err := eng.Hover(ctx, uri, shrunkLI.PositionAt(shrunkTailStart+strings.Index(tailStmt, "target_cte.order_id")+len("target_cte.")))
	require.NoError(t, err)
	require.NotNil(t, h2)
	assert.Contains(t, h2.Contents.Value, "INT64")

	locs2, err := eng.Definition(ctx, uri, shrunkLI.PositionAt(shrunkTailStart+strings.LastIndex(tailStmt, "target_cte")))
	require.NoError(t, err)
	require.NotEmpty(t, locs2)

	sh2, err := eng.SignatureHelp(ctx, uri, shrunkLI.PositionAt(shrunkTailStart+strings.Index(tailStmt, "my_double(")+len("my_double(")), false)
	require.NoError(t, err)
	require.NotNil(t, sh2)
	require.NotEmpty(t, sh2.Signatures)
}

// TestLKGSnapStripsWASMHandlesCapsEditsAndClearsOnConfigUpdate checks M2 lkgSnap bounds.
func TestLKGSnapStripsWASMHandlesCapsEditsAndClearsOnConfigUpdate(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(nil, nil)
	require.NoError(t, err)

	const uri = "file:///m2_lkg.sql"
	require.NoError(t, eng.OpenDocument(uri, "SELECT 1 AS a;\n", 1, nil))

	entry, ok := eng.lookupEntry(uri)
	require.True(t, ok)

	// Transition to broken SQL so lkgSnap is captured.
	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: "SELECT FROM;\n"}}))

	entry.mu.Lock()
	require.NotNil(t, entry.lkgSnap)
	require.Len(t, entry.lkgSnap.Statements, 1)
	assert.True(t, isNilNode(entry.lkgSnap.Statements[0].ASTStmt), "lkgSnap must strip ASTStmt")
	assert.True(t, isNilNode(entry.lkgSnap.Statements[0].ResolvedStmt), "lkgSnap must strip ResolvedStmt")
	assert.Nil(t, entry.lkgSnap.Statements[0].ResolvedStmts, "lkgSnap must strip ResolvedStmts")
	assert.Nil(t, entry.lkgSnap.Statements[0].Catalog, "lkgSnap must strip Catalog")
	withLKGBytes := entry.estimateRetainedBytesLocked()
	savedLKG := entry.lkgSnap
	entry.lkgSnap = nil
	withoutLKGBytes := entry.estimateRetainedBytesLocked()
	entry.lkgSnap = savedLKG
	entry.mu.Unlock()
	assert.Greater(t, withLKGBytes, withoutLKGBytes, "estimateRetainedBytesLocked must account for lkgSnap")

	// Bound + control for maxLKGEdits (256):
	// We already have 1 edit in lkgEdits. Apply 255 more -> still retained at 256 (control).
	for v := 3; v <= maxLKGEdits+1; v++ {
		require.NoError(t, eng.ApplyChanges(uri, v, []syntax.TextChange{{Text: "SELECT FROM;\n"}}))
	}
	entry.mu.Lock()
	require.NotNil(t, entry.lkgSnap, "control: at maxLKGEdits (256), lkgSnap is retained")
	assert.Len(t, entry.lkgEdits, maxLKGEdits)
	entry.mu.Unlock()

	// 257th edit crosses the bound -> lkgSnap and lkgEdits are dropped.
	require.NoError(t, eng.ApplyChanges(uri, maxLKGEdits+2, []syntax.TextChange{{Text: "SELECT FROM;\n"}}))
	entry.mu.Lock()
	assert.Nil(t, entry.lkgSnap, "bound: past maxLKGEdits, lkgSnap must be dropped")
	assert.Empty(t, entry.lkgEdits)
	entry.mu.Unlock()

	// Re-establish valid -> broken lkgSnap + deltaHistory, then UpdateDocumentConfig must clear all three.
	require.NoError(t, eng.ChangeDocument(uri, maxLKGEdits+3, []syntax.TextChange{{Text: "SELECT 1 AS a;\n"}}))
	_, err = eng.SemanticTokensFull(t.Context(), uri)
	require.NoError(t, err)
	require.NoError(t, eng.ChangeDocument(uri, maxLKGEdits+4, []syntax.TextChange{{Text: "SELECT FROM;\n"}}))

	entry.mu.Lock()
	require.NotNil(t, entry.lkgSnap)
	require.NotEmpty(t, entry.deltaHistory)
	entry.mu.Unlock()

	require.NoError(t, eng.UpdateDocumentConfig(uri, &DocumentConfig{}))
	entry.mu.Lock()
	assert.Nil(t, entry.lkgSnap, "UpdateDocumentConfig must clear lkgSnap")
	assert.Empty(t, entry.lkgEdits, "UpdateDocumentConfig must clear lkgEdits")
	assert.Empty(t, entry.deltaHistory, "UpdateDocumentConfig must clear deltaHistory")
	entry.mu.Unlock()
}

// TestAlterTableOverlaySetsIsOverlayAndDoesNotMutateStore checks M8-analysis.
func TestAlterTableOverlaySetsIsOverlayAndDoesNotMutateStore(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	ref := catalog.TableRef{Project: "p", Dataset: "d", Table: "events"}
	store.PutTable(&catalog.TableMeta{
		Ref:              ref,
		Type:             catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{Type: "DAY", Field: "dt"},
		Schema: []catalog.ColumnMeta{
			{Name: "dt", Type: "DATE"},
			{Name: "id", Type: "INT64"},
		},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	const uri = "file:///m8_alter.sql"
	const sql = "ALTER TABLE events ADD COLUMN extra STRING;\nSELECT dt, id, extra FROM events;\n"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, &DocumentConfig{Store: store, Options: opts}))

	entry, ok := eng.lookupEntry(uri)
	require.True(t, ok)
	entry.mu.Lock()
	snap := entry.snapshot
	entry.mu.Unlock()

	require.NotEmpty(t, snap.TempTables)
	altered := snap.TempTables[0].Meta
	require.NotNil(t, altered)
	assert.True(t, altered.IsOverlay, "ALTER TABLE overlay copy must set IsOverlay = true")
	assert.Len(t, altered.Schema, 3)

	// Store's original TableMeta must remain unmutated and non-overlay.
	orig, found := store.GetTable(ref)
	require.True(t, found)
	assert.False(t, orig.IsOverlay)
	assert.Len(t, orig.Schema, 2)
	assert.NotSame(t, orig.TimePartitioning, altered.TimePartitioning, "base.Clone must deep-clone pointer fields")
}

// TestScriptOverlayBeforeDoesNotLeakFutureAlterTable checks that scriptOverlayBefore
// filters TempTables by owning statement span so a later ALTER TABLE (whose
// TempTableInfo.OrigSpan is {0, 0}) does not leak onto an earlier statement
// during async hover reanalysis.
func TestScriptOverlayBeforeDoesNotLeakFutureAlterTable(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	ref := catalog.TableRef{Project: "p", Dataset: "d", Table: "events"}
	store.PutTable(&catalog.TableMeta{
		Ref:  ref,
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "dt", Type: "DATE"},
			{Name: "id", Type: "INT64"},
		},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	const uri = "file:///alter_overlay_order.sql"
	const sql = "CREATE TEMP TABLE tmp AS SELECT 1 AS k;\n" +
		"SELECT * FROM events;\n" +
		"ALTER TABLE events ADD COLUMN extra STRING;\n" +
		"SELECT dt, id, extra FROM events;\n"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, &DocumentConfig{Store: store, Options: opts}))

	entry, ok := eng.lookupEntry(uri)
	require.True(t, ok)
	entry.mu.Lock()
	snap := entry.snapshot
	entry.mu.Unlock()

	require.Len(t, snap.Statements, 4)

	// Before statement 1 (SELECT * FROM events), only statement 0's temp table
	// is visible; statement 2's future ALTER TABLE must not be included.
	_, beforeSelect, _ := scriptOverlayBefore(snap, snap.Statements[1].OrigSpan.Start)
	require.Len(t, beforeSelect, 1, "only CREATE TEMP TABLE tmp should precede statement 1")
	assert.Equal(t, "tmp", beforeSelect[0].Ref.Table)

	// Before statement 3 (after ALTER TABLE), both tmp and the altered events
	// overlay are visible.
	_, afterAlter, _ := scriptOverlayBefore(snap, snap.Statements[3].OrigSpan.Start)
	require.Len(t, afterAlter, 2)
	assert.Equal(t, "tmp", afterAlter[0].Ref.Table)
	assert.Equal(t, "events", afterAlter[1].Ref.Table)
	require.NotNil(t, afterAlter[1].Meta)
	assert.Len(t, afterAlter[1].Meta.Schema, 3)

	// End-to-end async hover retry path: reanalyzing statement 1 via
	// withReanalyzedStatementWASM must resolve SELECT * against the original
	// 2-column schema (no future extra column).
	var outputCols []string
	wasm.WithLock(func() {
		eng.withReanalyzedStatementWASM(snap, snap.Statements[1], func(reanalyzed *AnalyzedStatement) {
			require.NoError(t, reanalyzed.AnalyzeErr)
			require.Len(t, reanalyzed.FlatResolved, 1)
			for _, c := range reanalyzed.FlatResolved[0].OutputColumns {
				outputCols = append(outputCols, c.Name)
			}
		})
	})
	assert.Equal(t, []string{"dt", "id"}, outputCols)
}

// TestFormatExprSnippetValidUTF8OnMultiByteBoundary checks M14 mid-rune slice fix.
func TestFormatExprSnippetValidUTF8OnMultiByteBoundary(t *testing.T) {
	t.Parallel()

	// Place 3-byte runes ("日") so byte maxExprSnippetChars falls mid-rune.
	expr := "'" + strings.Repeat("a", maxExprSnippetChars-2) + "日本語テスト'"
	out := formatExprSnippet(expr, 0, len(expr))
	assert.True(t, utf8.ValidString(out), "formatExprSnippet must never slice mid-UTF-8 rune: %q", out)
	assert.True(t, strings.HasSuffix(out, " ..."))
	assert.LessOrEqual(t, len(out)-len(" ..."), maxExprSnippetChars)
}

// TestShadowedCTELineageAndUnionCycleGuard checks M14 shadowed CTE lineage fix.
func TestShadowedCTELineageAndUnionCycleGuard(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(nil, nil)
	require.NoError(t, err)

	ctx := t.Context()

	// 1. Parser-AST hover on outer vs inner shadowed CTE definitions.
	const shadowedSQL = "WITH c AS (SELECT 1 AS outer_col),\n" +
		"b AS (\n" +
		"  WITH c AS (SELECT 'hi' AS inner_col)\n" +
		"  SELECT inner_col FROM c\n" +
		")\n" +
		"SELECT c.outer_col, b.inner_col FROM c, b\n"
	const uri1 = "file:///shadowed_cte.sql"
	require.NoError(t, eng.OpenDocument(uri1, shadowedSQL, 1, nil))
	li1 := syntax.NewLineIndex(shadowedSQL)

	outerDefOff := strings.Index(shadowedSQL, "WITH c") + len("WITH ")
	hOuter, err := eng.Hover(ctx, uri1, li1.PositionAt(outerDefOff))
	require.NoError(t, err)
	require.NotNil(t, hOuter)
	assert.Contains(t, hOuter.Contents.Value, "outer_col")
	assert.NotContains(t, hOuter.Contents.Value, "inner_col")

	innerDefOff := strings.LastIndex(shadowedSQL, "WITH c") + len("WITH ")
	hInner, err := eng.Hover(ctx, uri1, li1.PositionAt(innerDefOff))
	require.NoError(t, err)
	require.NotNil(t, hInner)
	assert.Contains(t, hInner.Contents.Value, "inner_col")
	assert.NotContains(t, hInner.Contents.Value, "outer_col")

	// 2. Resolved-AST buildResolvedLineage lexical scoping on shadowed CTEs:
	// analyze with LanguageFeatureFeatureWithOnSubquery enabled so GoogleSQL
	// builds nested ResolvedWithScan nodes and verify outer CTE references link
	// to outer CTE columns (not overwritten by the inner shadowed CTE).
	wasm.WithLock(func() {
		lo, loErr := googlesql.NewLanguageOptions()
		require.NoError(t, loErr)
		require.NoError(t, lo.EnableMaximumLanguageFeatures())
		require.NoError(t, lo.EnableLanguageFeature(googlesql.LanguageFeatureFeatureWithOnSubquery))

		ao, aoErr := googlesql.NewAnalyzerOptions(lo)
		require.NoError(t, aoErr)
		require.NoError(t, ao.SetRecordParseLocations(true))

		tf, tfErr := googlesql.NewTypeFactory()
		require.NoError(t, tfErr)
		cat, catErr := googlesql.NewSimpleCatalog("test", tf)
		require.NoError(t, catErr)
		defer runtime.KeepAlive(tf)
		defer runtime.KeepAlive(cat)

		out, aErr := googlesql.AnalyzeStatement(shadowedSQL, ao, cat, tf)
		require.NoError(t, aErr)
		defer runtime.KeepAlive(out)

		rs, rsErr := out.ResolvedStatement()
		require.NoError(t, rsErr)
		require.False(t, isNilNode(rs))

		fr, frErr := sqlir.ExtractFlatResolvedLocked(shadowedSQL, nil, rs, nil)
		require.NoError(t, frErr)
		require.NotNil(t, fr)

		lin := buildFlatResolvedLineage(fr)
		outerCols := lin.lookupWithDef("c", outerDefOff+1, strings.Index(shadowedSQL, "SELECT 1"), strings.Index(shadowedSQL, "),"))
		innerCols := lin.lookupWithDef("c", innerDefOff+1, strings.Index(shadowedSQL, "SELECT 'hi'"), strings.Index(shadowedSQL, "inner_col)")+len("inner_col"))
		require.Len(t, outerCols, 1)
		require.Len(t, innerCols, 1)

		outerColInfo, okOuter := fr.ColumnByID(outerCols[0])
		innerColInfo, okInner := fr.ColumnByID(innerCols[0])
		require.True(t, okOuter)
		require.True(t, okInner)
		assert.Equal(t, "outer_col", outerColInfo.Name, "outer WITH c must keep outer_col")
		assert.Equal(t, "inner_col", innerColInfo.Name, "inner WITH c must keep inner_col")

		outerColID := outerCols[0]
		innerColID := innerCols[0]
		// Every outer ResolvedWithRefScan to c must link to outerColID, not innerColID.
		foundOuterLink := false
		for _, targets := range lin.colLinks {
			for _, tgt := range targets {
				if tgt == outerColID {
					foundOuterLink = true
				}
			}
		}
		assert.True(t, foundOuterLink, "outer FROM c must link to outer_col")
		assert.NotEqual(t, outerColID, innerColID)
	})

	// 3. collectBranchDep must guard against cycles in colLinks via seenCols.
	lin := &flatResolvedLineage{
		fr:       &sqlir.FlatResolved{},
		computed: map[int32]*sqlir.ComputedColInfo{},
		colLinks: map[int32][]int32{
			1: {2},
			2: {1},
		},
	}
	dc := &flatDepCollector{
		lineage:  lin,
		seenIdx:  map[string]int{},
		seenCols: map[int32]bool{},
	}
	dc.collectBranchDep(1)
	assert.True(t, dc.seenCols[1])
	assert.True(t, dc.seenCols[2])
}

// TestTableAndCTEHoverCapsRowsAndEscapesMarkdown checks M14 hover table cap
// (bound + control at 100 vs 105 columns) and Markdown cell escaping.
func TestTableAndCTEHoverCapsRowsAndEscapesMarkdown(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	makeCols := func(n int) []catalog.ColumnMeta {
		cols := make([]catalog.ColumnMeta, n)
		for i := range n {
			desc := ""
			if i == 0 {
				desc = "left | right\nsecond line"
			}
			cols[i] = catalog.ColumnMeta{
				Name:        fmt.Sprintf("col_%03d", i),
				Type:        "INT64",
				Description: desc,
			}
		}
		return cols
	}

	store.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "p", Dataset: "d", Table: "t100"},
		Type:   catalog.TableTypeTable,
		Schema: makeCols(maxHoverTableRows),
	})
	store.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "p", Dataset: "d", Table: "t105"},
		Type:   catalog.TableTypeTable,
		Schema: makeCols(maxHoverTableRows + 5),
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	ctx := t.Context()

	// Control: exactly 100 columns -> no truncation notice, pipe and newline escaped.
	const sql100 = "SELECT col_000 FROM t100"
	require.NoError(t, eng.OpenDocument("file:///t100.sql", sql100, 1, &DocumentConfig{Store: store, Options: opts}))
	h100, err := eng.Hover(ctx, "file:///t100.sql", syntax.NewLineIndex(sql100).PositionAt(strings.Index(sql100, "t100")))
	require.NoError(t, err)
	require.NotNil(t, h100)
	assert.Contains(t, h100.Contents.Value, "col_099")
	assert.NotContains(t, h100.Contents.Value, "more columns")
	assert.Contains(t, h100.Contents.Value, `left \| right second line`)

	// Bound: 105 columns -> capped at 100 rows + "... +5 more columns".
	const sql105 = "SELECT col_000 FROM t105"
	require.NoError(t, eng.OpenDocument("file:///t105.sql", sql105, 1, &DocumentConfig{Store: store, Options: opts}))
	h105, err := eng.Hover(ctx, "file:///t105.sql", syntax.NewLineIndex(sql105).PositionAt(strings.Index(sql105, "t105")))
	require.NoError(t, err)
	require.NotNil(t, h105)
	assert.Contains(t, h105.Contents.Value, "col_099")
	assert.NotContains(t, h105.Contents.Value, "col_100")
	assert.Contains(t, h105.Contents.Value, "+5 more columns")

	// CTE hover card bound + control (100 vs 105 columns).
	buildCTESQL := func(n int) string {
		parts := make([]string, n)
		for i := range n {
			parts[i] = fmt.Sprintf("%d AS c_%03d", i, i)
		}
		return "WITH wide_cte AS (SELECT " + strings.Join(parts, ", ") + ") SELECT c_000 FROM wide_cte"
	}

	cte100 := buildCTESQL(maxHoverTableRows)
	require.NoError(t, eng.OpenDocument("file:///cte100.sql", cte100, 1, &DocumentConfig{Store: store, Options: opts}))
	hc100, err := eng.Hover(ctx, "file:///cte100.sql", syntax.NewLineIndex(cte100).PositionAt(strings.Index(cte100, "wide_cte")))
	require.NoError(t, err)
	require.NotNil(t, hc100)
	assert.Contains(t, hc100.Contents.Value, "c_099")
	assert.NotContains(t, hc100.Contents.Value, "more columns")

	cte105 := buildCTESQL(maxHoverTableRows + 5)
	require.NoError(t, eng.OpenDocument("file:///cte105.sql", cte105, 1, &DocumentConfig{Store: store, Options: opts}))
	hc105, err := eng.Hover(ctx, "file:///cte105.sql", syntax.NewLineIndex(cte105).PositionAt(strings.Index(cte105, "wide_cte")))
	require.NoError(t, err)
	require.NotNil(t, hc105)
	assert.Contains(t, hc105.Contents.Value, "c_099")
	assert.NotContains(t, hc105.Contents.Value, "c_100")
	assert.Contains(t, hc105.Contents.Value, "+5 more columns")
}

// TestInlinePrefixMultiWordAndStatementBinarySearch checks M14 inline fixes.
func TestInlinePrefixMultiWordAndStatementBinarySearch(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(nil, nil)
	require.NoError(t, err)

	// 1. Multi-word TextEdit completion: "INNER JO" with item "INNER JOIN" must suggest "IN", not fail or duplicate "INNER ".
	sql := "SELECT 1 FROM t INNER JO"
	li := syntax.NewLineIndex(sql)
	snap := &DocumentSnapshot{Text: sql, LineIndex: li}
	off := len(sql)
	start := off - len("JO")

	item := CompletionItem{
		Label: "INNER JOIN",
		TextEdit: &TextEdit{
			Range:   li.RangeAt(strings.Index(sql, "INNER"), off),
			NewText: "INNER JOIN",
		},
	}
	cand, ok := completionPrefixCandidate(snap, item, start, off, "JO")
	require.True(t, ok)
	assert.Equal(t, "JOIN", cand)
	rest, ok := restInTypedCase(cand, "JO")
	require.True(t, ok)
	assert.Equal(t, "IN", rest)

	// Extra whitespace between leading words still matches cleanly.
	sqlSpaced := "SELECT 1 FROM t INNER   JO"
	liSpaced := syntax.NewLineIndex(sqlSpaced)
	snapSpaced := &DocumentSnapshot{Text: sqlSpaced, LineIndex: liSpaced}
	itemSpaced := CompletionItem{
		Label: "INNER JOIN",
		TextEdit: &TextEdit{
			Range:   liSpaced.RangeAt(strings.Index(sqlSpaced, "INNER"), len(sqlSpaced)),
			NewText: "INNER JOIN",
		},
	}
	candSpaced, ok := completionPrefixCandidate(snapSpaced, itemSpaced, len(sqlSpaced)-2, len(sqlSpaced), "JO")
	require.True(t, ok)
	assert.Equal(t, "JOIN", candSpaced)

	// Guard against false duplicate match (e.g. "GROUP GR" must not match "GROUP BY").
	sqlDup := "SELECT 1 FROM t GROUP GR"
	liDup := syntax.NewLineIndex(sqlDup)
	snapDup := &DocumentSnapshot{Text: sqlDup, LineIndex: liDup}
	itemDup := CompletionItem{
		Label: "GROUP BY",
		TextEdit: &TextEdit{
			Range:   liDup.RangeAt(strings.Index(sqlDup, "GROUP"), len(sqlDup)),
			NewText: "GROUP BY",
		},
	}
	_, ok = completionPrefixCandidate(snapDup, itemDup, len(sqlDup)-2, len(sqlDup), "GR")
	assert.False(t, ok)

	// 2. inlineStatementAt binary search finds tokens of the last statement in a 200-statement file.
	var sb strings.Builder
	for i := range 200 {
		fmt.Fprintf(&sb, "SELECT %d;\n", i)
	}
	sb.WriteString("SELECT CASE WHEN a = 1 ")
	bigSQL := sb.String()
	require.NoError(t, eng.OpenDocument("file:///inline_binsearch.sql", bigSQL, 1, nil))
	suggs, err := eng.InlineComplete(t.Context(), "file:///inline_binsearch.sql", syntax.NewLineIndex(bigSQL).PositionAt(len(bigSQL)))
	require.NoError(t, err)
	require.NotEmpty(t, suggs)
	assert.Equal(t, "THEN", suggs[0].Text)
}

// TestCollectResolvedCTETypesDoesNotBleedAcrossStatements checks M14 CTE bleed fix.
func TestCollectResolvedCTETypesDoesNotBleedAcrossStatements(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "str_tbl"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "STRING"},
		},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	// Statement 1 resolves CTE `shared` with `id INT64`.
	// Statement 2 is incomplete (no ResolvedStmt) and defines its own CTE `shared` with `id STRING`.
	const sql = "WITH shared AS (SELECT 1 AS id) SELECT id FROM shared;\n" +
		"WITH shared AS (SELECT id FROM str_tbl) SELECT shared. FROM shared"
	const uri = "file:///cte_bleed.sql"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, &DocumentConfig{Store: store, Options: opts}))

	curOff := strings.Index(sql, "shared.") + len("shared.")
	list, err := eng.Complete(t.Context(), uri, syntax.NewLineIndex(sql).PositionAt(curOff))
	require.NoError(t, err)
	require.NotNil(t, list)

	var idItem *CompletionItem
	for i := range list.Items {
		if list.Items[i].Label == "id" {
			idItem = &list.Items[i]
			break
		}
	}
	require.NotNil(t, idItem, "expected completion for shared.id")
	assert.NotContains(t, idItem.Detail, "INT64", "CTE column type from statement 1 must not bleed into statement 2")
	assert.Contains(t, idItem.Detail, "STRING")
}

// TestPipePrefixAndGroupByKeepAliveUnderGC exercises C7 KeepAlive paths under forced GC.
func TestPipePrefixAndGroupByKeepAliveUnderGC(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "sales"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "region", Type: "STRING"},
			{Name: "amount", Type: "INT64"},
		},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	const groupSQL = "SELECT region, SUM(amount) AS total FROM sales GROUP BY "
	require.NoError(t, eng.OpenDocument("file:///gb.sql", groupSQL, 1, &DocumentConfig{Store: store, Options: opts}))

	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			default:
				runtime.GC()
			}
		}
	}()
	defer close(done)

	suggs, err := eng.InlineComplete(t.Context(), "file:///gb.sql", syntax.NewLineIndex(groupSQL).PositionAt(len(groupSQL)))
	require.NoError(t, err)
	require.NotEmpty(t, suggs)
	assert.Equal(t, "region", suggs[0].Text)

	const pipeSQL = "FROM sales |> "
	require.NoError(t, eng.OpenDocument("file:///pipe.sql", pipeSQL, 1, &DocumentConfig{Store: store, Options: opts}))
	comp, err := eng.Complete(t.Context(), "file:///pipe.sql", syntax.NewLineIndex(pipeSQL).PositionAt(len(pipeSQL)))
	require.NoError(t, err)
	require.NotNil(t, comp)
}
