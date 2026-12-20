package lsp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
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

func TestRejectedChangeRequiresFullSync(t *testing.T) {
	const uri = "untitled:sync.sql"
	const other = "untitled:other.sql"
	original := "select 1;--" + strings.Repeat("x", 4096)
	edit := func(start, end int, text string) TextDocumentContentChangeEvent {
		return TextDocumentContentChangeEvent{Range: &Range{Start: Position{Character: start}, End: Position{Character: end}}, Text: text}
	}
	change := func(version int, events ...TextDocumentContentChangeEvent) *DidChangeTextDocumentParams {
		return &DidChangeTextDocumentParams{TextDocument: VersionedTextDocumentIdentifier{URI: uri, Version: version}, ContentChanges: events}
	}
	// Modes that end in sync: the text at the end of each batch fits the
	// limit, even when a change inside the batch passes it.
	synced := map[string]bool{"at limit": true, "mixed": true, "save": true, "merged": true, "batch": true}
	for _, mode := range []string{"at limit", "mixed", "save", "batch", "immediate", "merged", "superseded", "batch past cap"} {
		t.Run(mode, func(t *testing.T) {
			srv := newCoalesceTestServer(t)
			tr := NewTransport(bytes.NewReader(nil), io.Discard)
			ctx := t.Context()
			srv.dispatchNotification(ctx, tr, didOpenMsg(t, uri, original))
			srv.dispatchNotification(ctx, tr, didOpenMsg(t, other, "select 2;"))
			peak := analysis.MaxDocumentBytes + 1
			switch mode {
			case "at limit":
				peak--
			case "batch past cap":
				peak = 2*analysis.MaxDocumentBytes + 1
			}
			grow := edit(7, 9, "3;--"+strings.Repeat("x", peak-len(original)-2))
			shrink := edit(9, peak, "")
			first, last := change(2, grow), change(3, shrink)
			switch mode {
			case "mixed":
				srv.handleDidChangeParams(ctx, tr, change(3, grow, TextDocumentContentChangeEvent{Text: "select 3;"}))
			case "batch", "batch past cap":
				srv.handleDidChangeParams(ctx, tr, change(3, grow, shrink))
			case "merged", "superseded":
				q := newCommandQueue()
				require.Equal(t, queuePushed, q.PushSync(queuedMessage{uri: uri, didChange: first}))
				if mode == "superseded" {
					require.Equal(t, queuePushed, q.PushSync(queuedMessage{msg: didOpenMsg(t, other, "select 2;")}))
				}
				require.Equal(t, queuePushed, q.PushSync(queuedMessage{uri: uri, didChange: last}))
				q.Close()
				for item, ok := q.Pop(); ok; item, ok = q.Pop() {
					srv.dispatchQueuedNotification(ctx, tr, q, item)
				}
			default:
				srv.handleDidChangeParams(ctx, tr, first)
				srv.handleDidChangeParams(ctx, tr, last)
			}
			if mode == "save" {
				srv.dispatchNotification(ctx, tr, notification(t, methodDidSave, DidSaveTextDocumentParams{TextDocument: TextDocumentIdentifier{URI: uri}, Text: new("select 3;")}))
			}
			if synced[mode] {
				state, ok := srv.engine.TextSnapshot(uri)
				require.True(t, ok)
				require.Equal(t, "select 3;", state.Text)
				require.Equal(t, 3, state.Version)
				return
			}
			srv.handleDidChangeParams(ctx, tr, change(4, edit(7, 8, "5")))
			_, ok := srv.engine.TextSnapshot(uri)
			require.False(t, ok)
			_, rpcErr := srv.prepareFormatting(ctx, mustMarshalParams(t, DocumentFormattingParams{TextDocument: TextDocumentIdentifier{URI: uri}}))
			require.NotNil(t, rpcErr)
			_, err := srv.engine.Statements(ctx, uri)
			require.ErrorIs(t, err, analysis.ErrDocumentNotOpen)
			_, err = srv.engine.FixAll(ctx, uri)
			require.ErrorIs(t, err, analysis.ErrDocumentNotOpen)
			_, err = srv.engine.Statements(ctx, other)
			require.NoError(t, err)
			if mode == "immediate" {
				srv.dispatchNotification(ctx, tr, didOpenMsg(t, uri, "select 6;"))
			} else {
				srv.handleDidChangeParams(ctx, tr, change(5, TextDocumentContentChangeEvent{Text: original}, grow))
				_, ok = srv.engine.TextSnapshot(uri)
				require.False(t, ok)
				srv.handleDidChangeParams(ctx, tr, change(6, shrink, TextDocumentContentChangeEvent{Text: "select 3;"}, edit(7, 8, "6")))
			}
			text, ok := srv.engine.DocumentText(uri)
			require.True(t, ok)
			require.Equal(t, "select 6;", text)
		})
	}
}
