package lsp

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

// TestDidSavePreservesVersionAndContentGenRejectsStaleFixes checks C8-lsp:
// applySavedTextIfChanged must keep the client-authoritative doc.version
// unchanged while advancing contentGen so stale T_save quick-fix offsets can
// never splice into a later edit at the same LSP version.
func TestDidSavePreservesVersionAndContentGenRejectsStaleFixes(t *testing.T) {
	t.Parallel()

	srv, err := NewServer(ServerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	srv.stateMu.Lock()
	srv.lifecycle = stateInitialized
	srv.stateMu.Unlock()
	srv.clientFeatures.Store(&clientFeatures{
		diagData:        true,
		diagVersion:     true,
		actionLiterals:  true,
		documentChanges: true,
	})

	tr := NewTransport(bytes.NewReader(nil), io.Discard)
	const uri = "file:///c8_didsave_gen.sql"

	srv.handleDidOpen(t.Context(), tr, mustMarshalParams(t, DidOpenTextDocumentParams{
		TextDocument: TextDocumentItem{
			URI:        uri,
			LanguageID: "sql",
			Version:    1,
			Text:       "SELECT COUNT(1) AS n FROM t\n",
		},
	}))

	srv.docsMu.RLock()
	vOpen := srv.docs[uri].version
	genOpen := srv.docs[uri].contentGen
	srv.docsMu.RUnlock()
	assert.Equal(t, 1, vOpen)
	assert.NotZero(t, genOpen)

	// didSave with updated text must NOT fabricate version 2, and MUST advance contentGen.
	savedText := "-- header added on save\nSELECT COUNT(1) AS n FROM t\n"
	synced, reopened := srv.applySavedText(t.Context(), tr, uri, &savedText)
	require.True(t, synced)
	require.False(t, reopened)

	srv.docsMu.RLock()
	vAfterSave := srv.docs[uri].version
	genAfterSave := srv.docs[uri].contentGen
	srv.docsMu.RUnlock()
	assert.Equal(t, 1, vAfterSave, "didSave must keep client-authoritative doc.version")
	assert.Greater(t, genAfterSave, genOpen, "didSave text change must advance contentGen")

	saveState, err := srv.engine.LintState(t.Context(), uri)
	require.NoError(t, err)
	assert.Equal(t, 1, saveState.Version)
	assert.Equal(t, genAfterSave, saveState.ContentGen)

	saveDiags := toLSPDiagnostics(saveState.Diagnostics, saveState.Version, saveState.ContentGen, srv.features())
	require.NotEmpty(t, saveDiags)
	var saveData DiagnosticFixData
	require.NoError(t, json.Unmarshal(saveDiags[0].Data, &saveData))
	assert.Equal(t, 1, saveData.DocVersion)
	assert.Equal(t, genAfterSave, saveData.ContentGen)

	// Simulate another text change at the same LSP version 1 (e.g. second edit/save)
	// shifting byte offsets. Stale T_save DiagnosticFixData must NOT be trusted.
	const movedText = "SELECT COUNT(1) AS n FROM t\n"
	require.NoError(t, srv.engine.ChangeDocument(uri, 1, []syntax.TextChange{{Text: movedText}}))
	genAfterMove, ok := srv.engine.DocumentContentGen(uri)
	require.True(t, ok)
	assert.Greater(t, genAfterMove, genAfterSave)

	movedState, err := srv.engine.LintState(t.Context(), uri)
	require.NoError(t, err)
	assert.Equal(t, 1, movedState.Version)
	assert.Equal(t, genAfterMove, movedState.ContentGen)

	// Craft a stale client diagnostic echoing T_save's Data (with byte offsets from savedText)
	// against movedState (same Version 1, newer ContentGen).
	staleCD := clientDiagnostic{
		Range: saveDiags[0].Range,
		Code:  saveData.Code,
		Data:  saveDiags[0].Data,
	}
	fixes, found := resolveDiagFixes(staleCD, movedState, Range{
		Start: Position{Line: 0, Character: 0},
		End:   Position{Line: 0, Character: 25},
	})
	require.True(t, found)
	require.NotEmpty(t, fixes.fixes)
	// The resolved edit must use movedState's offsets (not T_save's shifted offsets).
	assert.NotEqual(t, saveData.Fixes[0].Edits[0].Start, fixes.fixes[0].Edits[0].Start,
		"stale T_save offsets must not be trusted when contentGen changed at same DocVersion")
}

// TestAsyncCodeActionAndResolveRejectStaleUnversionedEdits checks M14-lsp:
// when !f.documentChanges, async codeAction and codeAction/resolve must verify
// data.DocVersion/contentGen and s.isDocAtVersion before returning unversioned
// WorkspaceEdit.Changes.
func TestAsyncCodeActionAndResolveRejectStaleUnversionedEdits(t *testing.T) {
	t.Parallel()

	caps := ClientCapabilities{
		TextDocument: &TextDocumentClientCapabilities{
			CodeAction: &CodeActionClientCapabilities{
				CodeActionLiteralSupport: &CodeActionLiteralSupport{},
				ResolveSupport: &CodeActionResolveSupport{
					Properties: []string{"edit"},
				},
			},
			PublishDiagnostics: &PublishDiagnosticsClientCapabilities{
				DataSupport: true,
			},
		},
		// Workspace.WorkspaceEdit.DocumentChanges intentionally false.
	}

	srv, wsDir, tr := newSnapshotTestServer(t, caps, 0)
	uri := pathToFileURI(filepath.Join(wsDir, "unversioned.sql"))
	openDocSync(t, srv, tr, uri, "SELECT COUNT(1) AS n FROM t\n")

	lintState, err := srv.engine.LintState(t.Context(), uri)
	require.NoError(t, err)
	var rawDiags []json.RawMessage
	for _, d := range toLSPDiagnostics(lintState.Diagnostics, lintState.Version, lintState.ContentGen, srv.features()) {
		rawDiags = append(rawDiags, mustMarshalParams(t, d))
	}
	require.NotEmpty(t, rawDiags)

	// 1. Prepare codeAction and codeAction/resolve at v1, then advance doc to v2
	// before executing the async workers -> both must return empty unversioned edits.
	runCA, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
		Method: "textDocument/codeAction",
		Params: mustMarshalParams(t, CodeActionParams{
			TextDocument: TextDocumentIdentifier{URI: uri},
			Range:        Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 28}},
			Context: CodeActionContext{
				Diagnostics: rawDiags,
				Only:        []string{CodeActionKindQuickFix},
			},
		}),
	})
	require.Nil(t, rpcErr)

	runResolve, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
		Method: "codeAction/resolve",
		Params: mustMarshalParams(t, CodeAction{
			Title: fixAllTitle,
			Kind:  CodeActionKindSourceFixAllBQPLS,
			Data:  encodeFixAllData(uri, lintState.Version, lintState.ContentGen),
		}),
	})
	require.Nil(t, rpcErr)

	// Mutate document to v2 after prepare, before worker runs.
	srv.handleDidChangeParams(t.Context(), tr, &DidChangeTextDocumentParams{
		TextDocument: VersionedTextDocumentIdentifier{URI: uri, Version: 2},
		ContentChanges: []TextDocumentContentChangeEvent{{
			Text: "-- shifted\nSELECT COUNT(1) AS n FROM t\n",
		}},
	})

	caRes, rpcErr := runCA(t.Context(), tr)
	require.Nil(t, rpcErr)
	actions, ok := caRes.([]CodeAction)
	require.True(t, ok)
	assert.Empty(t, actions, "stale async codeAction must not emit unversioned WorkspaceEdit.Changes")

	resResolved, rpcErr := runResolve(t.Context(), tr)
	require.Nil(t, rpcErr)
	resolvedAction, ok := resResolved.(CodeAction)
	require.True(t, ok)
	assert.True(t, isEmptyWorkspaceEdit(resolvedAction.Edit),
		"stale async codeAction/resolve must not emit unversioned WorkspaceEdit.Changes")

	// 2. Preparing codeAction/resolve with stale v1 Data while doc is already at v2
	// must also reject immediately when !f.documentChanges.
	runStaleResolve, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
		Method: "codeAction/resolve",
		Params: mustMarshalParams(t, CodeAction{
			Title: fixAllTitle,
			Kind:  CodeActionKindSourceFixAllBQPLS,
			Data:  encodeFixAllData(uri, 1, lintState.ContentGen),
		}),
	})
	require.Nil(t, rpcErr)
	resStale, rpcErr := runStaleResolve(t.Context(), tr)
	require.Nil(t, rpcErr)
	staleAction, ok := resStale.(CodeAction)
	require.True(t, ok)
	assert.True(t, isEmptyWorkspaceEdit(staleAction.Edit),
		"codeAction/resolve with stale DocVersion must return empty edit when !documentChanges")
}

