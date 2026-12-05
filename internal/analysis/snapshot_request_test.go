package analysis

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/syntax"
)

func newSnapshotTestEngine(t *testing.T, store *catalog.Store, opts *bqconfig.LSPOptions) *Engine {
	t.Helper()

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	return eng
}

func TestSnapshotIsolationAcrossMutationsAndClose(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store, err := catalog.NewStore(bqconfig.DefaultLSPOptions())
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

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	eng := newSnapshotTestEngine(t, store, opts)

	t.Run("empty v1 snapshot stays isolated after ChangeDocument, ApplyChanges, UpdateDocumentConfig, and CloseDocument", func(t *testing.T) {
		t.Parallel()

		uri := "file:///snap_empty_v1.sql"
		printOpts := formatter.DefaultPrintOptions()
		printOpts.KeywordStyle = formatter.LowerCase

		require.NoError(t, eng.OpenDocument(uri, "", 1, &DocumentConfig{
			Store:        store,
			Options:      opts,
			PrintOptions: printOpts,
		}))

		snapV1, err := eng.Snapshot(uri)
		require.NoError(t, err)
		assert.Equal(t, uri, snapV1.URI())
		assert.Equal(t, 1, snapV1.Version())
		assert.Equal(t, store, snapV1.Store())
		require.NotNil(t, snapV1.PrintOptions())
		assert.Equal(t, formatter.LowerCase, snapV1.PrintOptions().KeywordStyle)

		// Capture baseline delta result ID on v1 before mutations.
		baseSem, err := snapV1.SemanticTokensFull(ctx)
		require.NoError(t, err)
		assert.Empty(t, baseSem.Data)

		// Mutate via ChangeDocument, ApplyChanges, UpdateDocumentConfig, and CloseDocument.
		require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: "SELECT order_id FROM orders"}}))
		require.NoError(t, eng.ApplyChanges(uri, 3, []syntax.TextChange{{Text: "WITH c AS (SELECT 1 AS x) SELECT x FROM c"}}))
		altPrint := formatter.DefaultPrintOptions()
		altPrint.KeywordStyle = formatter.UpperCase
		require.NoError(t, eng.UpdateDocumentConfig(uri, &DocumentConfig{
			Store:        store,
			Options:      opts,
			PrintOptions: altPrint,
		}))
		eng.CloseDocument(uri)

		// All operations on snapV1 must still reflect empty v1.
		semFull, err := snapV1.SemanticTokensFull(ctx)
		require.NoError(t, err)
		assert.Empty(t, semFull.Data)

		semDelta, err := snapV1.SemanticTokensFullDelta(ctx, baseSem.ResultID)
		require.NoError(t, err)
		assert.True(t, semDelta.IsDelta)
		assert.Empty(t, semDelta.Edits)

		h, err := snapV1.Hover(ctx, syntax.Position{Line: 0, Character: 0})
		require.NoError(t, err)
		assert.Nil(t, h)

		comp, err := snapV1.Complete(ctx, syntax.Position{Line: 0, Character: 0})
		require.NoError(t, err)
		require.NotNil(t, comp)

		syms, err := snapV1.DocumentSymbols(ctx)
		require.NoError(t, err)
		assert.Empty(t, syms)

		stmts, err := snapV1.Statements(ctx)
		require.NoError(t, err)
		assert.Empty(t, stmts)

		lintState, err := snapV1.LintState(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1, lintState.Version)
		assert.Empty(t, lintState.Text)

		fixRes, err := snapV1.FixAll(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1, fixRes.Version)
		assert.Empty(t, fixRes.Original)
		assert.Empty(t, fixRes.Fixed)
		assert.False(t, fixRes.Changed)

		assert.Equal(t, formatter.LowerCase, snapV1.PrintOptions().KeywordStyle)
	})

	t.Run("non-empty v1 snapshot stays isolated across all document mutations and close", func(t *testing.T) {
		t.Parallel()

		uri := "file:///snap_select_v1.sql"
		v1SQL := "SELECT 1 AS a"
		require.NoError(t, eng.OpenDocument(uri, v1SQL, 1, &DocumentConfig{
			Store:   store,
			Options: opts,
		}))

		snapV1, err := eng.Snapshot(uri)
		require.NoError(t, err)

		wantSemFull, err := snapV1.SemanticTokensFull(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, wantSemFull.Data)

		v1Idx := syntax.NewLineIndex(v1SQL)
		posA := v1Idx.PositionAt(strings.LastIndex(v1SQL, "a"))
		wantHover, err := snapV1.Hover(ctx, posA)
		require.NoError(t, err)
		require.NotNil(t, wantHover)

		wantSyms, err := snapV1.DocumentSymbols(ctx)
		require.NoError(t, err)

		wantStmts, err := snapV1.Statements(ctx)
		require.NoError(t, err)
		require.Len(t, wantStmts, 1)
		assert.Equal(t, v1SQL, wantStmts[0].Text)

		baselineLint, err := snapV1.LintState(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1, baselineLint.Version)
		assert.Equal(t, v1SQL, baselineLint.Text)

		// Apply ChangeDocument (v2), ApplyChanges (v3), UpdateDocumentConfig, and CloseDocument.
		v2SQL := "WITH cte_v2 AS (SELECT order_id FROM orders)\nSELECT order_id FROM cte_v2"
		require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: v2SQL}}))

		// Verify snapV1 still produces exact v1 results after ChangeDocument(v2).
		lastResultID := wantSemFull.ResultID
		checkV1 := func(stage string) {
			t.Helper()

			sem, semErr := snapV1.SemanticTokensFull(ctx)
			require.NoError(t, semErr, stage)
			assert.Equal(t, wantSemFull.Data, sem.Data, stage)

			delta, deltaErr := snapV1.SemanticTokensFullDelta(ctx, lastResultID)
			require.NoError(t, deltaErr, stage)
			assert.True(t, delta.IsDelta, stage)
			assert.Empty(t, delta.Edits, stage)
			lastResultID = delta.ResultID

			h, hoverErr := snapV1.Hover(ctx, posA)
			require.NoError(t, hoverErr, stage)
			require.NotNil(t, h, stage)
			assert.Equal(t, wantHover.Contents.Value, h.Contents.Value, stage)

			comp, compErr := snapV1.Complete(ctx, v1Idx.PositionAt(len(v1SQL)))
			require.NoError(t, compErr, stage)
			require.NotNil(t, comp, stage)

			syms, symErr := snapV1.DocumentSymbols(ctx)
			require.NoError(t, symErr, stage)
			assert.Equal(t, wantSyms, syms, stage)

			stmts, stmtErr := snapV1.Statements(ctx)
			require.NoError(t, stmtErr, stage)
			assert.Equal(t, wantStmts, stmts, stage)

			ls, lsErr := snapV1.LintState(ctx)
			require.NoError(t, lsErr, stage)
			assert.Equal(t, 1, ls.Version, stage)
			assert.Equal(t, v1SQL, ls.Text, stage)
			assert.Equal(t, baselineLint.Diagnostics, ls.Diagnostics, stage)

			fixRes, fixErr := snapV1.FixAll(ctx)
			require.NoError(t, fixErr, stage)
			assert.Equal(t, 1, fixRes.Version, stage)
			assert.Equal(t, v1SQL, fixRes.Original, stage)
		}

		checkV1("after ChangeDocument(v2)")

		require.NoError(t, eng.ApplyChanges(uri, 3, []syntax.TextChange{{Text: "SELECT amount FROM orders"}}))
		checkV1("after ApplyChanges(v3)")

		disabledOpts := opts.Clone()
		disabledOpts.DiagnosticsEnabled = false
		require.NoError(t, eng.UpdateDocumentConfig(uri, &DocumentConfig{
			Store:   store,
			Options: disabledOpts,
		}))
		checkV1("after UpdateDocumentConfig")

		eng.CloseDocument(uri)
		checkV1("after CloseDocument")
	})

	t.Run("v1 snapshot with CTE, lint fix, and table stays isolated after v2", func(t *testing.T) {
		t.Parallel()

		uri := "file:///snap_rich_v1.sql"
		// "select" lowercase + trailing whitespace / safe-fixable lint or CTE symbol.
		v1SQL := "WITH base_v1 AS (SELECT order_id FROM orders)\nSELECT order_id FROM base_v1 WHERE order_id = 1 OR order_id = 2"
		require.NoError(t, eng.OpenDocument(uri, v1SQL, 1, &DocumentConfig{
			Store:   store,
			Options: opts,
		}))

		snapV1, err := eng.Snapshot(uri)
		require.NoError(t, err)

		v1Idx := syntax.NewLineIndex(v1SQL)
		posOrderID := v1Idx.PositionAt(strings.Index(v1SQL, "order_id"))

		require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: "SELECT 999 AS completely_different"}}))
		eng.CloseDocument(uri)

		// DocumentSymbols must still contain base_v1, not v2.
		syms, err := snapV1.DocumentSymbols(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, syms)
		assert.Equal(t, "base_v1", syms[0].Name)

		// Complete inside v1 FROM orders must still know orders columns.
		compPos := v1Idx.PositionAt(strings.Index(v1SQL, "order_id") + len("order_id"))
		comp, err := snapV1.Complete(ctx, compPos)
		require.NoError(t, err)
		require.NotNil(t, comp)
		foundOrderID := false
		for _, it := range comp.Items {
			if it.Label == "order_id" {
				foundOrderID = true
				break
			}
		}
		assert.True(t, foundOrderID, "expected order_id completion from v1 snapshot")

		// Hover on order_id must still resolve INT64 column from orders.
		h, err := snapV1.Hover(ctx, posOrderID)
		require.NoError(t, err)
		require.NotNil(t, h)
		assert.Contains(t, h.Contents.Value, "INT64")

		// DocumentTables must still list p.d.orders.
		tbls, err := snapV1.DocumentTables(ctx, nil)
		require.NoError(t, err)
		require.Len(t, tbls.Tables, 1)
		assert.Equal(t, "orders", tbls.Tables[0].Ref.Table)

		// DocumentTables preserves MaxDocumentExtraRefs check before ctx.Err().
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		tooMany := make([]string, MaxDocumentExtraRefs+1)
		_, err = snapV1.DocumentTables(canceledCtx, tooMany)
		require.ErrorIs(t, err, ErrTooManyExtraRefs)

		// FixAll must operate on v1SQL, not v2.
		fixRes, err := snapV1.FixAll(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1, fixRes.Version)
		assert.Equal(t, v1SQL, fixRes.Original)
	})
}

