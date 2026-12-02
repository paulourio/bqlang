package lsp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
)

// lockedBuffer is an io.Writer that background goroutines may share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()

	return bytes.Clone(b.buf.Bytes())
}

func newCoalesceTestServer(t *testing.T) *Server {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.CostEstimationEnabled = false

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	srv, err := NewServer(ServerOptions{
		Logger:            slog.New(slog.DiscardHandler),
		Store:             store,
		DefaultLSPOptions: opts,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	initRaw, mErr := json.Marshal(InitializeParams{
		Capabilities: ClientCapabilities{
			TextDocument: &TextDocumentClientCapabilities{
				PublishDiagnostics: &PublishDiagnosticsClientCapabilities{VersionSupport: true},
			},
		},
	})
	require.NoError(t, mErr)
	_, initErr := srv.handleInitialize(t.Context(), initRaw)
	require.Nil(t, initErr)
	srv.dispatchNotification(t.Context(), nil, RPCMessage{JSONRPC: "2.0", Method: "initialized"})

	return srv
}

func notification(t *testing.T, method string, params any) RPCMessage {
	t.Helper()

	raw, err := json.Marshal(params)
	require.NoError(t, err)

	return RPCMessage{JSONRPC: "2.0", Method: method, Params: raw}
}

func didOpenMsg(t *testing.T, uri, text string) RPCMessage {
	t.Helper()

	return notification(t, "textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": uri, "languageId": "sql", "version": 1, "text": text},
	})
}

// didChangeMsg appends "0" to the first line, after "SELECT 1" and the zeros
// of earlier changes.
func didChangeMsg(t *testing.T, uri string, version int) RPCMessage {
	t.Helper()

	char := len("SELECT 1") + version - 2
	pos := map[string]int{"line": 0, "character": char}

	return notification(t, "textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": version},
		"contentChanges": []map[string]any{{"range": map[string]any{"start": pos, "end": pos}, "text": "0"}},
	})
}

// runQueued routes msgs through the read-loop entry point, then runs the
// dispatcher over the closed queue and returns the published diagnostics
// versions per URI.
func runQueued(t *testing.T, srv *Server, msgs ...RPCMessage) map[string][]int {
	t.Helper()

	out := &lockedBuffer{}
	tr := NewTransport(bytes.NewReader(nil), out)
	queue := newCommandQueue()
	for _, msg := range msgs {
		srv.routeInboundMessage(t.Context(), tr, queue, msg, MessageKindNotification, func() {}, func() {})
	}
	queue.Close()

	var dispatchWG, workerWG sync.WaitGroup
	dispatchWG.Add(1)
	srv.runDispatcher(t.Context(), tr, queue, &dispatchWG, &workerWG, func() {})
	workerWG.Wait()

	versions := make(map[string][]int)
	reader := NewTransport(bytes.NewReader(out.Bytes()), io.Discard)
	for {
		frame, err := reader.ReadFrame()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)

		var msg RPCMessage
		require.NoError(t, json.Unmarshal(frame, &msg))
		if msg.Method != "textDocument/publishDiagnostics" {
			continue
		}

		var params PublishDiagnosticsParams
		require.NoError(t, json.Unmarshal(msg.Params, &params))
		require.NotNil(t, params.Version)
		versions[params.URI] = append(versions[params.URI], *params.Version)
	}

	return versions
}

func TestQueuedDidChangeBurstPublishesOnce(t *testing.T) {
	t.Parallel()

	srv := newCoalesceTestServer(t)
	const uri = "untitled:burst.sql"

	msgs := []RPCMessage{didOpenMsg(t, uri, "SELECT 1 AS a;")}
	for v := 2; v <= 6; v++ {
		msgs = append(msgs, didChangeMsg(t, uri, v))
	}

	got := runQueued(t, srv, msgs...)
	assert.Equal(t, []int{1, 6}, got[uri], "didOpen publishes v1; the burst publishes only its last version")

	text, ok := srv.engine.DocumentText(uri)
	require.True(t, ok)
	assert.Equal(t, "SELECT 100000 AS a;", text)
}

func TestQueuedDidChangeCoalescesPerURI(t *testing.T) {
	t.Parallel()

	srv := newCoalesceTestServer(t)
	const uriA, uriB = "untitled:a.sql", "untitled:b.sql"

	got := runQueued(t, srv,
		didOpenMsg(t, uriA, "SELECT 1 AS a;"),
		didOpenMsg(t, uriB, "SELECT 1 AS b;"),
		didChangeMsg(t, uriA, 2),
		didChangeMsg(t, uriB, 2),
		didChangeMsg(t, uriA, 3),
	)

	assert.Equal(t, []int{1, 3}, got[uriA], "A: %v", got)
	assert.Equal(t, []int{1, 2}, got[uriB], "B: %v", got)
}