// TestMinimalReplacementBoundsPreservesCRLFAndUTF8InNewText checks M14-lsp.
func TestMinimalReplacementBoundsPreservesCRLFAndUTF8InNewText(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		oldText string
		newText string
	}{
		{name: "prefix CRLF in newText", oldText: "a\rX", newText: "a\r\n"},
		{name: "suffix CRLF in newText", oldText: "X\n", newText: "\r\n"},
		{name: "suffix CRLF in both", oldText: "a\r\nb\r\n", newText: "a\r\nc\r\n"},
		{name: "UTF-8 suffix boundary in newText", oldText: "SELECT 'x€'", newText: "SELECT 'y€'"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			start, oldEnd, newEnd := minimalReplacementBounds(tc.oldText, tc.newText)
			assert.False(t, splitsCRLF(tc.oldText, start))
			assert.False(t, splitsCRLF(tc.newText, start))
			assert.False(t, splitsCRLF(tc.oldText, oldEnd))
			assert.False(t, splitsCRLF(tc.newText, newEnd))
			assert.False(t, splitsRune(tc.oldText, start))
			assert.False(t, splitsRune(tc.newText, start))
			assert.False(t, splitsRune(tc.oldText, oldEnd))
			assert.False(t, splitsRune(tc.newText, newEnd))
			assert.True(t, utf8.ValidString(tc.newText[start:newEnd]))

			rebuilt := tc.oldText[:start] + tc.newText[start:newEnd] + tc.oldText[oldEnd:]
			assert.Equal(t, tc.newText, rebuilt)
		})
	}
}

