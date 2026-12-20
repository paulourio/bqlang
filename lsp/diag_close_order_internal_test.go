package lsp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestCloseClearsDiagnosticsAfterInFlightPublish closes a document while a
// publish that already passed its check is about to send. The clear must
// reach the client last.
func TestCloseClearsDiagnosticsAfterInFlightPublish(t *testing.T) {
	t.Parallel()

	srv := newCoalesceTestServer(t)
	out := &lockedBuffer{}
	tr := NewTransport(bytes.NewReader(nil), out)
	const uri = "untitled:closing.sql"

	srv.dispatchNotification(t.Context(), tr, didOpenMsg(t, uri, "SELECT FROM;"))
	require.NotEmpty(t, lastPublishedDiagnostics(t, out.Bytes(), uri), "the document needs a diagnostic")

	closeMsg := notification(t, "textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": uri}})
	closed := make(chan struct{})
	var once sync.Once
	srv.testBeforeDiagSend = func(string) {
		once.Do(func() {
			go func() {
				defer close(closed)
				srv.dispatchNotification(t.Context(), tr, closeMsg)
			}()

			// Give the close time to finish unless it waits for this send.
			select {
			case <-closed:
			case <-time.After(200 * time.Millisecond):
			}
		})
	}

	srv.publishDocDiagnostics(t.Context(), tr, uri)
	<-closed

	require.Empty(t, lastPublishedDiagnostics(t, out.Bytes(), uri), "stale diagnostics reached the client after the clear")
}

// lastPublishedDiagnostics returns the diagnostics of the last
// publishDiagnostics notification for uri in the frames of out.
func lastPublishedDiagnostics(t *testing.T, out []byte, uri string) []Diagnostic {
	t.Helper()

	var last []Diagnostic
	found := false
	reader := NewTransport(bytes.NewReader(out), io.Discard)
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
		if params.URI == uri {
			last, found = params.Diagnostics, true
		}
	}
	require.True(t, found, "no publishDiagnostics for %s", uri)

	return last
}
