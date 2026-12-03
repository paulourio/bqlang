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

func newScriptCatalogTestEngine(t *testing.T) *Engine {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "p", Dataset: "d", Table: "orders"},
		Schema: []catalog.ColumnMeta{{Name: "id", Type: "INT64"}, {Name: "amount", Type: "FLOAT64"}},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	return eng
}

// scriptSnapshotView is the part of a snapshot that depends on how the
// script overlay and catalog were built.
type scriptSnapshotView struct {
	Diagnostics       []Diagnostic
	Tokens            []uint32
	DeclaredVars      []DeclaredVarInfo
	TempTables        []string
	HasPendingTables  bool
	HasUnresolvedRefs bool
	AnalyzeErrs       []string
}

func viewScriptSnapshot(t *testing.T, eng *Engine, uri string) scriptSnapshotView {
	t.Helper()

	_, snap, err := eng.ensureSnapshot(uri)
	require.NoError(t, err)

	v := scriptSnapshotView{
		Diagnostics:       snap.Diagnostics,
		Tokens:            snap.EncodedSemanticTokens(),
		DeclaredVars:      snap.DeclaredVars,
		HasPendingTables:  snap.HasPendingTables,
		HasUnresolvedRefs: snap.HasUnresolvedRefs,
	}
	for _, tt := range snap.TempTables {
		v.TempTables = append(v.TempTables, tt.Ref.FullName())
	}
	for _, st := range snap.Statements {
		v.AnalyzeErrs = append(v.AnalyzeErrs, st.AnalyzeErrMsg)
	}

	return v
}

// declareScript returns decls DECLARE statements followed by statements
// that read the variables, create a temp table and query it.
func declareScript(decls int, tail string) string {
	lines := make([]string, 0, decls+4)
	for i := range decls {
		lines = append(lines, fmt.Sprintf("DECLARE v_%d INT64 DEFAULT %d;", i, i))
	}

	lines = append(lines,
		fmt.Sprintf("SELECT id FROM orders WHERE id > v_%d;", decls-1),
		"CREATE TEMP TABLE tmp AS SELECT id, v_0 AS w FROM orders;",
		"SELECT w, missing_col FROM tmp;",
		tail,
	)

	return strings.Join(lines, "\n")
}

// TestScriptCatalogBuiltOncePerUse edits the last statement of a script
// with many DECLAREs. Every DECLARE comes from the statement cache, and the
// catalog must be rebuilt only when a statement is analyzed again, not once
// per replayed DECLARE. The results must match a fresh engine opened on the
// same text after every edit.
func TestScriptCatalogBuiltOncePerUse(t *testing.T) {
	t.Parallel()

	const decls = 40

	eng := newScriptCatalogTestEngine(t)
	const uri = "untitled:declares.sql"
	text := declareScript(decls, "SELECT 1;")
	eng.OpenDocument(uri, text, 1, nil)

	tails := []string{
		"SELECT 12;",
		"SELECT v_3 + v_7;",
		"DECLARE late STRING DEFAULT 'x';",
		"SELECT late, w FROM tmp;",
		"SELECT nope FROM tmp;",
	}

	cur := text
	for i, tail := range tails {
		start := strings.LastIndexByte(cur, '\n') + 1
		idx := syntax.NewLineIndex(cur)
		rng := syntax.Range{Start: idx.PositionAt(start), End: idx.PositionAt(len(cur))}

		before := eng.catalogBuilds.Load()
		analysesBefore := eng.freshAnalyses.Load()
		require.NoError(t, eng.ChangeDocument(uri, i+2, []syntax.TextChange{{Range: &rng, Text: tail}}))
		cur = cur[:start] + tail

		builds := eng.catalogBuilds.Load() - before
		analyses := eng.freshAnalyses.Load() - analysesBefore
		require.Equal(t, uint64(1), analyses, tail)
		// One catalog per pass, plus one rebuild before the edited
		// statement is analyzed against the replayed variables.
		assert.LessOrEqual(t, builds, uint64(2), tail)

		fresh := newScriptCatalogTestEngine(t)
		fresh.OpenDocument(uri, cur, 1, nil)
		assert.Equal(t, viewScriptSnapshot(t, fresh, uri), viewScriptSnapshot(t, eng, uri), tail)
	}

	view := viewScriptSnapshot(t, eng, uri)
	require.Len(t, view.DeclaredVars, decls)
	assert.Contains(t, view.TempTables, "p.d.tmp")
	assert.Contains(t, view.AnalyzeErrs[len(view.AnalyzeErrs)-1], "nope")
}