// TestPublishDocCostStampsVersionAndChecksCostKey checks M14-lsp.
func TestPublishDocCostStampsVersionAndChecksCostKey(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.CostEstimationEnabled = true
	opts.CostStatusBarEnabled = true

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	bytesVal := catalog.FlexInt64(1 << 20)
	store.PutTable(&catalog.TableMeta{
		Ref:      catalog.TableRef{Project: "p", Dataset: "d", Table: "events"},
		Type:     catalog.TableTypeTable,
		NumBytes: &bytesVal,
		Schema:   []catalog.ColumnMeta{{Name: "id", Type: "INT64"}},
	})

	srv, err := NewServer(ServerOptions{Store: store, DefaultLSPOptions: opts})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	const uri = "file:///cost_key_check.sql"
	require.NoError(t, srv.engine.OpenDocument(uri, "SELECT id FROM events\n", 4, &analysis.DocumentConfig{
		Store:   store,
		Options: opts,
	}))
	gen, ok := srv.engine.DocumentContentGen(uri)
	require.True(t, ok)

	srv.docsMu.Lock()
	srv.docs[uri] = &openDocState{
		uri:                  uri,
		version:              4,
		contentGen:           gen,
		costKey:              "key-a",
		costStatusBarEnabled: true,
	}
	srv.docsMu.Unlock()

	assert.True(t, srv.isDocCostStateCurrent(uri, 4, gen, "key-a", true))
	assert.False(t, srv.isDocCostStateCurrent(uri, 4, gen, "key-b", true), "costKey change must invalidate current state")
	assert.False(t, srv.isDocCostStateCurrent(uri, 4, gen+1, "key-a", true), "contentGen change must invalidate current state")

	var out bytes.Buffer
	tr := NewTransport(bytes.NewReader(nil), &out)
	srv.publishDocCost(t.Context(), tr, uri)

	readerTr := NewTransport(&out, io.Discard)
	frame, err := readerTr.ReadFrame()
	require.NoError(t, err)
	msg, _, rpcErr := DecodeRPCMessage(frame)
	require.Nil(t, rpcErr)
	assert.Equal(t, queryCostNotificationMethod, msg.Method)

	var summary analysis.DocumentCostSummary
	require.NoError(t, json.Unmarshal(msg.Params, &summary))
	assert.Equal(t, 4, summary.Version)
}

