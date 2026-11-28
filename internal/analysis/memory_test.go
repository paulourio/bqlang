package analysis

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
)

func TestEnginePrunesStaleStatementCaches(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref: catalog.TableRef{Project: "p", Dataset: "d", Table: "orders"},
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64"},
			{Name: "amount", Type: "FLOAT64"},
		},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	uri := "untitled:cache_prune.sql"
	eng.OpenDocument(uri, "DECLARE x INT64 DEFAULT 0;\nSELECT id FROM p.d.orders WHERE id > x;", 1, nil)

	for i := 1; i <= 50; i++ {
		sql := fmt.Sprintf(
			"DECLARE x INT64 DEFAULT %d;\nCREATE TEMP TABLE tmp AS SELECT %d AS v;\nSELECT id, v FROM p.d.orders, tmp WHERE id > x;",
			i, i,
		)
		require.NoError(t, eng.ChangeDocument(uri, i+1, []syntax.TextChange{{Text: sql}}))
	}

	entry, ok := eng.lookupEntry(uri)
	require.True(t, ok)

	entry.mu.Lock()
	astLen := len(entry.astCache)
	resolvedLen := len(entry.resolvedCache)
	astOrderLen := len(entry.astOrder)
	resolvedOrderLen := len(entry.resolvedOrder)
	entry.mu.Unlock()

	// 3 active statements + at most maxIdleStmtCacheEntries (8) retained for undo.
	const maxExpected = 3 + maxIdleStmtCacheEntries
	assert.LessOrEqual(t, astLen, maxExpected)
	assert.LessOrEqual(t, resolvedLen, maxExpected)
	assert.Equal(t, astLen, astOrderLen)
	assert.Equal(t, resolvedLen, resolvedOrderLen)
}

func TestEngineFlatIRReuseOnChangeAndConfigUpdate(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	meta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "orders"},
		Type: catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{
			Type:  "DAY",
			Field: "order_ts",
		},
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64"},
			{Name: "order_ts", Type: "TIMESTAMP"},
		},
	}
	meta.Normalize(meta.Ref)
	store.PutTable(meta)

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	uri := "file:///flat_ir_reuse.sql"
	eng.OpenDocument(uri, "SELECT id FROM orders;\nSELECT 1;", 1, nil)

	_, snap1, err := eng.ensureSnapshot(uri)
	require.NoError(t, err)
	require.Len(t, snap1.Statements, 2)
	ast0 := snap1.Statements[0].FlatAST
	require.NotNil(t, ast0)
	require.Len(t, snap1.Statements[0].FlatResolved, 1)
	fr0 := snap1.Statements[0].FlatResolved[0]
	require.NotNil(t, fr0)

	// Edit only statement 2; statement 1's FlatAST and FlatResolved pointers must be reused.
	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: "SELECT id FROM orders;\nSELECT 2;"}}))
	_, snap2, err := eng.ensureSnapshot(uri)
	require.NoError(t, err)
	require.Len(t, snap2.Statements, 2)
	assert.Same(t, ast0, snap2.Statements[0].FlatAST)
	require.Len(t, snap2.Statements[0].FlatResolved, 1)
	assert.Same(t, fr0, snap2.Statements[0].FlatResolved[0])

	// UpdateDocumentConfig clears resolvedCache but preserves astCache, reusing FlatAST while refreshing diagnostics.
	customOpts := bqconfig.DefaultLSPOptions()
	customOpts.DefaultProject = "p"
	customOpts.DefaultDataset = "d"
	customOpts.BigQueryAPIEnabled = false
	customOpts.MissingPartitionFilterSeverity = bqconfig.SeverityError
	require.NoError(t, eng.UpdateDocumentConfig(uri, &DocumentConfig{Store: store, Options: customOpts}))

	_, snap3, err := eng.ensureSnapshot(uri)
	require.NoError(t, err)
	require.Len(t, snap3.Statements, 2)
	assert.Same(t, ast0, snap3.Statements[0].FlatAST)
	require.Len(t, snap3.Statements[0].FlatResolved, 1)
	require.Len(t, snap3.Diagnostics, 1)
	assert.Equal(t, DiagCodeMissingPartitionFilter, snap3.Diagnostics[0].Code)
	assert.Equal(t, SeverityError, snap3.Diagnostics[0].Severity)
}