func TestBeginEndDeclareDoesNotLeakToOuterStatementsOrTokens(t *testing.T) {
	t.Parallel()

	eng := newScriptCatalogTestEngine(t)

	t.Run("block-scoped DECLARE unbound after END", func(t *testing.T) {
		t.Parallel()

		const uri = "untitled:begin_end_scope.sql"
		const sql = "BEGIN\n  DECLARE x STRING DEFAULT 'hi';\n  SELECT x;\nEND;\nSELECT x;\n"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		diags, err := eng.Diagnostics(t.Context(), uri)
		require.NoError(t, err)
		require.NotEmpty(t, diags, "SELECT x after END must report unrecognized name")

		foundUnrecognized := false
		for _, d := range diags {
			if strings.Contains(d.Message, "Unrecognized name: x") && d.Range.Start.Line == 4 {
				foundUnrecognized = true
			}
		}
		assert.True(t, foundUnrecognized, "expected Unrecognized name: x on line 4, got %+v", diags)

		// Semantic tokens: x inside BEGIN...END (line 2) is TokenVariable;
		// x after END (line 4) must NOT be reclassified as TokenVariable.
		s, snapErr := eng.Snapshot(uri)
		require.NoError(t, snapErr)
		snap := s.snap

		var innerXType, outerXType SemanticTokenType
		var foundInner, foundOuter bool
		for _, tok := range snap.SemanticByteTokens() {
			if snap.Text[tok.Start:tok.End] != "x" {
				continue
			}
			line := snap.LineIndex.PositionAt(tok.Start).Line
			switch line {
			case 2:
				innerXType = tok.Type
				foundInner = true
			case 4:
				outerXType = tok.Type
				foundOuter = true
			}
		}
		require.True(t, foundInner, "expected semantic token for inner x")
		require.True(t, foundOuter, "expected semantic token for outer x")
		assert.Equal(t, TokenVariable, innerXType)
		assert.NotEqual(t, TokenVariable, outerXType)
	})

	t.Run("top-level DECLARE does not leak to earlier statement tokens", func(t *testing.T) {
		t.Parallel()

		const uri = "untitled:earlier_stmt_scope.sql"
		const sql = "SELECT y;\nDECLARE y STRING DEFAULT 'a';\nSELECT y;\n"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		s, snapErr := eng.Snapshot(uri)
		require.NoError(t, snapErr)
		snap := s.snap

		var beforeYType, afterYType SemanticTokenType
		var foundBefore, foundAfter bool
		for _, tok := range snap.SemanticByteTokens() {
			if snap.Text[tok.Start:tok.End] != "y" {
				continue
			}
			line := snap.LineIndex.PositionAt(tok.Start).Line
			switch line {
			case 0:
				beforeYType = tok.Type
				foundBefore = true
			case 2:
				afterYType = tok.Type
				foundAfter = true
			}
		}
		require.True(t, foundBefore)
		require.True(t, foundAfter)
		assert.NotEqual(t, TokenVariable, beforeYType)
		assert.Equal(t, TokenVariable, afterYType)
	})
}