// TestDidSaveConfigReloadDoesNotDoublePublishDiagnostics checks M14-lsp:
// pull-refresh notifications (semanticTokens/refresh, codeLens/refresh) are
// decoupled from refreshOpenDocDiagnostics so didSave / reloadAllOpenDocs do
// not publish diagnostics and cost twice.
func TestDidSaveConfigReloadDoesNotDoublePublishDiagnostics(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	cfgDir := filepath.Join(wsDir, ".bqlang")
	require.NoError(t, os.MkdirAll(cfgDir, 0o755))
	cfgPath := filepath.Join(cfgDir, "config.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("[cost]\nprice_per_tib = 6.25\n"), 0o600))

	sqlPath := filepath.Join(wsDir, "query.sql")
	const sql = "SELECT COUNT(1) AS n FROM t\n"
	require.NoError(t, os.WriteFile(sqlPath, []byte(sql), 0o600))

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.CostEstimationEnabled = true
	opts.CostStatusBarEnabled = true

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	bytesVal := catalog.FlexInt64(1 << 20)
	store.PutTable(&catalog.TableMeta{
		Ref:      catalog.TableRef{Project: "p", Dataset: "d", Table: "t"},
		Type:     catalog.TableTypeTable,
		NumBytes: &bytesVal,
		Schema:   []catalog.ColumnMeta{{Name: "id", Type: "INT64"}},
	})

	srv, err := NewServer(ServerOptions{ConfigPath: cfgPath, Store: store, DefaultLSPOptions: opts})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	srv.stateMu.Lock()
	srv.lifecycle = stateInitialized
	srv.stateMu.Unlock()
	srv.refreshSupport.Store(true)
	srv.codeLensRefreshSupport.Store(true)

	var out bytes.Buffer
	tr := NewTransport(bytes.NewReader(nil), &out)

	uri := pathToFileURI(sqlPath)
	srv.handleDidOpen(t.Context(), tr, mustMarshalParams(t, DidOpenTextDocumentParams{
		TextDocument: TextDocumentItem{URI: uri, LanguageID: "sql", Version: 1, Text: sql},
	}))
	out.Reset()

	// Drain any stale signal on refreshCh / pullRefreshCh.
	select {
	case <-srv.refreshCh:
	default:
	}
	select {
	case <-srv.pullRefreshCh:
	default:
	}

	// Update config and run reloadAllOpenDocs: diagnostics & cost publish once,
	// pullRefreshCh is signaled, and refreshCh (which republishes diagnostics) is NOT.
	require.NoError(t, os.WriteFile(cfgPath, []byte("[cost]\nprice_per_tib = 7.5\n"), 0o600))
	srv.reloadAllOpenDocs(t.Context(), tr)

	// Verify pullRefreshCh was signaled and refreshCh was NOT signaled.
	select {
	case <-srv.pullRefreshCh:
	case <-time.After(time.Second):
		t.Fatal("expected pullRefreshCh to be signaled on reloadAllOpenDocs")
	}
	select {
	case <-srv.refreshCh:
		t.Fatal("reloadAllOpenDocs must not signal refreshCh (would double-publish diagnostics & cost)")
	default:
	}

	// Count emitted notifications: exactly 1 publishDiagnostics and 1 queryCost.
	readerTr := NewTransport(&out, io.Discard)
	diagCount := 0
	costCount := 0
	for {
		frame, rErr := readerTr.ReadFrame()
		if rErr != nil {
			break
		}
		msg, _, rpcErr := DecodeRPCMessage(frame)
		require.Nil(t, rpcErr)
		switch msg.Method {
		case "textDocument/publishDiagnostics":
			diagCount++
		case queryCostNotificationMethod:
			costCount++
		}
	}
	assert.Equal(t, 1, diagCount, "reloadAllOpenDocs must publish diagnostics exactly once")
	assert.Equal(t, 1, costCount, "reloadAllOpenDocs must publish cost exactly once")
}

// TestBoundedPushSyncAndMergeDidChangeParams checks M14-lsp queue & coalesce bounds
// (with control just at the limit and bound just past the limit per CLAUDE.md).
func TestBoundedPushSyncAndMergeDidChangeParams(t *testing.T) {
	t.Parallel()

	// 1. PushSync bound + control.
	q := newBoundedCommandQueueWithSyncLimit(1, 3)
	for i := range 3 {
		res := q.PushSync(queuedMessage{
			msg:  RPCMessage{Method: methodDidSave},
			kind: MessageKindNotification,
		})
		assert.Equal(t, queuePushed, res, "control: item %d within maxSyncLen must succeed", i)
	}
	assert.Equal(t, queueFull, q.PushSync(queuedMessage{
		msg:  RPCMessage{Method: methodDidSave},
		kind: MessageKindNotification,
	}), "bound: item past maxSyncLen must return queueFull")

	// 2. mergeDidChangeParams count bound + control.
	rng := &Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 0}}
	dst := &DidChangeTextDocumentParams{
		TextDocument:   VersionedTextDocumentIdentifier{URI: "file:///a.sql", Version: 1},
		ContentChanges: make([]TextDocumentContentChangeEvent, maxCoalescedDidChanges-1),
	}
	for i := range dst.ContentChanges {
		dst.ContentChanges[i] = TextDocumentContentChangeEvent{Range: rng, Text: "a"}
	}
	// Control: reaching exactly maxCoalescedDidChanges succeeds.
	assert.True(t, mergeDidChangeParams(dst, &DidChangeTextDocumentParams{
		TextDocument:   VersionedTextDocumentIdentifier{URI: "file:///a.sql", Version: 2},
		ContentChanges: []TextDocumentContentChangeEvent{{Range: rng, Text: "b"}},
	}))
	assert.Len(t, dst.ContentChanges, maxCoalescedDidChanges)
	assert.Equal(t, 2, dst.TextDocument.Version)

	// Bound: exceeding maxCoalescedDidChanges returns false and leaves dst intact.
	assert.False(t, mergeDidChangeParams(dst, &DidChangeTextDocumentParams{
		TextDocument:   VersionedTextDocumentIdentifier{URI: "file:///a.sql", Version: 3},
		ContentChanges: []TextDocumentContentChangeEvent{{Range: rng, Text: "c"}},
	}))
	assert.Len(t, dst.ContentChanges, maxCoalescedDidChanges)
	assert.Equal(t, 2, dst.TextDocument.Version)

	// Full-document replacement resets the coalesced slice cleanly.
	assert.True(t, mergeDidChangeParams(dst, &DidChangeTextDocumentParams{
		TextDocument:   VersionedTextDocumentIdentifier{URI: "file:///a.sql", Version: 4},
		ContentChanges: []TextDocumentContentChangeEvent{{Text: "SELECT 1"}},
	}))
	assert.Len(t, dst.ContentChanges, 1)
	assert.Equal(t, 4, dst.TextDocument.Version)

	// 3. mergeDidChangeParams byte cap bound + control.
	half := strings.Repeat("x", maxCoalescedDidChangeBytes/2)
	byteDst := &DidChangeTextDocumentParams{
		TextDocument:   VersionedTextDocumentIdentifier{URI: "file:///b.sql", Version: 1},
		ContentChanges: []TextDocumentContentChangeEvent{{Range: rng, Text: half}},
	}
	assert.True(t, mergeDidChangeParams(byteDst, &DidChangeTextDocumentParams{
		TextDocument:   VersionedTextDocumentIdentifier{URI: "file:///b.sql", Version: 2},
		ContentChanges: []TextDocumentContentChangeEvent{{Range: rng, Text: half}},
	}), "control: exact maxCoalescedDidChangeBytes succeeds")
	assert.False(t, mergeDidChangeParams(byteDst, &DidChangeTextDocumentParams{
		TextDocument:   VersionedTextDocumentIdentifier{URI: "file:///b.sql", Version: 3},
		ContentChanges: []TextDocumentContentChangeEvent{{Range: rng, Text: "y"}},
	}), "bound: exceeding maxCoalescedDidChangeBytes returns false")
}