func TestCloneAnalysisDiagnosticsDeepClonesTagsFixesAndNoqa(t *testing.T) {
	t.Parallel()

	assert.Empty(t, cloneAnalysisDiagnostics(nil))
	assert.NotNil(t, cloneAnalysisDiagnostics(nil))

	orig := []Diagnostic{
		{
			Code:     "BQP002",
			Severity: SeverityWarning,
			Tags:     []linter.DiagnosticTag{linter.TagUnnecessary},
			Fixes: []linter.Fix{
				{
					Description:   "Add filter",
					Applicability: linter.ApplicabilityDisplayOnly,
					Edits: []linter.Edit{
						{Start: 1, End: 2, NewText: "WHERE TRUE"},
					},
				},
			},
			NoqaEdit: &linter.Edit{Start: 10, End: 10, NewText: " -- noqa: BQP002"},
		},
	}

	cloned := cloneAnalysisDiagnostics(orig)
	require.Len(t, cloned, 1)

	cloned[0].Tags[0] = linter.TagDeprecated
	cloned[0].Fixes[0].Description = "MUTATED"
	cloned[0].Fixes[0].Edits[0].NewText = "MUTATED_EDIT"
	cloned[0].NoqaEdit.NewText = "MUTATED_NOQA"

	assert.Equal(t, linter.TagUnnecessary, orig[0].Tags[0])
	assert.Equal(t, "Add filter", orig[0].Fixes[0].Description)
	assert.Equal(t, "WHERE TRUE", orig[0].Fixes[0].Edits[0].NewText)
	assert.Equal(t, " -- noqa: BQP002", orig[0].NoqaEdit.NewText)
}

// liveHeapBytes returns the heap in use after two full collections.
func liveHeapBytes() uint64 {
	runtime.GC()
	runtime.GC()

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	return ms.HeapAlloc
}

// declareDocument returns n DECLARE statements, one per line, each with a
// trailing comment so the document is large next to its statement count.
func declareDocument(n int) string {
	lines := make([]string, n)
	for i := range n {
		lines[i] = fmt.Sprintf("DECLARE v_%d INT64 DEFAULT %d; -- %s", i, i, strings.Repeat("pad ", 40))
	}

	return strings.Join(lines, "\n")
}

// TestEngineEditsDoNotPinWholeDocuments edits many distinct statements of a
// large document. Each edit re-parses and re-analyzes one statement; if a
// cache kept that statement's text (or a string cut from it) as a substring
// of the edit's projected document, every edit would pin a full copy of the
// document and live heap would grow by about edits*len(doc). The SELECT
// document covers the AST cache; the DECLARE document covers the resolved
// cache, whose declared-variable type text is cut from the statement. The
// test is not parallel so other tests do not allocate while it reads the
// heap.
func TestEngineEditsDoNotPinWholeDocuments(t *testing.T) {
	const edits = 200

	cases := []struct {
		name   string
		stmts  int
		text   string
		marker func(i int) string // unique text in statement i; the edit goes before its last byte
		insert string
	}{
		{
			name:   "select",
			stmts:  1000,
			text:   perfDocument(1000, false),
			marker: func(i int) string { return fmt.Sprintf("col_%d,", i) },
			insert: "x",
		},
		{
			// Changing only the default keeps the overlay digest, so the
			// statements after the edit stay cached.
			name:   "declare",
			stmts:  400,
			text:   declareDocument(400),
			marker: func(i int) string { return fmt.Sprintf(" DEFAULT %d;", i) },
			insert: "+1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			growth, pinned := measureDistinctEditsHeapGrowth(t, tc.text, tc.stmts, edits, tc.marker, tc.insert)

			// Pinning would retain about pinned bytes; allow a quarter
			// of that for noise and per-statement growth.
			t.Logf("doc=%d bytes edits=%d live heap growth=%d bytes (pinning would add ~%d)", len(tc.text), edits, growth, pinned)
			assert.Less(t, growth, pinned/4)
		})
	}
}

func measureDistinctEditsHeapGrowth(
	t *testing.T,
	text string,
	stmts, edits int,
	marker func(i int) string,
	insert string,
) (growth, pinned int64) {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	const uri = "untitled:pin.sql"
	eng.OpenDocument(uri, text, 1, nil)

	editStatement := func(version, i int) {
		cur, ok := eng.DocumentText(uri)
		require.True(t, ok)

		m := marker(i)
		off := strings.Index(cur, m)
		require.GreaterOrEqual(t, off, 0, m)
		pos := syntax.NewLineIndex(cur).PositionAt(off + len(m) - 1)
		require.NoError(t, eng.ChangeDocument(uri, version, []syntax.TextChange{
			{Range: &syntax.Range{Start: pos, End: pos}, Text: insert},
		}))
	}

	// Warm up so one-time allocations (WASM memory, linter state, the
	// idle cache entries) are already in the baseline.
	const warm = 2 * maxIdleStmtCacheEntries
	for i := range warm {
		editStatement(i+2, i)
	}

	before := liveHeapBytes()
	for i := warm; i < warm+edits; i++ {
		editStatement(i+2, i)
	}
	after := liveHeapBytes()

	_, snap, err := eng.ensureSnapshot(uri)
	require.NoError(t, err)
	require.Len(t, snap.Statements, stmts)
	for _, st := range snap.Statements {
		require.NoError(t, st.ParseErr)
	}

	return int64(after) - int64(before), int64(edits * len(text))
}