func TestPreparedLintInputsStablePointersAcrossEdits(t *testing.T) {
	t.Parallel()

	eng := newScriptCatalogTestEngine(t)
	const uri = "untitled:rule_table_cache_stable.sql"
	require.NoError(t, eng.OpenDocument(uri, "SELECT 1;", 1, nil))

	s1, err := eng.Snapshot(uri)
	require.NoError(t, err)
	cfg1 := resolvedPreparedConfig(s1.snap)
	lsp1, _ := preparedClientLSP(s1.snap)
	cfg1b := resolvedPreparedConfig(s1.snap)
	lsp1b, _ := preparedClientLSP(s1.snap)
	assert.Same(t, cfg1, cfg1b, "repeated resolvedPreparedConfig must return canonical pointer")
	assert.Same(t, lsp1, lsp1b, "repeated preparedClientLSP must return canonical pointer")

	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: "SELECT 2;"}}))
	s2, err := eng.Snapshot(uri)
	require.NoError(t, err)
	cfg2 := resolvedPreparedConfig(s2.snap)
	lsp2, _ := preparedClientLSP(s2.snap)
	assert.Same(t, cfg1, cfg2, "resolvedPreparedConfig must stay stable across edits")
	assert.Same(t, lsp1, lsp2, "preparedClientLSP must stay stable across edits")
}

