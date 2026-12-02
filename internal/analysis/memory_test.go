package analysis

import (
	"context"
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

// TestEngineCloseDocumentReleasesRetainedHeap opens a large multi-statement
// document, materializes diagnostics and semantic tokens (including delta
// history), closes it, and verifies both accounted retained cache bytes drop to
// zero and live Go heap returns near baseline after GC.
func TestEngineCloseDocumentReleasesRetainedHeap(t *testing.T) {
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	doc := perfDocument(400, true)
	ctx := context.Background()

	// Warm up one-time WASM/linter allocations on a small document and close it
	// so the baseline measures steady-state Go heap without one-time init noise.
	require.NoError(t, eng.OpenDocument("untitled:warmup.sql", perfDocument(20, true), 1, nil))
	_, err = eng.SemanticTokensFull(ctx, "untitled:warmup.sql")
	require.NoError(t, err)
	eng.CloseDocument("untitled:warmup.sql")
	require.Equal(t, int64(0), eng.RetainedCacheBytes())

	baseline := liveHeapBytes()

	const uri = "untitled:close_release.sql"
	require.NoError(t, eng.OpenDocument(uri, doc, 1, nil))
	_, err = eng.Diagnostics(ctx, uri)
	require.NoError(t, err)
	res1, err := eng.SemanticTokensFull(ctx, uri)
	require.NoError(t, err)
	require.NotEmpty(t, res1.Data)

	// Trigger a couple edits + delta calls so astCache, resolvedCache, semCache,
	// and deltaHistory are all populated.
	for i := range 3 {
		pos := syntax.Position{Line: 10, Character: 0}
		require.NoError(t, eng.ChangeDocument(uri, i+2, []syntax.TextChange{
			{Range: &syntax.Range{Start: pos, End: pos}, Text: " "},
		}))
		_, err = eng.SemanticTokensFull(ctx, uri)
		require.NoError(t, err)
	}

	peakTracked := eng.RetainedCacheBytes()
	require.Positive(t, peakTracked, "expected non-zero retained cache bytes while document is open")
	peakLive := liveHeapBytes()

	eng.CloseDocument(uri)
	require.Equal(t, int64(0), eng.RetainedCacheBytes(), "CloseDocument must release all tracked retained cache bytes")

	afterClose := liveHeapBytes()
	growth := int64(afterClose) - int64(baseline)
	t.Logf("baseline=%d peakLive=%d afterClose=%d growth=%d peakTracked=%d",
		baseline, peakLive, afterClose, growth, peakTracked)

	// Allow modest headroom for GC/runtime/WASM floor, but live heap after close
	// must not retain the large document's AST/token/semantic caches.
	const maxResidualBytes = 2 << 20 // 2 MiB
	assert.Less(t, growth, int64(maxResidualBytes), "CloseDocument leaked live heap")
}

// TestEngineRetainedCacheBudgetAcross60DocumentSwitches simulates an 8-hour
// workbook authoring session switching across 60 distinct multi-statement
// documents without closing them. It verifies:
//   - accounted retained cache bytes stay within MaxRetainedCacheBytes,
//   - live Go heap growth stays strictly bounded below the configured budget
//     (instead of accumulating ~46 MiB across 60 documents),
//   - accessing a hibernated document transparently re-analyzes it, and
//   - snapshots pinned before hibernation remain immutable and readable (CRIT-03).
func TestEngineRetainedCacheBudgetAcross60DocumentSwitches(t *testing.T) {
	const (
		docCount        = 60
		stmtsPerDoc     = 60
		budgetBytes     = 4 << 20 // 4 MiB explicit budget to exercise hibernation deterministically
		maxRetainedLive = 8 << 20 // Live Go heap held by all 60 open docs must stay well under 8 MiB
	)

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Seed a fixed set of tables so catalog.Store miss logs do not grow across
	// switches while every document still has distinct SQL statements and ASTs.
	for s := range stmtsPerDoc {
		store.PutTable(&catalog.TableMeta{
			Ref: catalog.TableRef{Project: "proj", Dataset: "ds", Table: fmt.Sprintf("table_%d", s)},
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64"},
				{Name: "x", Type: "INT64"},
				{Name: "y", Type: "INT64"},
			},
		})
	}

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)
	eng.SetMaxRetainedCacheBytes(budgetBytes)

	ctx := context.Background()

	// Pin a snapshot of doc 0 before later switches hibernate it (CRIT-03),
	// scoped inside a helper closure so the pinned snapshot is released before
	// measuring steady-state live heap.
	verifyPinned := func() (tracked int64) {
		var pinnedSnap *Snapshot
		var pinnedToksBefore []uint32

		for i := range docCount {
			uri := fmt.Sprintf("file:///workbook/doc_%02d.sql", i)
			var b strings.Builder
			for s := range stmtsPerDoc {
				if s > 0 {
					b.WriteByte('\n')
				}
				fmt.Fprintf(&b,
					"SELECT id AS doc%d_col_%d, SUM(x) AS s_%d_%d FROM `proj.ds.table_%d` WHERE y > %d GROUP BY 1; -- doc %d stmt %d",
					i, s, i, s, s, i*100+s, i, s,
				)
			}

			require.NoError(t, eng.OpenDocument(uri, b.String(), 1, nil))
			_, diagErr := eng.Diagnostics(ctx, uri)
			require.NoError(t, diagErr)
			toks, tokErr := eng.SemanticTokensFull(ctx, uri)
			require.NoError(t, tokErr)
			require.NotEmpty(t, toks.Data)

			if i == 0 {
				var snapErr error
				pinnedSnap, snapErr = eng.Snapshot(uri)
				require.NoError(t, snapErr)
				pinnedToksBefore = toks.Data
			}
		}

		// Verify doc 0 was hibernated to respect the budget while keeping its text.
		entry0, ok := eng.lookupEntry("file:///workbook/doc_00.sql")
		require.True(t, ok)
		entry0.mu.Lock()
		hibernated0 := entry0.snapshot == nil && entry0.semCache == nil && len(entry0.astCache) == 0 && len(entry0.tokens) == 0
		entry0.mu.Unlock()
		assert.True(t, hibernated0, "oldest inactive document should have been hibernated")

		// Tracked retained bytes across all 60 open documents must respect the budget.
		tracked = eng.RetainedCacheBytes()
		assert.LessOrEqual(t, tracked, int64(budgetBytes), "tracked retained cache bytes exceeded budget")

		// CRIT-03: Pinned snapshot from doc 0 remains valid and unchanged even after hibernation.
		pinnedRes, pinErr := pinnedSnap.SemanticTokensFull(ctx)
		require.NoError(t, pinErr)
		assert.Equal(t, pinnedToksBefore, pinnedRes.Data)

		return tracked
	}

	tracked := verifyPinned()

	liveWith60Open := liveHeapBytes()

	// Transparent wake-up: re-accessing hibernated doc 0 works seamlessly.
	li0, ok := eng.LineIndex("file:///workbook/doc_00.sql")
	require.True(t, ok)
	require.NotNil(t, li0)
	assert.Equal(t, stmtsPerDoc, li0.LineCount())

	toks0After, err := eng.SemanticTokensFull(ctx, "file:///workbook/doc_00.sql")
	require.NoError(t, err)
	assert.NotEmpty(t, toks0After.Data)
	assert.LessOrEqual(t, eng.RetainedCacheBytes(), int64(budgetBytes), "re-opening hibernated doc must still honor budget")

	// Closing all 60 documents drops tracked retained bytes to 0 and lets us
	// measure exact Go heap retained by the 60 open documents independent of
	// one-time WASM linear memory reserve growth.
	for i := range docCount {
		eng.CloseDocument(fmt.Sprintf("file:///workbook/doc_%02d.sql", i))
	}
	assert.Equal(t, int64(0), eng.RetainedCacheBytes())

	liveAfterCloseAll := liveHeapBytes()
	retainedBy60Docs := int64(liveWith60Open) - int64(liveAfterCloseAll)
	t.Logf("60 switches: liveWith60Open=%d liveAfterCloseAll=%d retainedBy60Docs=%d tracked=%d budget=%d",
		liveWith60Open, liveAfterCloseAll, retainedBy60Docs, tracked, budgetBytes)
	assert.Less(t, retainedBy60Docs, int64(maxRetainedLive), "60 document switches exceeded live retained heap bound")
}

