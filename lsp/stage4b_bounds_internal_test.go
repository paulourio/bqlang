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

	// Fill the 1 slot.
	srv.routeInboundMessage(t.Context(), tr, smallQ, RPCMessage{
		JSONRPC: "2.0",
		Method:  "textDocument/didSave",
	}, MessageKindNotification, func() {}, func() {})

	// Overflow with a notification: dropped with warning naming the cap.
	srv.routeInboundMessage(t.Context(), tr, smallQ, RPCMessage{
		JSONRPC: "2.0",
		Method:  "textDocument/didSave",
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