func TestExtractTableRefsFromTokensSkipsBogusRefs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		sql  string
		want []string
	}{
		{
			name: "skips UNNEST, CTE, EXTRACT, IS DISTINCT FROM, and trailing dot",
			sql:  "WITH cte AS (SELECT 1) SELECT EXTRACT(DAY FROM ts) FROM cte JOIN UNNEST(arr) JOIN real_tbl WHERE a IS NOT DISTINCT FROM b.c AND EXISTS (SELECT * FROM ds.)",
			want: []string{"p.d.real_tbl"},
		},
		{
			name: "handles numbered project ID",
			sql:  "SELECT * FROM acme-analytics-419203.raw.events WHERE",
			want: []string{"acme-analytics-419203.raw.events"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			refs := extractTableRefsFromTokens(tc.sql, "p", "d")
			got := make([]string, 0, len(refs))
			for _, r := range refs {
				got = append(got, r.Project+"."+r.Dataset+"."+r.Table)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDocumentSymbolsServesCachedSymbolsWhenASTUnpinned(t *testing.T) {
	t.Parallel()

	eng := newScriptCatalogTestEngine(t)
	const uri = "untitled:unpinned_symbols.sql"
	require.NoError(t, eng.OpenDocument(uri, "CREATE TEMP TABLE my_tmp AS SELECT 1;", 1, nil))

	syms1, err := eng.DocumentSymbols(t.Context(), uri)
	require.NoError(t, err)
	require.NotEmpty(t, syms1)

	// Simulate an unpinned ASTStmt past maxPinnedWASMHandles while astEntry.symbolsDone is true.
	s, err := eng.Snapshot(uri)
	require.NoError(t, err)
	require.Len(t, s.snap.Statements, 1)
	require.NotNil(t, s.snap.Statements[0].astEntry)
	require.True(t, s.snap.Statements[0].astEntry.symbolsDone)

	origAST := s.snap.Statements[0].ASTStmt
	s.snap.Statements[0].ASTStmt = nil
	t.Cleanup(func() { s.snap.Statements[0].ASTStmt = origAST })

	syms2, err := s.DocumentSymbols(t.Context())
	require.NoError(t, err)
	assert.Equal(t, syms1, syms2)
}

func TestBeginEndExceptionHandlerDeclareScoping(t *testing.T) {
	t.Parallel()

	eng := newScriptCatalogTestEngine(t)

	t.Run("BEGIN body DECLARE does not leak into EXCEPTION handler", func(t *testing.T) {
		t.Parallel()

		const uri = "untitled:begin_exception_scope.sql"
		const sql = "BEGIN\n  DECLARE x STRING DEFAULT 'hi';\nEXCEPTION WHEN ERROR THEN\n  SELECT x;\nEND;\n"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		diags, err := eng.Diagnostics(t.Context(), uri)
		require.NoError(t, err)

		found := false
		for _, d := range diags {
			if strings.Contains(d.Message, "Unrecognized name: x") && d.Range.Start.Line == 3 {
				found = true
			}
		}
		assert.True(t, found, "expected Unrecognized name: x on line 3 in EXCEPTION handler, got %+v", diags)
	})

	t.Run("EXCEPTION handler DECLARE is scoped to handler", func(t *testing.T) {
		t.Parallel()

		const uri = "untitled:exception_local_scope.sql"
		const sql = "BEGIN\n  SELECT 1;\nEXCEPTION WHEN ERROR THEN\n  DECLARE e_var STRING DEFAULT 'err';\n  SELECT e_var;\nEND;\nSELECT e_var;\n"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		diags, err := eng.Diagnostics(t.Context(), uri)
		require.NoError(t, err)

		var errLines []int
		for _, d := range diags {
			if strings.Contains(d.Message, "Unrecognized name: e_var") {
				errLines = append(errLines, d.Range.Start.Line)
			}
		}
		assert.Equal(t, []int{6}, errLines, "expected Unrecognized name: e_var only on line 6, got %+v", diags)
	})
}

func TestAlterTableOverlayAndReplay(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "seeded"},
		Type: "TABLE",
		Schema: []catalog.ColumnMeta{
			{Name: "old_col", Type: "INT64"},
		},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	const uri = "untitled:alter_overlay.sql"
	initial := strings.Join([]string{
		"ALTER TABLE p.d.seeded ADD COLUMN new_col STRING;",
		"SELECT old_col, new_col FROM p.d.seeded;",
		"ALTER TABLE p.d.seeded DROP COLUMN old_col;",
		"SELECT old_col FROM p.d.seeded;",
		"CREATE TEMP TABLE tmp_alt AS SELECT 1 AS a;",
		"ALTER TABLE tmp_alt ADD COLUMN b STRING;",
		"SELECT a, b FROM tmp_alt;",
	}, "\n") + "\n"

	require.NoError(t, eng.OpenDocument(uri, initial, 1, nil))

	diags, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)

	var unrecognized []string
	for _, d := range diags {
		if strings.Contains(d.Message, "Unrecognized name:") {
			unrecognized = append(unrecognized, d.Message)
		}
	}
	require.Len(t, unrecognized, 1, "only dropped old_col should fail, got %+v", diags)
	assert.Contains(t, unrecognized[0], "old_col")

	// Incremental edit at the tail must replay ALTER TABLE overlays from cache.
	tailStart := strings.LastIndex(initial, "SELECT a, b FROM tmp_alt;")
	idx := syntax.NewLineIndex(initial)
	rng := syntax.Range{Start: idx.PositionAt(tailStart), End: idx.PositionAt(len(initial))}
	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{
		Range: &rng,
		Text:  "SELECT a, b FROM tmp_alt;\nSELECT new_col FROM p.d.seeded;\n",
	}}))

	diags2, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)
	unrecognized = nil
	for _, d := range diags2 {
		if strings.Contains(d.Message, "Unrecognized name:") {
			unrecognized = append(unrecognized, d.Message)
		}
	}
	require.Len(t, unrecognized, 1, "replayed ALTER TABLE overlays should remain active, got %+v", diags2)
	assert.Contains(t, unrecognized[0], "old_col")
}

