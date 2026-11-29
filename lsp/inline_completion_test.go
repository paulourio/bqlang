package lsp_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/lsp"
)

// TestInlineCompletionRequest checks the LSP surface: the capability, the
// item list for a partitioned table, and an empty list where nothing is
// certain.
func TestInlineCompletionRequest(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	schemaDir := filepath.Join(wsDir, "schemas")
	require.NoError(t, os.MkdirAll(schemaDir, 0o750))
	writeTableSchema(t, schemaDir, "orders", `, "timePartitioning": {"type": "DAY", "field": "order_dt"}`,
		[]string{`{"name": "order_id", "type": "INT64"}`, `{"name": "order_dt", "type": "DATE"}`})

	text := "SELECT order_id\n  FROM orders \n"
	c, uri := startDocumentTablesServer(t, schemaDir, wsDir, text)

	ask := func(line, char int) lsp.InlineCompletionList {
		resp := c.call("textDocument/inlineCompletion", lsp.InlineCompletionParams{
			TextDocument: lsp.TextDocumentIdentifier{URI: uri},
			Position:     lsp.Position{Line: line, Character: char},
			Context:      lsp.InlineCompletionContext{TriggerKind: 2},
		})
		require.Nil(t, resp.Error)

		var out lsp.InlineCompletionList
		require.NoError(t, json.Unmarshal(resp.Result, &out))

		return out
	}

	got := ask(1, len("  FROM orders "))
	require.Len(t, got.Items, 3)
	assert.Equal(t, "WHERE order_dt = CURRENT_DATE()", got.Items[0].InsertText)

	empty := ask(0, len("SELECT order_id"))
	require.NotNil(t, empty.Items, "items is [] rather than null")
	assert.Empty(t, empty.Items)
}

func TestInlineCompletionCapability(t *testing.T) {
	t.Parallel()

	c := startTestServer(t, lsp.ServerOptions{})
	resp := c.call("initialize", lsp.InitializeParams{})
	require.Nil(t, resp.Error)

	var init lsp.InitializeResult
	require.NoError(t, json.Unmarshal(resp.Result, &init))
	assert.True(t, init.Capabilities.InlineCompletionProvider)
}
