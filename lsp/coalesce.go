package lsp

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

const (
	methodDidOpen   = "textDocument/didOpen"
	methodDidChange = "textDocument/didChange"
	methodDidClose  = "textDocument/didClose"
	methodDidSave   = "textDocument/didSave"

	maxCoalescedDidChanges     = 4096
	maxCoalescedDidChangeBytes = analysis.MaxDocumentBytes
)

func isDocumentSyncNotification(method string) bool {
	switch method {
	case methodDidOpen, methodDidChange, methodDidClose, methodDidSave:
		return true
	default:
		return false
	}
}

// parseDidChangeNotification decodes a textDocument/didChange notification's
// URI and params for queue coalescing. Non-didChange messages or malformed
// payloads return ("", nil), allowing malformed didChange notifications to
// fall through to handleDidChange's normal warning path.
func parseDidChangeNotification(msg RPCMessage) (string, *DidChangeTextDocumentParams) {
	if msg.Method != methodDidChange {
		return "", nil
	}

	var params DidChangeTextDocumentParams
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		return "", nil
	}

	return params.TextDocument.URI, &params
}

// Only didChange needs decoding on the normal queue path. For other sync
// messages extract the URI on overflow without copying the document text.
func syncOverflowURI(msg RPCMessage, uri string) string {
	if uri != "" {
		return uri
	}
	var params struct {
		TextDocument TextDocumentIdentifier `json:"textDocument"`
	}
	if json.Unmarshal(msg.Params, &params) != nil {
		return ""
	}
	return params.TextDocument.URI
}

// mergeDidChangeParams appends next's incremental edits onto dst and advances
// dst's version. If next contains a full-document replacement (Range == nil),
// all preceding edits are superseded and discarded. Returns false when merging
// would exceed maxCoalescedDidChanges or maxCoalescedDidChangeBytes.
func mergeDidChangeParams(dst, next *DidChangeTextDocumentParams) bool {
	lastFull := -1
	for i, ch := range next.ContentChanges {
		if ch.Range == nil {
			lastFull = i
		}
	}

	if lastFull >= 0 {
		tail := next.ContentChanges[lastFull:]
		if len(tail) > maxCoalescedDidChanges || contentChangesTextBytes(tail) > maxCoalescedDidChangeBytes {
			return false
		}
		dst.ContentChanges = append([]TextDocumentContentChangeEvent(nil), tail...)
		dst.TextDocument.Version = next.TextDocument.Version

		return true
	}

	if len(dst.ContentChanges)+len(next.ContentChanges) > maxCoalescedDidChanges {
		return false
	}
	if contentChangesTextBytes(dst.ContentChanges)+contentChangesTextBytes(next.ContentChanges) > maxCoalescedDidChangeBytes {
		return false
	}

	dst.ContentChanges = append(dst.ContentChanges, next.ContentChanges...)
	dst.TextDocument.Version = next.TextDocument.Version

	return true
}

func contentChangesTextBytes(changes []TextDocumentContentChangeEvent) int {
	total := 0
	for _, ch := range changes {
		total += len(ch.Text)
	}

	return total
}

// hasPendingDidChange reports whether a didChange for uri is still queued.
func (q *commandQueue) hasPendingDidChange(uri string) bool {
	if uri == "" {
		return false
	}

	q.mu.Lock()
	pending := q.didChanges[uri] > 0
	q.mu.Unlock()

	return pending
}

// dispatchQueuedNotification handles one queued notification. A didChange
// that a later queued didChange for the same document supersedes only
// updates the text: its diagnostics, cost and dry run would be stale before
// they reached the client, and analyzing every version of a typing burst
// left the server working through a backlog. The last change of the burst
// takes the normal path, so the client still gets results for the newest
// version. Messages keep their order.
func (s *Server) dispatchQueuedNotification(ctx context.Context, tr *Transport, q *commandQueue, item queuedMessage) {
	if item.didChange != nil {
		if s.currentState() != stateInitialized {
			return
		}
		if item.uri != "" && q.hasPendingDidChange(item.uri) {
			s.applySupersededDidChangeParams(ctx, item.didChange)
			return
		}
		s.handleDidChangeParams(ctx, tr, item.didChange)
		return
	}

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

	s.applySupersededDidChangeParams(ctx, &params)
}

func (s *Server) applySupersededDidChangeParams(ctx context.Context, params *DidChangeTextDocumentParams) {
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

	s.cancelSemanticRecheckTimer(uri)

	gen, _ := s.engine.DocumentContentGen(uri)
	s.docsMu.Lock()
	if doc, ok := s.docs[uri]; ok {
		doc.version = params.TextDocument.Version
		if gen != 0 && doc.contentGen != gen {
			doc.contentGen = gen
			doc.resetRecheckState()
		}
	}
	s.docsMu.Unlock()
}