func TestTextSnapshotAfterApplyChangesIsO1WithoutAnalysis(t *testing.T) {
	t.Parallel()

	store, err := catalog.NewStore(bqconfig.DefaultLSPOptions())
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	eng := newSnapshotTestEngine(t, store, bqconfig.DefaultLSPOptions())

	// Non-open URI returns false.
	_, ok := eng.TextSnapshot("file:///missing.sql")
	assert.False(t, ok)

	uri := "file:///lazy_text_snap.sql"
	printOpts := formatter.DefaultPrintOptions()
	printOpts.KeywordStyle = formatter.LowerCase
	printOpts.IdentifierStyle = formatter.LowerCase

	require.NoError(t, eng.OpenDocument(uri, "SELECT 1 AS a", 1, &DocumentConfig{
		Store:        store,
		PrintOptions: printOpts,
	}))

	parsesBefore := eng.freshParses.Load()
	analysesBefore := eng.freshAnalyses.Load()

	v2Text := "SELECT 2 AS b,\n       3 AS c\nFROM some_table"
	require.NoError(t, eng.ApplyChanges(uri, 2, []syntax.TextChange{{Text: v2Text}}))

	// Clear lineIdx manually to verify TextSnapshot lazily rebuilds it if nil.
	entry, found := eng.lookupEntry(uri)
	require.True(t, found)
	entry.mu.Lock()
	require.Nil(t, entry.snapshot, "ApplyChanges should drop entry.snapshot")
	entry.lineIdx = nil
	entry.mu.Unlock()

	ts, ok := eng.TextSnapshot(uri)
	require.True(t, ok)
	assert.Equal(t, uri, ts.URI)
	assert.Equal(t, 2, ts.Version)
	assert.Equal(t, v2Text, ts.Text)
	require.NotNil(t, ts.LineIndex)
	assert.Equal(t, syntax.Position{Line: 1, Character: 7}, ts.LineIndex.PositionAt(strings.Index(v2Text, "3 AS c")))
	require.NotNil(t, ts.PrintOptions)
	assert.Equal(t, formatter.LowerCase, ts.PrintOptions.KeywordStyle)
	assert.Equal(t, formatter.LowerCase, ts.PrintOptions.IdentifierStyle)

	// Confirm no SQL analysis occurred and entry.snapshot is still nil.
	entry.mu.Lock()
	assert.Nil(t, entry.snapshot, "TextSnapshot must not materialize entry.snapshot")
	assert.Equal(t, ts.LineIndex, entry.lineIdx, "TextSnapshot should cache built LineIndex on entry")
	entry.mu.Unlock()

	assert.Equal(t, parsesBefore, eng.freshParses.Load(), "TextSnapshot must not trigger statement parsing")
	assert.Equal(t, analysesBefore, eng.freshAnalyses.Load(), "TextSnapshot must not trigger statement analysis")
}