// TestEngineIntegrationHooksCostMemoCarryAndEviction verifies that:
//   - per-statement costMemo caches carry forward across ChangeDocument and
//     InvalidateCost (ensureEntrySnapshotLocked),
//   - LRU hibernation clears the evicted document's stmtCostCache while keeping
//     previously pinned snapshots readable (CRIT-03), and
//   - CloseDocument clears the document's cost cache and flushes the linter's
//     statement cache when the last document closes.
func TestEngineIntegrationHooksCostMemoCarryAndEviction(t *testing.T) {
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	numBytes := catalog.FlexInt64(1024 * 1024)
	store.PutTable(&catalog.TableMeta{
		Ref:      catalog.TableRef{Project: "proj", Dataset: "ds", Table: "orders"},
		NumBytes: &numBytes,
		Schema:   []catalog.ColumnMeta{{Name: "id", Type: "INT64"}},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	ctx := context.Background()
	const uriA = "file:///hooks/a.sql"
	const uriB = "file:///hooks/b.sql"

	require.NoError(t, eng.OpenDocument(uriA, "SELECT id FROM orders;\nSELECT id + 1 FROM orders;", 1, nil))
	cost1, err := eng.DocumentCost(ctx, uriA)
	require.NoError(t, err)
	require.Len(t, cost1.Statements, 2)

	snap1, err := eng.Snapshot(uriA)
	require.NoError(t, err)
	cache1 := snap1.snap.cost.stmts
	require.NotNil(t, cache1)
	cache1.mu.Lock()
	entries1 := len(cache1.entries)
	cache1.mu.Unlock()
	require.Equal(t, 2, entries1)

	// ChangeDocument must carry forward the same bounded stmtCostCache.
	pos := syntax.Position{Line: 1, Character: len("SELECT id + 1 FROM orders")}
	require.NoError(t, eng.ChangeDocument(uriA, 2, []syntax.TextChange{
		{Range: &syntax.Range{Start: pos, End: pos}, Text: " "},
	}))
	snap2, err := eng.Snapshot(uriA)
	require.NoError(t, err)
	assert.Same(t, cache1, snap2.snap.cost.stmts, "ChangeDocument must carry stmtCostCache forward")

	// InvalidateCost (ensureEntrySnapshotLocked) must also carry stmtCostCache forward.
	eng.InvalidateCost()
	snap3, err := eng.Snapshot(uriA)
	require.NoError(t, err)
	assert.Same(t, cache1, snap3.snap.cost.stmts, "InvalidateCost must carry stmtCostCache forward")

	// Trigger LRU hibernation of uriA by opening a second doc under a tiny budget.
	eng.SetMaxRetainedCacheBytes(1)
	require.NoError(t, eng.OpenDocument(uriB, "SELECT id FROM orders;", 1, nil))

	cache1.mu.Lock()
	entriesAfterHibernate := len(cache1.entries)
	cache1.mu.Unlock()
	assert.Equal(t, 0, entriesAfterHibernate, "hibernation must clear evicted document stmtCostCache")

	// CRIT-03: pinned snap3 remains valid and readable after hibernation cleared cache1.
	pinnedCost, err := snap3.DocumentCost(ctx)
	require.NoError(t, err)
	require.Len(t, pinnedCost.Statements, 2)
	assert.Equal(t, cost1.TotalBytesProcessed, pinnedCost.TotalBytesProcessed)

	// Close remaining docs: cost cache of uriB is cleared and retained bytes drop to 0.
	costB, err := eng.DocumentCost(ctx, uriB)
	require.NoError(t, err)
	require.Len(t, costB.Statements, 1)
	snapB, err := eng.Snapshot(uriB)
	require.NoError(t, err)
	cacheB := snapB.snap.cost.stmts
	require.NotNil(t, cacheB)

	eng.CloseDocument(uriA)
	eng.CloseDocument(uriB)
	assert.Equal(t, int64(0), eng.RetainedCacheBytes())

	cacheB.mu.Lock()
	entriesAfterClose := len(cacheB.entries)
	cacheB.mu.Unlock()
	assert.Equal(t, 0, entriesAfterClose, "CloseDocument must clear stmtCostCache")
}
