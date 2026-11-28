package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/linter"
)

// features returns the negotiated client features (zero value before initialize).
func (s *Server) features() clientFeatures {
	if f := s.clientFeatures.Load(); f != nil {
		return *f
	}

	return clientFeatures{}
}

// codeActionProvider returns the codeActionProvider capability: the plain
// true for clients without codeActionLiteralSupport, which LSP 3.17 does not
// allow to receive CodeActionOptions, and the full options otherwise.
func codeActionProvider(f clientFeatures) *CodeActionProvider {
	if !f.actionLiterals {
		return &CodeActionProvider{}
	}

	return &CodeActionProvider{CodeActionOptions: &CodeActionOptions{
		CodeActionKinds: []string{
			CodeActionKindQuickFix,
			CodeActionKindSourceFixAll,
			CodeActionKindSourceFixAllBQPLS,
		},
		ResolveProvider: true,
	}}
}

// handleCodeAction serves textDocument/codeAction with per-diagnostic quick
// fixes, noqa insertion, and the document-wide source.fixAll.bqpls action.
func (s *Server) handleCodeAction(ctx context.Context, raw json.RawMessage) (any, *ResponseError) {
	params, rpcErr := decodeParams[CodeActionParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	uri := params.TextDocument.URI
	st, err := s.engine.LintState(ctx, uri)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	f := s.features()
	only := params.Context.Only
	wantFixAll := codeActionKindRequested(only, CodeActionKindSourceFixAllBQPLS) && hasSafeFix(st.Diagnostics)

	if !f.actionLiterals {
		// Such clients can only run Commands, and bqpls.applyFixAll needs
		// workspace/applyEdit, so without it there is nothing to offer.
		cmds := []Command{}
		if wantFixAll && f.applyEdit {
			cmds = append(cmds, Command{Title: fixAllTitle, Command: CommandApplyFixAll, Arguments: []any{uri}})
		}

		return cmds, nil
	}

	actions := []CodeAction{}
	if codeActionKindRequested(only, CodeActionKindQuickFix) {
		printOpts := func() *formatter.PrintOptions { return s.loadRawConfigForURI(ctx, uri).PrintOptions }
		actions = append(actions, buildQuickFixActions(uri, st, params, f, printOpts)...)
	}

	if wantFixAll {
		action, ok, rpcErr := s.fixAllAction(ctx, uri, st.Version, len(only) > 0, f)
		if rpcErr != nil {
			return nil, rpcErr
		}

		if ok {
			actions = append(actions, action)
		}
	}

	return actions, nil
}

// fixAllAction builds the source.fixAll.bqpls action, deferring the edit to
// codeAction/resolve when the client can resolve it lazily. Clients without
// lazy resolution get the edit eagerly only when they explicitly asked for
// source actions (for example on save). Unfiltered lightbulb requests get a
// bqpls.applyFixAll command instead when the client supports applyEdit, and
// no fix-all action otherwise, so cursor moves never run the fixer.
func (s *Server) fixAllAction(
	ctx context.Context,
	uri string,
	version int,
	explicit bool,
	f clientFeatures,
) (CodeAction, bool, *ResponseError) {
	action := CodeAction{Title: fixAllTitle, Kind: CodeActionKindSourceFixAllBQPLS}
	if f.actionResolveEdit {
		action.Data = encodeFixAllData(uri, version)

		return action, true, nil
	}

	if !explicit {
		if !f.applyEdit {
			return CodeAction{}, false, nil
		}

		action.Command = &Command{Title: fixAllTitle, Command: CommandApplyFixAll, Arguments: []any{uri}}

		return action, true, nil
	}

	edit, rpcErr := s.computeFixAllEdit(ctx, uri, f)
	if rpcErr != nil {
		return CodeAction{}, false, rpcErr
	}

	if isEmptyWorkspaceEdit(edit) {
		return CodeAction{}, false, nil
	}

	action.Edit = edit

	return action, true, nil
}

// computeFixAllEdit runs the safe fixer over the current text of uri and
// returns one minimal, version-guarded edit (empty when nothing changes).
func (s *Server) computeFixAllEdit(ctx context.Context, uri string, f clientFeatures) (*WorkspaceEdit, *ResponseError) {
	res, err := s.engine.FixAll(ctx, uri)
	if err != nil {
		if errors.Is(err, analysis.ErrDocumentNotOpen) || errors.Is(err, context.Canceled) {
			return nil, mapAnalysisError(err)
		}

		// A fix cycle or safety failure leaves the document untouched.
		s.logger.DebugContext(ctx, "fix-all produced no edit", slog.String("uri", uri), slog.Any("error", err))

		return &WorkspaceEdit{}, nil
	}

	return fixAllWorkspaceEdit(uri, res, f), nil
}

// handleCodeActionResolve fills the edit of a deferred fix-all action. The
// edit is always computed against the current text, so an action created for
// an older document version never applies stale offsets.
func (s *Server) handleCodeActionResolve(ctx context.Context, raw json.RawMessage) (any, *ResponseError) {
	action, rpcErr := decodeParams[CodeAction](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	if action.Edit != nil {
		return action, nil
	}

	data, ok := decodeFixAllData(action.Data)
	if !ok {
		return action, nil
	}

	edit, rpcErr := s.computeFixAllEdit(ctx, data.URI, s.features())
	if rpcErr != nil {
		return nil, rpcErr
	}

	action.Edit = edit

	return action, nil
}

// handleExecuteCommand serves workspace/executeCommand.
func (s *Server) handleExecuteCommand(ctx context.Context, tr *Transport, raw json.RawMessage) (any, *ResponseError) {
	params, rpcErr := decodeParams[ExecuteCommandParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	switch params.Command {
	case CommandApplyFixAll:
		return s.executeApplyFixAll(ctx, tr, params.Arguments)
	case CommandExplainRule:
		return executeExplainRule(params.Arguments)
	case CommandRefreshTable:
		return s.executeRefreshTable(ctx, params.Arguments)
	case CommandRefreshCatalog:
		return s.executeRefreshCatalog(params.Arguments)
	default:
		return nil, &ResponseError{Code: ErrCodeInvalidParams, Message: "unknown command: " + params.Command}
	}
}

// executeApplyFixAll computes the fix-all edit and asks the client to apply it
// via workspace/applyEdit. It returns null when there is nothing to fix, and
// otherwise the client's ApplyWorkspaceEditResult.
func (s *Server) executeApplyFixAll(ctx context.Context, tr *Transport, args []json.RawMessage) (any, *ResponseError) {
	uri, ok := commandStringArg(args, "uri")
	if !ok {
		return nil, &ResponseError{Code: ErrCodeInvalidParams, Message: CommandApplyFixAll + " expects a document URI argument"}
	}

	// Malformed parameters are reported before the capability check, so a
	// client learns about a bad URI whatever it advertises.
	if _, open := s.engine.DocumentText(uri); !open {
		return nil, mapAnalysisError(fmt.Errorf("%w: %s", analysis.ErrDocumentNotOpen, uri))
	}

	f := s.features()
	if !f.applyEdit {
		return nil, &ResponseError{Code: ErrCodeInvalidRequest, Message: "client does not support workspace/applyEdit"}
	}

	edit, rpcErr := s.computeFixAllEdit(ctx, uri, f)
	if rpcErr != nil {
		return nil, rpcErr
	}

	if isEmptyWorkspaceEdit(edit) {
		return nil, nil
	}

	resp, err := tr.SendRequest(ctx, "workspace/applyEdit", ApplyWorkspaceEditParams{
		Label: "bqlint: fix all",
		Edit:  *edit,
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, mapAnalysisError(context.Canceled)
		}

		return nil, &ResponseError{Code: ErrCodeInternalError, Message: "workspace/applyEdit failed: " + err.Error()}
	}

	if resp.Error != nil {
		return nil, &ResponseError{Code: ErrCodeInternalError, Message: "workspace/applyEdit failed: " + resp.Error.Message}
	}

	var out ApplyWorkspaceEditResult
	if len(bytes.TrimSpace(resp.Result)) > 0 {
		_ = json.Unmarshal(resp.Result, &out)
	}

	return out, nil
}

func executeExplainRule(args []json.RawMessage) (any, *ResponseError) {
	code, ok := commandStringArg(args, "code")
	if !ok {
		return nil, &ResponseError{Code: ErrCodeInvalidParams, Message: CommandExplainRule + " expects a rule code or slug argument"}
	}

	meta, found := linter.LookupRule(code)
	if !found {
		return nil, &ResponseError{Code: ErrCodeInvalidParams, Message: "unknown rule: " + code}
	}

	return explainRule(meta), nil
}

// commandStringArg extracts the first command argument either as a bare JSON
// string or as an object field key (for "uri", also textDocument.uri).
func commandStringArg(args []json.RawMessage, key string) (string, bool) {
	if len(args) == 0 {
		return "", false
	}

	var s string
	if err := json.Unmarshal(args[0], &s); err == nil {
		return s, s != ""
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(args[0], &obj); err != nil {
		return "", false
	}

	if v, ok := obj[key]; ok && json.Unmarshal(v, &s) == nil && s != "" {
		return s, true
	}

	if key == "uri" {
		var td struct {
			URI string `json:"uri"`
		}
		if v, ok := obj["textDocument"]; ok && json.Unmarshal(v, &td) == nil && td.URI != "" {
			return td.URI, true
		}
	}

	return "", false
}
