package lsp

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/paulourio/bqlang/internal/syntax"
)

const methodDidChange = "textDocument/didChange"

// didChangeURI returns the document URI of a didChange notification, or ""
// for any other message.
func didChangeURI(msg RPCMessage) string {
	if msg.Method != methodDidChange {
		return ""
	}

	var params struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		return ""
	}

	return params.TextDocument.URI
}

// hasPendingDidChange reports whether a didChange for uri is still queued.
func (q *commandQueue) hasPendingDidChange(uri string) bool {
	if uri == "" {
		return false
	}

	q.mu.Lock()
	defer q.mu.Unlock()

	for i := range q.items {
		if q.items[i].uri == uri {
			return true
		}
	}

	return false
}

// dispatchQueuedNotification handles one queued notification. A didChange
// that a later queued didChange for the same document supersedes only
// updates the text: its diagnostics, cost and dry run would be stale before
// they reached the client, and analyzing every version of a typing burst
// left the server working through a backlog. The last change of the burst
// takes the normal path, so the client still gets results for the newest
// version. Messages keep their order.
func (s *Server) dispatchQueuedNotification(ctx context.Context, tr *Transport, q *commandQueue, item queuedMessage) {
	if item.uri != "" && s.currentState() == stateInitialized && q.hasPendingDidChange(item.uri) {
		s.applySupersededDidChange(ctx, item.msg.Params)

		return
	}

	s.dispatchNotification(ctx, tr, item.msg)
}

func (s *Server) applySupersededDidChange(ctx context.Context, raw json.RawMessage) {
	var params DidChangeTextDocumentParams
	if err := json.Unmarshal(raw, &params); err != nil {
		s.logger.WarnContext(ctx, "invalid didChange params", slog.Any("error", err))

		return
	}

	uri := params.TextDocument.URI
	changes := make([]syntax.TextChange, 0, len(params.ContentChanges))
	for _, ch := range params.ContentChanges {
		changes = append(changes, syntax.TextChange{
			Range: toSyntaxRangePtr(ch.Range),
			Text:  ch.Text,
		})
	}

	if err := s.engine.ApplyChanges(uri, params.TextDocument.Version, changes); err != nil {
		s.logger.WarnContext(ctx, "didChange failed", slog.String("uri", uri), slog.Any("error", err))

		return
	}

	s.docsMu.Lock()
	if doc, ok := s.docs[uri]; ok {
		doc.version = params.TextDocument.Version
	}
	s.docsMu.Unlock()
}