func TestBlockScopedDeclareDefinitionHoverAndCompletion(t *testing.T) {
	t.Parallel()

	eng := newScriptCatalogTestEngine(t)
	const uri = "untitled:block_nav_hover_complete.sql"
	sql := strings.Join([]string{
		"BEGIN",
		"  DECLARE blk_var INT64 DEFAULT 1;",
		"  SELECT blk_var;",
		"END;",
		"BEGIN",
		"  DECLARE blk_var STRING DEFAULT 'two';",
		"  SELECT blk_var;",
		"END;",
		"SELECT blk_var;",
	}, "\n") + "\n"

	require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

	// Block 1 SELECT blk_var (line 2, col 10) -> Definition line 1 (INT64).
	locs1, err := eng.Definition(t.Context(), uri, syntax.Position{Line: 2, Character: 10})
	require.NoError(t, err)
	require.Len(t, locs1, 1)
	assert.Equal(t, 1, locs1[0].Range.Start.Line)

	// Block 2 SELECT blk_var (line 6, col 10) -> Definition line 5 (STRING), not line 1.
	locs2, err := eng.Definition(t.Context(), uri, syntax.Position{Line: 6, Character: 10})
	require.NoError(t, err)
	require.Len(t, locs2, 1)
	assert.Equal(t, 5, locs2[0].Range.Start.Line)

	// Outside both blocks (line 8, col 10) -> Definition empty, Hover nil, Complete omits blk_var.
	locsOut, err := eng.Definition(t.Context(), uri, syntax.Position{Line: 8, Character: 10})
	require.NoError(t, err)
	assert.Empty(t, locsOut, "out-of-scope blk_var must not resolve Definition")

	hovOut, err := eng.Hover(t.Context(), uri, syntax.Position{Line: 8, Character: 10})
	require.NoError(t, err)
	assert.Nil(t, hovOut, "out-of-scope blk_var must not render Hover")

	compOut, err := eng.Complete(t.Context(), uri, syntax.Position{Line: 8, Character: 10})
	require.NoError(t, err)
	for _, item := range compOut.Items {
		assert.NotEqual(t, "blk_var", item.Label, "out-of-scope blk_var must not appear in Complete")
	}

	// Inside Block 2 (line 6, col 10) -> Complete includes blk_var once with STRING type.
	compIn2, err := eng.Complete(t.Context(), uri, syntax.Position{Line: 6, Character: 10})
	require.NoError(t, err)
	var blkVarItems []CompletionItem
	for _, item := range compIn2.Items {
		if item.Label == "blk_var" {
			blkVarItems = append(blkVarItems, item)
		}
	}
	require.Len(t, blkVarItems, 1, "blk_var should appear once in Block 2 completion")
	assert.Contains(t, blkVarItems[0].Detail, "STRING")
}

func TestStatementOverlayDigestPropagatesToCostCache(t *testing.T) {
	t.Parallel()

	eng := newScriptCatalogTestEngine(t)
	const uri = "untitled:overlay_digest_cost.sql"

	sql1 := strings.Join([]string{
		"SELECT id FROM orders;",
		"BEGIN DECLARE local_x INT64; SELECT local_x; END;",
		"SELECT id FROM orders;",
		"CREATE TEMP TABLE tmp AS SELECT id FROM orders;",
		"SELECT id FROM tmp;",
	}, "\n")
	require.NoError(t, eng.OpenDocument(uri, sql1, 1, nil))

	_, snap1, err := eng.ensureSnapshot(uri)
	require.NoError(t, err)
	require.Len(t, snap1.Statements, 5)
	assert.Equal(t, [32]byte{}, snap1.Statements[0].OverlayDigest)
	assert.Equal(t, [32]byte{}, snap1.Statements[2].OverlayDigest, "block-scoped DECLARE must not alter top-level OverlayDigest")
	assert.NotEqual(t, [32]byte{}, snap1.Statements[4].OverlayDigest, "CREATE TEMP TABLE must advance subsequent statement OverlayDigest")

	cost1, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.NotNil(t, cost1)

	// Changing the temp table schema must change Statement[4].OverlayDigest
	// even though Statement[4]'s own SQL text is unchanged.
	sql2 := strings.Join([]string{
		"SELECT id FROM orders;",
		"BEGIN DECLARE local_x INT64; SELECT local_x; END;",
		"SELECT id FROM orders;",
		"CREATE TEMP TABLE tmp AS SELECT id, amount FROM orders;",
		"SELECT id FROM tmp;",
	}, "\n")
	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: sql2}}))

	_, snap2, err := eng.ensureSnapshot(uri)
	require.NoError(t, err)
	require.Len(t, snap2.Statements, 5)
	assert.NotEqual(t, snap1.Statements[4].OverlayDigest, snap2.Statements[4].OverlayDigest, "schema change must change precomputed OverlayDigest")

	cost2, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.NotNil(t, cost2)
}
