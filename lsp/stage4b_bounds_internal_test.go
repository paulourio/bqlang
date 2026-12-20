package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

// TestCommandQueueBoundsAndO1DidChangeTracking checks QB4/QA5: commandQueue
// enforces its cap, maintains O(1) per-URI didChange counts across Push/Pop/Drain,
// warns on dropped notifications, and replies with an error naming the cap on
// rejected requests.
func TestCommandQueueBoundsAndO1DidChangeTracking(t *testing.T) {
	t.Parallel()

	q := newBoundedCommandQueue(3)
	assert.False(t, q.hasPendingDidChange("file:///a.sql"))

	assert.Equal(t, queuePushed, q.Push(queuedMessage{uri: "file:///a.sql"}))
	assert.Equal(t, queuePushed, q.Push(queuedMessage{uri: "file:///a.sql"}))
	assert.Equal(t, queuePushed, q.Push(queuedMessage{uri: "file:///b.sql"}))
	assert.True(t, q.hasPendingDidChange("file:///a.sql"))
	assert.True(t, q.hasPendingDidChange("file:///b.sql"))

	// 4th push hits the cap of 3.
	assert.Equal(t, queueFull, q.Push(queuedMessage{uri: "file:///c.sql"}))
	assert.False(t, q.hasPendingDidChange("file:///c.sql"))

	// Popping one a.sql keeps a.sql pending; popping the second clears it.
	_, ok := q.Pop()
	require.True(t, ok)
	assert.True(t, q.hasPendingDidChange("file:///a.sql"))

	_, ok = q.Pop()
	require.True(t, ok)
	assert.False(t, q.hasPendingDidChange("file:///a.sql"))
	assert.True(t, q.hasPendingDidChange("file:///b.sql"))

	// DrainAndClose clears remaining entries and didChange counts.
	rem := q.DrainAndClose()
	assert.Len(t, rem, 1)
	assert.False(t, q.hasPendingDidChange("file:///b.sql"))
	assert.Equal(t, queueClosed, q.Push(queuedMessage{uri: "file:///a.sql"}))

	// End-to-end routeInboundMessage overflow behavior for notification + request.
	var logBuf lockedBuffer
	srv, err := NewServer(ServerOptions{
		Logger: slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	var wireOut lockedBuffer
	tr := NewTransport(bytes.NewReader(nil), &wireOut)
	smallQ := newBoundedCommandQueue(1)

	// Fill the 1 slot with a non-sync notification.
	srv.routeInboundMessage(t.Context(), tr, smallQ, RPCMessage{
		JSONRPC: "2.0",
		Method:  "workspace/didChangeWatchedFiles",
	}, MessageKindNotification, func() {}, func() {})

	// Overflow with a non-sync notification: dropped with warning naming the cap.
	srv.routeInboundMessage(t.Context(), tr, smallQ, RPCMessage{
		JSONRPC: "2.0",
		Method:  "workspace/didChangeWatchedFiles",
	}, MessageKindNotification, func() {}, func() {})

	// Overflow with a request: rejected with JSON-RPC error naming the cap.
	srv.routeInboundMessage(t.Context(), tr, smallQ, RPCMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage("99"),
		Method:  "textDocument/hover",
	}, MessageKindRequest, func() {}, func() {})

	smallQ.Close()

	assert.Contains(t, string(logBuf.Bytes()), "limit=1")

	reader := NewTransport(bytes.NewReader(wireOut.Bytes()), io.Discard)
	frame, readErr := reader.ReadFrame()
	require.NoError(t, readErr)

	var resp RPCMessage
	require.NoError(t, json.Unmarshal(frame, &resp))
	require.NotNil(t, resp.Error)
	assert.Equal(t, ErrCodeInternalError, resp.Error.Code)
	assert.Contains(t, resp.Error.Message, "limit 1")

	// Rejected request must not leak an inflight entry.
	srv.inflightMu.Lock()
	assert.Empty(t, srv.inflight)
	srv.inflightMu.Unlock()
}

// TestServerWarnedEntriesCap checks QB4/QA8: Server.warned stays bounded by
// maxWarnedEntries and deduplicates entries below the cap.
func TestServerWarnedEntriesCap(t *testing.T) {
	t.Parallel()

	var (
		logCount atomic.Int32
		logBuf   lockedBuffer
	)
	handler := slog.NewTextHandler(&logBuf, &slog.HandlerOptions{
		Level: slog.LevelWarn,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.MessageKey {
				logCount.Add(1)
			}

			return a
		},
	})

	srv, err := NewServer(ServerOptions{Logger: slog.New(handler)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	// Fill up to maxWarnedEntries; duplicates must not log twice.
	warnings := make([]string, maxWarnedEntries)
	for i := range warnings {
		warnings[i] = fmt.Sprintf("warn-%d", i)
	}
	srv.logConfigWarnings(t.Context(), warnings)
	assert.Equal(t, int32(maxWarnedEntries), logCount.Load())

	srv.logConfigWarnings(t.Context(), []string{"warn-0", "warn-1"})
	assert.Equal(t, int32(maxWarnedEntries), logCount.Load(), "duplicates under cap stay deduplicated")

	srv.warnedMu.Lock()
	assert.Len(t, srv.warned, maxWarnedEntries)
	srv.warnedMu.Unlock()

	// Exceeding maxWarnedEntries clears and stays bounded <= maxWarnedEntries.
	srv.logConfigWarnings(t.Context(), []string{"warn-overflow"})
	assert.Equal(t, int32(maxWarnedEntries+1), logCount.Load())

	srv.warnedMu.Lock()
	assert.LessOrEqual(t, len(srv.warned), maxWarnedEntries)
	assert.True(t, srv.warned["warn-overflow"])
	srv.warnedMu.Unlock()
}

// TestServerRequestSemaphoreBoundsConcurrency checks QB4: dispatchRequestItem
// gates concurrent feature-request workers via reqSem and cancels waiting
// requests immediately when $/cancelRequest arrives.
func TestServerRequestSemaphoreBoundsConcurrency(t *testing.T) {
	t.Parallel()

	srv, err := NewServer(ServerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	_, initErr := srv.handleInitialize(t.Context(), nil)
	require.Nil(t, initErr)

	// Narrow semaphore to 2 slots and pre-fill both slots to prove a queued
	// request blocks on the semaphore and responds cleanly to cancellation.
	srv.reqSem = make(chan struct{}, 2)
	srv.reqSem <- struct{}{}
	srv.reqSem <- struct{}{}

	var wireOut lockedBuffer
	tr := NewTransport(bytes.NewReader(nil), &wireOut)

	reqCtx, reqCancel := context.WithCancelCause(t.Context())
	srv.registerInflight("n:42", reqCancel)

	var workerWG sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.dispatchRequestItem(t.Context(), tr, queuedMessage{
			kind:      MessageKindRequest,
			msg:       RPCMessage{JSONRPC: "2.0", ID: json.RawMessage("42"), Method: "textDocument/hover"},
			idKey:     "n:42",
			reqCtx:    reqCtx,
			reqCancel: reqCancel,
		}, &workerWG, func() {})
	}()

	// Cancel while blocked on full semaphore.
	time.Sleep(15 * time.Millisecond)
	srv.cancelInflight("n:42", errCancelledByClient)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatchRequestItem did not unblock on client cancel while waiting on reqSem")
	}

	// Release pre-filled slots.
	<-srv.reqSem
	<-srv.reqSem
	workerWG.Wait()

	reader := NewTransport(bytes.NewReader(wireOut.Bytes()), io.Discard)
	frame, readErr := reader.ReadFrame()
	require.NoError(t, readErr)

	var resp RPCMessage
	require.NoError(t, json.Unmarshal(frame, &resp))
	require.NotNil(t, resp.Error)
	assert.Equal(t, ErrCodeRequestCancelled, resp.Error.Code)
}

// TestServerBackgroundWatchersAndDryRunTimersCloseCleanly checks QB8:
// registerConfigWatchers and scheduleDryRun callbacks are tracked on WaitGroups
// so Close() cancels and waits for them cleanly without leaking or racing.
func TestServerBackgroundWatchersAndDryRunTimersCloseCleanly(t *testing.T) {
	t.Parallel()

	srv, err := NewServer(ServerOptions{})
	require.NoError(t, err)

	_, initErr := srv.handleInitialize(t.Context(), json.RawMessage(`{
		"capabilities": {"workspace": {"didChangeWatchedFiles": {"dynamicRegistration": true}}}
	}`))
	require.Nil(t, initErr)

	// Start a watcher registration against a transport whose client never replies.
	var out lockedBuffer
	tr := NewTransport(bytes.NewReader(nil), &out)
	srv.registerConfigWatchers(t.Context(), tr)

	// Schedule both an imminent and a distant debounced dry-run timer.
	srv.docsMu.Lock()
	srv.docs["untitled:t1.sql"] = &openDocState{uri: "untitled:t1.sql", costDryRunDebounceMs: 5}
	srv.docs["untitled:t2.sql"] = &openDocState{uri: "untitled:t2.sql", costDryRunDebounceMs: 60000}
	srv.docsMu.Unlock()

	srv.scheduleDryRun("untitled:t1.sql", false)
	srv.scheduleDryRun("untitled:t2.sql", false)
	srv.armSemanticRecheckTimer("untitled:t2.sql", 1, 1, 60, nil, nil)
	time.Sleep(15 * time.Millisecond)

	// Close must cancel pending watcher registration and timers and return promptly.
	closed := make(chan error, 1)
	go func() {
		closed <- srv.Close()
	}()

	select {
	case closeErr := <-closed:
		require.NoError(t, closeErr)
	case <-time.After(2 * time.Second):
		t.Fatal("Server.Close blocked waiting on background watcher or dry-run timer")
	}

	srv.recheckTimersMu.Lock()
	assert.True(t, srv.recheckTimersClosed)
	assert.Empty(t, srv.recheckTimers)
	srv.recheckTimersMu.Unlock()
}

// TestGetOrCreateStoreDeduplicatesOutsideStoresMu checks QB8: concurrent
// getOrCreateStore calls for the same config key share one created store and
// construct stores outside storesMu.
func TestGetOrCreateStoreDeduplicatesOutsideStoresMu(t *testing.T) {
	t.Parallel()

	srv, err := NewServer(ServerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "concurrent-proj"
	opts.CacheDir = t.TempDir()
	opts.BigQueryAPIEnabled = false

	const callers = 8
	results := make([]*catalog.Store, callers)
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := range callers {
		wg.Go(func() {
			<-start
			results[i] = srv.getOrCreateStore(t.Context(), opts)
		})
	}

	close(start)
	wg.Wait()

	require.NotNil(t, results[0])
	for i := 1; i < callers; i++ {
		assert.Same(t, results[0], results[i], "caller %d must share the deduplicated store", i)
	}

	srv.storesMu.Lock()
	assert.Empty(t, srv.storeCreating)
	assert.Len(t, srv.ownedStores, 2, "initial default store + 1 deduplicated override store")
	srv.storesMu.Unlock()
}

// TestDocumentSyncNotificationsNeverDroppedAndCoalesce checks CRIT-03(b):
// document sync notifications (didOpen, didChange, didSave, didClose) are never
// dropped when commandQueue reaches maxLen, and adjacent didChange messages for
// the same URI coalesce in place while preserving exact incremental edit order.
func TestDocumentSyncNotificationsNeverDroppedAndCoalesce(t *testing.T) {
	t.Parallel()

	srv, err := NewServer(ServerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	srv.stateMu.Lock()
	srv.lifecycle = stateInitialized
	srv.stateMu.Unlock()

	tr := NewTransport(bytes.NewReader(nil), io.Discard)
	smallQ := newBoundedCommandQueue(1)

	const uri = "file:///sync_never_dropped.sql"

	mustMarshal := func(v any) json.RawMessage {
		raw, mErr := json.Marshal(v)
		require.NoError(t, mErr)
		return raw
	}

	// Fill the 1-slot cap with a non-sync notification first.
	srv.routeInboundMessage(t.Context(), tr, smallQ, RPCMessage{
		JSONRPC: "2.0",
		Method:  "workspace/didChangeWatchedFiles",
	}, MessageKindNotification, func() {}, func() {})

	// Enqueue didOpen, three incremental didChanges (appending "1", " + 2", " + 3"),
	// and didSave while the queue is already at its cap of 1.
	srv.routeInboundMessage(t.Context(), tr, smallQ, RPCMessage{
		JSONRPC: "2.0",
		Method:  "textDocument/didOpen",
		Params: mustMarshal(DidOpenTextDocumentParams{
			TextDocument: TextDocumentItem{URI: uri, LanguageID: "sql", Version: 1, Text: "SELECT "},
		}),
	}, MessageKindNotification, func() {}, func() {})

	incChanges := []struct {
		version int
		col     int
		text    string
	}{
		{2, 7, "1"},
		{3, 8, " + 2"},
		{4, 12, " + 3"},
	}
	for _, tc := range incChanges {
		srv.routeInboundMessage(t.Context(), tr, smallQ, RPCMessage{
			JSONRPC: "2.0",
			Method:  "textDocument/didChange",
			Params: mustMarshal(DidChangeTextDocumentParams{
				TextDocument: VersionedTextDocumentIdentifier{URI: uri, Version: tc.version},
				ContentChanges: []TextDocumentContentChangeEvent{{
					Range: &Range{
						Start: Position{Line: 0, Character: tc.col},
						End:   Position{Line: 0, Character: tc.col},
					},
					Text: tc.text,
				}},
			}),
		}, MessageKindNotification, func() {}, func() {})
	}

	srv.routeInboundMessage(t.Context(), tr, smallQ, RPCMessage{
		JSONRPC: "2.0",
		Method:  "textDocument/didSave",
		Params: mustMarshal(DidSaveTextDocumentParams{
			TextDocument: TextDocumentIdentifier{URI: uri},
		}),
	}, MessageKindNotification, func() {}, func() {})

	// The three adjacent didChanges must have coalesced into a single queue item:
	// watchedFiles + didOpen + 1 coalesced didChange + didSave = 4 items total.
	smallQ.mu.Lock()
	assert.Len(t, smallQ.items, 4)
	assert.Equal(t, 1, smallQ.didChanges[uri])
	smallQ.mu.Unlock()

	// Drain through the normal dispatcher path and verify exact text and version.
	smallQ.Close()
	for {
		item, ok := smallQ.Pop()
		if !ok {
			break
		}
		srv.dispatchQueuedNotification(t.Context(), tr, smallQ, item)
	}

	gotText, ok := srv.engine.DocumentText(uri)
	require.True(t, ok)
	assert.Equal(t, "SELECT 1 + 2 + 3", gotText)

	srv.docsMu.RLock()
	doc, exists := srv.docs[uri]
	srv.docsMu.RUnlock()
	require.True(t, exists)
	assert.Equal(t, 4, doc.version)

	// Verify didClose is also accepted past maxLen and closes the document.
	closeQ := newBoundedCommandQueue(1)
	srv.routeInboundMessage(t.Context(), tr, closeQ, RPCMessage{
		JSONRPC: "2.0",
		Method:  "workspace/didChangeWatchedFiles",
	}, MessageKindNotification, func() {}, func() {})
	srv.routeInboundMessage(t.Context(), tr, closeQ, RPCMessage{
		JSONRPC: "2.0",
		Method:  "textDocument/didClose",
		Params: mustMarshal(DidCloseTextDocumentParams{
			TextDocument: TextDocumentIdentifier{URI: uri},
		}),
	}, MessageKindNotification, func() {}, func() {})
	closeQ.Close()
	for {
		item, ok := closeQ.Pop()
		if !ok {
			break
		}
		srv.dispatchQueuedNotification(t.Context(), tr, closeQ, item)
	}

	_, stillOpen := srv.engine.DocumentText(uri)
	assert.False(t, stillOpen)
}

// TestNormalizeLoadedConfigPreservesRuleSourceKey checks MAJ-05:
// normalizeLoadedConfig must not mutate cfg.LSP on loader-composed configs so
// LoadedConfig.RuleSourceKey() stays intact for linter.ruleTableCache.
func TestNormalizeLoadedConfigPreservesRuleSourceKey(t *testing.T) {
	t.Parallel()

	srv, err := NewServer(ServerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	uri := pathToFileURI(t.TempDir() + "/query.sql")
	_, docCfg := srv.resolveDocConfig(t.Context(), uri)
	require.NotNil(t, docCfg.LoadedConfig)
	assert.NotNil(t, docCfg.LoadedConfig.RuleSourceKey(), "RuleSourceKey must remain non-nil after normalizeLoadedConfig")
}

// TestGetOrCreateStoreWaiterRespectsContextCancel checks Minor #3: a caller
// waiting on an in-flight store creation unblocks immediately when ctx is
// cancelled instead of blocking indefinitely on <-call.done.
func TestGetOrCreateStoreWaiterRespectsContextCancel(t *testing.T) {
	t.Parallel()

	srv, err := NewServer(ServerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "blocked-proj"
	key := storeCacheKey(opts)

	blocked := &storeCreateCall{done: make(chan struct{})}
	srv.storesMu.Lock()
	srv.storeCreating[key] = blocked
	srv.storesMu.Unlock()
	t.Cleanup(func() {
		srv.storesMu.Lock()
		delete(srv.storeCreating, key)
		srv.storesMu.Unlock()
		close(blocked.done)
	})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	done := make(chan *catalog.Store, 1)
	go func() {
		done <- srv.getOrCreateStore(ctx, opts)
	}()

	select {
	case got := <-done:
		assert.Same(t, srv.defaultStore, got)
	case <-time.After(2 * time.Second):
		t.Fatal("getOrCreateStore waiter ignored ctx.Done()")
	}
}

// TestApplySavedTextDropsDocumentOnError checks Minor #5 and A5: a saved
// text the engine rejects leaves no document state at a newer version; the
// document waits, desynced at the client's version, for text that fits.
func TestApplySavedTextDropsDocumentOnError(t *testing.T) {
	t.Parallel()

	srv, err := NewServer(ServerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	const uri = "file:///oversized_save.sql"
	require.NoError(t, srv.engine.OpenDocument(uri, "SELECT 1;", 3, nil))
	srv.docsMu.Lock()
	srv.docs[uri] = &openDocState{uri: uri, version: 3}
	srv.docsMu.Unlock()

	// Exceed analysis.MaxDocumentBytes so ChangeDocument fails.
	tooBig := string(bytes.Repeat([]byte("a"), analysis.MaxDocumentBytes+1))
	tr := NewTransport(bytes.NewReader(nil), io.Discard)
	synced, _ := srv.applySavedText(t.Context(), tr, uri, &tooBig)
	require.False(t, synced)
	synced, _ = srv.applySavedText(t.Context(), tr, uri, nil)
	require.False(t, synced)
	_, ok := srv.engine.TextSnapshot(uri)
	require.False(t, ok)

	srv.docsMu.RLock()
	_, open := srv.docs[uri]
	desyncedVersion, desynced := srv.desynced[uri]
	srv.docsMu.RUnlock()
	assert.False(t, open)
	require.True(t, desynced)
	assert.Equal(t, 3, desyncedVersion, "the client's version must not advance when the save fails")

	empty := ""
	synced, reopened := srv.applySavedText(t.Context(), tr, uri, &empty)
	require.True(t, synced)
	require.True(t, reopened)
	state, ok := srv.engine.TextSnapshot(uri)
	require.True(t, ok)
	assert.Empty(t, state.Text)
	assert.Equal(t, 3, state.Version)
}

// TestPublishDiagnosticsHonorsVersionSupport checks MAJ-14:
// textDocument/publishDiagnostics includes version only when the client
// advertises textDocument.publishDiagnostics.versionSupport.
func TestPublishDiagnosticsHonorsVersionSupport(t *testing.T) {
	t.Parallel()

	for _, versionSupport := range []bool{false, true} {
		t.Run(fmt.Sprintf("versionSupport=%t", versionSupport), func(t *testing.T) {
			t.Parallel()

			srv, err := NewServer(ServerOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { _ = srv.Close() })

			initRaw, mErr := json.Marshal(InitializeParams{
				Capabilities: ClientCapabilities{
					TextDocument: &TextDocumentClientCapabilities{
						PublishDiagnostics: &PublishDiagnosticsClientCapabilities{
							VersionSupport: versionSupport,
						},
					},
				},
			})
			require.NoError(t, mErr)
			_, initErr := srv.handleInitialize(t.Context(), initRaw)
			require.Nil(t, initErr)

			var wireOut lockedBuffer
			tr := NewTransport(bytes.NewReader(nil), &wireOut)

			const uri = "file:///version_support_check.sql"
			openRaw, mErr := json.Marshal(DidOpenTextDocumentParams{
				TextDocument: TextDocumentItem{URI: uri, LanguageID: "sql", Version: 7, Text: "SELECT 1;"},
			})
			require.NoError(t, mErr)
			srv.handleDidOpen(t.Context(), tr, openRaw)

			reader := NewTransport(bytes.NewReader(wireOut.Bytes()), io.Discard)
			var diagParams *PublishDiagnosticsParams
			for {
				frame, readErr := reader.ReadFrame()
				if readErr != nil {
					break
				}
				var msg RPCMessage
				require.NoError(t, json.Unmarshal(frame, &msg))
				if msg.Method == "textDocument/publishDiagnostics" {
					var p PublishDiagnosticsParams
					require.NoError(t, json.Unmarshal(msg.Params, &p))
					diagParams = &p
				}
			}

			require.NotNil(t, diagParams)
			if versionSupport {
				require.NotNil(t, diagParams.Version)
				assert.Equal(t, 7, *diagParams.Version)
			} else {
				assert.Nil(t, diagParams.Version)
			}
		})
	}
}
