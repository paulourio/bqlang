package lsp

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

// TestDesyncedDocumentIsNotOpen checks that every per-document path treats
// a document whose edit was rejected as closed, not only the engine.
func TestDesyncedDocumentIsNotOpen(t *testing.T) {
	t.Parallel()

	srv := newCoalesceTestServer(t)
	tr := NewTransport(bytes.NewReader(nil), io.Discard)
	ctx := t.Context()
	const uri = "untitled:desynced.sql"

	srv.dispatchNotification(ctx, tr, didOpenMsg(t, uri, "select 1;"))
	srv.handleDidChangeParams(ctx, tr, &DidChangeTextDocumentParams{
		TextDocument: VersionedTextDocumentIdentifier{URI: uri, Version: 2},
		ContentChanges: []TextDocumentContentChangeEvent{{
			Range: &Range{Start: Position{Character: 9}, End: Position{Character: 9}},
			Text:  "--" + strings.Repeat("x", analysis.MaxDocumentBytes),
		}},
	})

	_, rpcErr := srv.refreshTargetStores(uri)
	if assert.NotNil(t, rpcErr, "refreshTargetStores served a desynced document") {
		assert.Equal(t, ErrCodeInvalidParams, rpcErr.Code)
	}

	assert.False(t, srv.refreshSingleOpenDocConfig(ctx, uri), "refreshSingleOpenDocConfig refreshed a desynced document")

	srv.recordDocRecheckProgress(uri, 0, []syntax.ByteSpan{{Start: 0, End: 1}}, 1, true)
	srv.docsMu.RLock()
	doc := srv.docs[uri]
	srv.docsMu.RUnlock()
	assert.True(t, doc == nil || doc.recheckedCount == 0, "recheck progress recorded for a desynced document")

	assert.False(t, slices.Contains(srv.snapshotOpenURIs(), uri))

	_, rpcErr = srv.prepareStatements(mustMarshalParams(t, StatementsParams{TextDocument: TextDocumentIdentifier{URI: uri}}))
	assert.NotNil(t, rpcErr, "bqpls/statements served a desynced document")
}