func TestSnapshotHoverPostFetchRetry(t *testing.T) {
	t.Parallel()

	newGatedFixture := func(t *testing.T) (eng *Engine, store *catalog.Store, opts *bqconfig.LSPOptions, fetchStarted <-chan struct{}, releaseFetch chan struct{}) {
		t.Helper()

		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/projects/p/datasets/d/tables/events" {
				once.Do(func() { close(started) })
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"tableReference": {"projectId": "p", "datasetId": "d", "tableId": "events"},
					"schema": {"fields": [
						{"name": "event_id", "type": "INT64", "description": "Unique event identifier"},
						{"name": "user_name", "type": "STRING"}
					]}
				}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(srv.Close)

		o := bqconfig.DefaultLSPOptions()
		o.DefaultProject = "p"
		o.DefaultDataset = "d"
		o.BigQueryAPIEnabled = true
		o.CacheDir = t.TempDir()

		s, err := catalog.NewStore(
			o,
			catalog.WithRestClient(catalog.NewRestClient(
				catalog.WithBaseURL(srv.URL),
				catalog.WithHTTPClient(srv.Client()),
				catalog.WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
			)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		e := newSnapshotTestEngine(t, s, o)

		return e, s, o, started, release
	}

	v1SQL := strings.Join([]string{
		"DECLARE min_id INT64 DEFAULT 1;",
		"CREATE TEMP TABLE helper_tbl AS SELECT 1 AS tag;",
		"CREATE TEMP FUNCTION bump(n INT64) RETURNS INT64 AS (n + 1);",
		"SELECT bump(e.event_id) AS bumped, e.event_id FROM p.d.events AS e JOIN helper_tbl AS h ON e.event_id = h.tag WHERE e.event_id >= min_id;",
		"DECLARE later_var INT64 DEFAULT 2;",
	}, "\n")
	v1Idx := syntax.NewLineIndex(v1SQL)
	posEventID := v1Idx.PositionAt(strings.LastIndex(v1SQL, "e.event_id") + len("e."))

	t.Run("resolves v1 hover in-place when ChangeDocument replaces text mid-wait", func(t *testing.T) {
		t.Parallel()

		eng, store, opts, fetchStarted, releaseFetch := newGatedFixture(t)
		uri := "file:///hover_retry_changed.sql"
		require.NoError(t, eng.OpenDocument(uri, v1SQL, 1, &DocumentConfig{Store: store, Options: opts}))

		select {
		case <-fetchStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for pending table fetch to start")
		}

		snapV1, err := eng.Snapshot(uri)
		require.NoError(t, err)

		type hoverRes struct {
			h   *Hover
			err error
		}
		done := make(chan hoverRes, 1)
		go func() {
			h, hErr := snapV1.Hover(t.Context(), posEventID)
			done <- hoverRes{h: h, err: hErr}
		}()

		// Replace document with completely different v2 text while v1 hover is waiting on the fetch.
		v2SQL := "SELECT 42 AS unrelated_v2"
		require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: v2SQL}}))

		// Release the catalog fetch so snapV1.Hover wakes and runs retryHoverAfterFetch.
		close(releaseFetch)

		var res hoverRes
		select {
		case res = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for snapV1.Hover to complete")
		}

		require.NoError(t, res.err)
		require.NotNil(t, res.h, "v1 hover must resolve after fetch even when document changed to v2 mid-wait")
		assert.Contains(t, res.h.Contents.Value, "event_id")
		assert.Contains(t, res.h.Contents.Value, "INT64")
		assert.Contains(t, res.h.Contents.Value, "Unique event identifier")

		// Verify live document is still v2.
		stmtsV2, err := eng.Statements(t.Context(), uri)
		require.NoError(t, err)
		require.Len(t, stmtsV2, 1)
		assert.Equal(t, v2SQL, stmtsV2[0].Text)
	})

	t.Run("resolves v1 hover in-place when CloseDocument runs mid-wait", func(t *testing.T) {
		t.Parallel()

		eng, store, opts, fetchStarted, releaseFetch := newGatedFixture(t)
		uri := "file:///hover_retry_closed.sql"
		require.NoError(t, eng.OpenDocument(uri, v1SQL, 1, &DocumentConfig{Store: store, Options: opts}))

		select {
		case <-fetchStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for pending table fetch to start")
		}

		snapV1, err := eng.Snapshot(uri)
		require.NoError(t, err)

		type hoverRes struct {
			h   *Hover
			err error
		}
		done := make(chan hoverRes, 1)
		go func() {
			h, hErr := snapV1.Hover(t.Context(), posEventID)
			done <- hoverRes{h: h, err: hErr}
		}()

		eng.CloseDocument(uri)
		close(releaseFetch)

		var res hoverRes
		select {
		case res = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for snapV1.Hover after close")
		}

		require.NoError(t, res.err)
		require.NotNil(t, res.h, "v1 hover must resolve after fetch even when document closed mid-wait")
		assert.Contains(t, res.h.Contents.Value, "event_id")
		assert.Contains(t, res.h.Contents.Value, "INT64")
	})

	t.Run("refreshes entry snapshot when document stays unchanged during wait", func(t *testing.T) {
		t.Parallel()

		eng, store, opts, fetchStarted, releaseFetch := newGatedFixture(t)
		uri := "file:///hover_retry_unchanged.sql"
		require.NoError(t, eng.OpenDocument(uri, v1SQL, 1, &DocumentConfig{Store: store, Options: opts}))

		select {
		case <-fetchStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for pending table fetch to start")
		}

		snapV1, err := eng.Snapshot(uri)
		require.NoError(t, err)

		type hoverRes struct {
			h   *Hover
			err error
		}
		done := make(chan hoverRes, 1)
		go func() {
			h, hErr := snapV1.Hover(t.Context(), posEventID)
			done <- hoverRes{h: h, err: hErr}
		}()

		close(releaseFetch)

		var res hoverRes
		select {
		case res = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for snapV1.Hover on unchanged doc")
		}

		require.NoError(t, res.err)
		require.NotNil(t, res.h)
		assert.Contains(t, res.h.Contents.Value, "event_id")
		assert.Contains(t, res.h.Contents.Value, "INT64")

		// Verify entry.snapshot was refreshed and now has resolved statements.
		entry, ok := eng.lookupEntry(uri)
		require.True(t, ok)
		entry.mu.Lock()
		refreshed := entry.snapshot
		entry.mu.Unlock()
		require.NotNil(t, refreshed)
		assert.NotSame(t, snapV1.snap, refreshed, "unchanged hover retry should refresh entry.snapshot")
		assert.False(t, refreshed.HasPendingTables)
	})
}

