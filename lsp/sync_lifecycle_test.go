package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

func TestSyncOverflowStopsBeforeNextDelta(t *testing.T) {
	for _, limit := range []int{1, 2} {
		srv := newCoalesceTestServer(t)
		const uri = "untitled:sync.sql"
		runQueued(t, srv, didOpenMsg(t, uri, "SELECT 1 AS a;"))
		var input bytes.Buffer
		client := NewTransport(nil, &input)
		for _, message := range []RPCMessage{didOpenMsg(t, "untitled:other.sql", "SELECT 1"), didChangeMsg(t, uri, 2), didChangeMsg(t, uri, 3)} {
			require.NoError(t, client.SendNotification(message.Method, message.Params))
		}
		ctx, cancel := context.WithCancel(t.Context())
		q := newBoundedCommandQueueWithSyncLimit(1, limit)
		tr := NewTransport(&input, io.Discard)
		err := srv.runReadLoop(ctx, tr, q, cancel, func() {})
		if limit == 1 {
			require.ErrorIs(t, err, errSyncOverflow)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.ErrorContains(t, err, "limit 1")
			require.False(t, q.hasPendingDidChange(uri))
		} else {
			require.ErrorIs(t, err, io.EOF)
			q.Close()
			for {
				item, ok := q.Pop()
				if !ok {
					break
				}
				srv.dispatchQueuedNotification(ctx, tr, q, item)
			}
			text, ok := srv.engine.DocumentText(uri)
			require.True(t, ok)
			require.Equal(t, "SELECT 100 AS a;", text)
		}
		cancel()
	}
}

func TestSyncOverflowLogsDocument(t *testing.T) {
	const uri = "untitled:overflow.sql"
	for _, method := range []string{methodDidOpen, methodDidSave, methodDidClose} {
		srv := newCoalesceTestServer(t)
		var logs bytes.Buffer
		srv.logger = slog.New(slog.NewTextHandler(&logs, nil))
		q := newBoundedCommandQueueWithSyncLimit(1, 1)
		ctx, cancel := context.WithCancel(t.Context())
		tr := NewTransport(nil, io.Discard)
		open := didOpenMsg(t, "untitled:full.sql", "SELECT 1")
		require.Equal(t, readNext, srv.routeInboundMessage(ctx, tr, q, open, MessageKindNotification, cancel, cancel))
		msg := notification(t, method, DidOpenTextDocumentParams{TextDocument: TextDocumentItem{URI: uri}})
		require.Equal(t, readSyncOverflow, srv.routeInboundMessage(ctx, tr, q, msg, MessageKindNotification, cancel, cancel))
		cancel()
		require.Contains(t, logs.String(), "uri="+uri)
	}
}

func TestServeEOFWhileApplyingFixes(t *testing.T) {
	for _, waitForRequest := range []bool{false, true} {
		srv := newCoalesceTestServer(t)
		srv.clientFeatures.Store(&clientFeatures{applyEdit: true})
		// Simulate a client which accepts workspace edits but disconnects
		// before replying, either before or after the request is sent.
		in, writer := io.Pipe()
		out, reply := io.Pipe()
		client := NewTransport(out, writer)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		done := make(chan error, 1)
		go func() { done <- srv.Serve(ctx, in, reply); _ = reply.Close() }()
		t.Cleanup(func() { cancel(); _ = writer.Close(); _ = out.Close(); _ = in.Close() })
		const uri = "untitled:stop.sql"
		open := didOpenMsg(t, uri, "SELECT COUNT(1) AS n FROM t\n")
		require.NoError(t, client.SendNotification(open.Method, open.Params))
		require.NoError(t, client.WriteFrame([]byte(`{"jsonrpc":"2.0","id":2,"method":"workspace/executeCommand","params":{"command":"bqpls.applyFixAll","arguments":["untitled:stop.sql"]}}`)))
		if !waitForRequest {
			require.NoError(t, writer.Close())
		}
		var applied, answered bool
		for {
			data, err := client.ReadFrame()
			if err != nil {
				require.ErrorIs(t, err, io.EOF)
				break
			}
			var msg RPCMessage
			require.NoError(t, json.Unmarshal(data, &msg))
			if string(msg.ID) == "2" && msg.Method == "" {
				answered = true
			}
			if msg.Method == "workspace/applyEdit" {
				applied = true
				require.NoError(t, writer.Close())
			}
		}
		require.NoError(t, <-done)
		require.True(t, answered)
		if waitForRequest {
			require.True(t, applied)
		}
		cancel()
	}
}

func TestFormattingClientIndentationLimit(t *testing.T) {
	srv := newCoalesceTestServer(t)
	const uri = "untitled:client-indent.sql"
	runQueued(t, srv, didOpenMsg(t, uri, "CREATE TABLE sample_fact (item_id INT64, item_nm STRING)"))
	for _, width := range []int{formatter.MaxIndentation, formatter.MaxIndentation + 1} {
		msg := notification(t, "textDocument/formatting", DocumentFormattingParams{
			TextDocument: TextDocumentIdentifier{URI: uri}, Options: FormattingOptions{TabSize: width},
		})
		run, rpcErr := srv.prepareFormatting(t.Context(), msg.Params)
		require.Nil(t, rpcErr)
		result, rpcErr := run(t.Context(), nil)
		if width == formatter.MaxIndentation {
			require.Nil(t, rpcErr)
			require.NotEmpty(t, result)
			continue
		}
		require.NotNil(t, rpcErr)
		require.Equal(t, ErrCodeInvalidParams, rpcErr.Code)
	}
}
