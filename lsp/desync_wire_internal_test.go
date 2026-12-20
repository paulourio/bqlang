package lsp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

// TestRejectedEditOnTheWire checks what a client sees when the server
// rejects an edit: the document's diagnostics and cost are cleared, one
// warning tells the user to reopen the file, and the desynced entry lives
// only while the client holds the document open.
func TestRejectedEditOnTheWire(t *testing.T) {
	t.Parallel()

	srv := newCostWireTestServer(t)
	out := &lockedBuffer{}
	tr := NewTransport(bytes.NewReader(nil), out)
	ctx := t.Context()
	const uri = "untitled:dir/my%20query.sql"

	srv.dispatchNotification(ctx, tr, didOpenMsg(t, uri, "SELECT id FROM proj.ds.items;\nSELECT FROM;"))
	require.NotEmpty(t, lastPublishedDiagnostics(t, out.Bytes(), uri), "the document needs a diagnostic")
	costs := notificationsOf[analysis.DocumentCostSummary](t, out.Bytes(), queryCostNotificationMethod)
	require.NotEmpty(t, costs, "the document needs a published cost")
	require.NotEmpty(t, costs[len(costs)-1].Statements)

	oversized := func(version int) *DidChangeTextDocumentParams {
		return &DidChangeTextDocumentParams{
			TextDocument: VersionedTextDocumentIdentifier{URI: uri, Version: version},
			ContentChanges: []TextDocumentContentChangeEvent{{
				Range: &Range{Start: Position{Line: 1}, End: Position{Line: 1}},
				Text:  "--" + strings.Repeat("x", analysis.MaxDocumentBytes) + "\n",
			}},
		}
	}
	srv.handleDidChangeParams(ctx, tr, oversized(2))

	assert.Empty(t, lastPublishedDiagnostics(t, out.Bytes(), uri), "diagnostics not cleared")
	costs = notificationsOf[analysis.DocumentCostSummary](t, out.Bytes(), queryCostNotificationMethod)
	last := costs[len(costs)-1]
	assert.False(t, last.Enabled, "cost not cleared")
	assert.Empty(t, last.Statements, "cost not cleared")
	warnings := notificationsOf[ShowMessageParams](t, out.Bytes(), "window/showMessage")
	require.Len(t, warnings, 1)
	assert.Equal(t, MessageTypeWarning, warnings[0].Type)
	assert.Contains(t, warnings[0].Message, "my query.sql")
	assert.Contains(t, warnings[0].Message, "16777216")
	assert.Contains(t, warnings[0].Message, "over the 16 MiB limit")
	assert.Contains(t, warnings[0].Message, "reopen the file at or under the limit")

	// Further rejections of the same desync warn no more.
	srv.handleDidChangeParams(ctx, tr, &DidChangeTextDocumentParams{
		TextDocument:   VersionedTextDocumentIdentifier{URI: uri, Version: 3},
		ContentChanges: []TextDocumentContentChangeEvent{{Text: strings.Repeat("x", analysis.MaxDocumentBytes+1)}},
	})
	assert.Len(t, notificationsOf[ShowMessageParams](t, out.Bytes(), "window/showMessage"), 1)

	// The desynced entry lives while the client holds the document open.
	assert.Equal(t, [2]int{0, 1}, docCounts(srv))
	srv.dispatchNotification(ctx, tr, notification(t, "textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": uri}}))
	assert.Equal(t, [2]int{0, 0}, docCounts(srv), "didClose keeps the entry")

	// Changes and saves of a document the client never opened add nothing.
	srv.handleDidChangeParams(ctx, tr, &DidChangeTextDocumentParams{
		TextDocument:   VersionedTextDocumentIdentifier{URI: uri, Version: 4},
		ContentChanges: []TextDocumentContentChangeEvent{{Text: "select 1;"}},
	})
	text := "select 1;"
	synced, _ := srv.applySavedText(ctx, tr, uri, &text)
	assert.False(t, synced)
	assert.Equal(t, [2]int{0, 0}, docCounts(srv))

	// A new desync warns again; a full replacement recovers it.
	srv.dispatchNotification(ctx, tr, didOpenMsg(t, uri, "select 1;"))
	srv.handleDidChangeParams(ctx, tr, oversized(5))
	assert.Len(t, notificationsOf[ShowMessageParams](t, out.Bytes(), "window/showMessage"), 2)
	srv.handleDidChangeParams(ctx, tr, &DidChangeTextDocumentParams{
		TextDocument:   VersionedTextDocumentIdentifier{URI: uri, Version: 6},
		ContentChanges: []TextDocumentContentChangeEvent{{Text: "select 2;"}},
	})
	assert.Equal(t, [2]int{1, 0}, docCounts(srv))
}

// newCostWireTestServer returns a server that publishes cost for
// proj.ds.items.
func newCostWireTestServer(t *testing.T) *Server {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.CostEstimationEnabled = true
	opts.CostStatusBarEnabled = true
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	rows, size := catalog.FlexInt64(10), catalog.FlexInt64(1<<30)
	meta := &catalog.TableMeta{
		Ref:      catalog.TableRef{Project: "proj", Dataset: "ds", Table: "items"},
		Type:     catalog.TableTypeTable,
		NumRows:  &rows,
		NumBytes: &size,
		Schema:   []catalog.ColumnMeta{{Name: "id", Type: "INT64", Mode: catalog.ModeNullable}},
	}
	meta.Normalize(meta.Ref)
	store.PutTable(meta)

	srv, err := NewServer(ServerOptions{Logger: slog.New(slog.DiscardHandler), Store: store, DefaultLSPOptions: opts})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	initRaw, err := json.Marshal(InitializeParams{})
	require.NoError(t, err)
	_, initErr := srv.handleInitialize(t.Context(), initRaw)
	require.Nil(t, initErr)
	srv.dispatchNotification(t.Context(), nil, RPCMessage{JSONRPC: "2.0", Method: "initialized"})

	return srv
}

// docCounts returns the number of open and desynced documents.
func docCounts(srv *Server) [2]int {
	srv.docsMu.RLock()
	defer srv.docsMu.RUnlock()

	return [2]int{len(srv.docs), len(srv.desynced)}
}

// notificationsOf decodes the params of every method notification in the
// frames of out.
func notificationsOf[T any](t *testing.T, out []byte, method string) []T {
	t.Helper()

	var got []T
	reader := NewTransport(bytes.NewReader(out), io.Discard)
	for {
		frame, err := reader.ReadFrame()
		if errors.Is(err, io.EOF) {
			return got
		}
		require.NoError(t, err)

		var msg RPCMessage
		require.NoError(t, json.Unmarshal(frame, &msg))
		if msg.Method != method {
			continue
		}

		var params T
		require.NoError(t, json.Unmarshal(msg.Params, &params))
		got = append(got, params)
	}
}