func TestUnchangedStatementSharesResultsAcrossShift(t *testing.T) {
	eng := newBranchTestEngine(t)
	const uri = "file:///shared.sql"
	const text = "SELECT 1;\nSELECT 2;"
	require.NoError(t, eng.OpenDocument(uri, text, 1, nil))
	first, err := eng.Snapshot(uri)
	require.NoError(t, err)
	require.Len(t, first.snap.Statements, 2)
	old := first.snap.Statements[1]
	original := old.OrigSpan
	pos := syntax.Position{Character: 8}
	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Range: &syntax.Range{Start: pos, End: pos}, Text: "0"}}))
	next, err := eng.Snapshot(uri)
	require.NoError(t, err)
	require.Len(t, next.snap.Statements, 2)
	shifted := next.snap.Statements[1]
	assert.Same(t, old.statementData, shifted.statementData)
	assert.NotSame(t, first.snap.Statements[0].statementData, next.snap.Statements[0].statementData)
	assert.Equal(t, original, old.OrigSpan)
	assert.Equal(t, syntax.ByteSpan{Start: original.Start + 1, End: original.End + 1}, shifted.OrigSpan)
	assert.Equal(t, old.SQL, next.snap.Text[shifted.OrigSpan.Start:shifted.OrigSpan.End])
}

func TestRepairedHoverPreservesSnapshotStatement(t *testing.T) {
	eng := newBranchTestEngine(t)
	const uri = "file:///incomplete.sql"
	const text = "SELECT ABS(1"
	require.NoError(t, eng.OpenDocument(uri, text, 1, nil))
	snapshot, err := eng.Snapshot(uri)
	require.NoError(t, err)
	require.Len(t, snapshot.snap.Statements, 1)
	st := snapshot.snap.Statements[0]
	require.Error(t, st.ParseErr)
	require.Nil(t, st.FlatAST)
	tok, _, ok := syntax.TokenAt(snapshot.snap.Tokens, 7)
	require.True(t, ok)
	require.NotNil(t, eng.hoverFromRepairedFlatAST(snapshot.snap, st, tok, 7))
	assert.Equal(t, text, st.SQL)
	assert.Nil(t, st.FlatAST)
}
