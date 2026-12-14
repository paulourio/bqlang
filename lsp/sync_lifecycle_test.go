package lsp

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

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
