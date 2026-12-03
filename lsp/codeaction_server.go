package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// prepareCodeAction captures the document snapshot on the dispatcher and
// returns a worker that computes per-diagnostic quick fixes, noqa insertion,
// and the document-wide source.fixAll.bqpls action against that snapshot.
func (s *Server) prepareCodeAction(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[CodeActionParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	snap, err := s.engine.Snapshot(params.TextDocument.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	f := s.features()

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		return s.runCodeAction(ctx, snap, params, f)
	}, nil
}

func (s *Server) runCodeAction(
	ctx context.Context,
	snap *analysis.Snapshot,
	params CodeActionParams,
	f clientFeatures,
) (any, *ResponseError) {
	uri := snap.URI()
	st, err := snap.LintState(ctx)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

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
		printOpts := func() *formatter.PrintOptions {
			if po := snap.PrintOptions(); po != nil {
				return po
			}

			return formatter.DefaultPrintOptions()
		}
		actions = append(actions, buildQuickFixActions(uri, st, params, f, printOpts)...)
	}

	if wantFixAll {
		action, ok, rpcErr := s.fixAllAction(ctx, snap, st.Version, st.ContentGen, len(only) > 0, f)
		if rpcErr != nil {
			return nil, rpcErr
		}

		if ok {
			actions = append(actions, action)
		}
	}

	if !f.documentChanges && !s.isDocAtVersion(uri, st.Version, st.ContentGen) {
		return []CodeAction{}, nil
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
	snap *analysis.Snapshot,
	version int,
	contentGen uint64,
	explicit bool,
	f clientFeatures,
) (CodeAction, bool, *ResponseError) {
	uri := snap.URI()
	action := CodeAction{Title: fixAllTitle, Kind: CodeActionKindSourceFixAllBQPLS}
	if f.actionResolveEdit {
		action.Data = encodeFixAllData(uri, version, contentGen)

		return action, true, nil
	}

	if !explicit {
		if !f.applyEdit {
			return CodeAction{}, false, nil
		}

		action.Command = &Command{Title: fixAllTitle, Command: CommandApplyFixAll, Arguments: []any{uri}}

		return action, true, nil
	}

	edit, rpcErr := s.computeFixAllEdit(ctx, snap, f)
	if rpcErr != nil {
		return CodeAction{}, false, rpcErr
	}

	if isEmptyWorkspaceEdit(edit) {
		return CodeAction{}, false, nil
	}

	action.Edit = edit

	return action, true, nil
}

// computeFixAllEdit runs the safe fixer over the snapshot text and returns one
// minimal, version-guarded edit (empty when nothing changes).
func (s *Server) computeFixAllEdit(
	ctx context.Context,
	snap *analysis.Snapshot,
	f clientFeatures,
) (*WorkspaceEdit, *ResponseError) {
	uri := snap.URI()
	res, err := snap.FixAll(ctx)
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

// prepareCodeActionResolve captures the document snapshot on the dispatcher
// and returns a worker that fills the edit of a deferred fix-all action against
// that snapshot, so an action created for an older document version never
// applies stale offsets.
func (s *Server) prepareCodeActionResolve(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	action, rpcErr := decodeParams[CodeAction](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	if action.Edit != nil {
		return func(context.Context, *Transport) (any, *ResponseError) {
			return action, nil
		}, nil
	}

	data, ok := decodeFixAllData(action.Data)
	if !ok {
		return func(context.Context, *Transport) (any, *ResponseError) {
			return action, nil
		}, nil
	}

	snap, err := s.engine.Snapshot(data.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	f := s.features()

	// Reject stale deferred actions when the client cannot enforce versioned
	// DocumentChanges, or when didSave changed the buffer at the same LSP
	// version (so a client's DocumentChanges version guard could not detect
	// the content change). When the client supports DocumentChanges and the
	// LSP version advanced, resolving computes a fresh edit stamped with the
	// current snapshot version.
	staleVersion := data.DocVersion != snap.Version()
	staleContentGen := data.ContentGen != 0 && data.ContentGen != snap.ContentGen()
	if (!f.documentChanges && (staleVersion || staleContentGen)) || (!staleVersion && staleContentGen) {
		action.Edit = &WorkspaceEdit{}
		return func(context.Context, *Transport) (any, *ResponseError) {
			return action, nil
		}, nil
	}

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		edit, rpcErr := s.computeFixAllEdit(ctx, snap, f)
		if rpcErr != nil {
			return nil, rpcErr
		}

		if !f.documentChanges && !s.isDocAtVersion(snap.URI(), snap.Version(), snap.ContentGen()) {
			action.Edit = &WorkspaceEdit{}
			return action, nil
		}

		action.Edit = edit

		return action, nil
	}, nil
}

// prepareExecuteCommand decodes workspace/executeCommand on the dispatcher,
// capturing document state synchronously for document-scoped commands.
func (s *Server) prepareExecuteCommand(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[ExecuteCommandParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	switch params.Command {
	case CommandApplyFixAll:
		return s.prepareApplyFixAll(params.Arguments)
	case CommandExplainRule:
		return func(context.Context, *Transport) (any, *ResponseError) {
			return executeExplainRule(params.Arguments)
		}, nil
	case CommandRefreshTable:
		return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
			return s.executeRefreshTable(ctx, params.Arguments)
		}, nil
	case CommandRefreshCatalog:
		return func(context.Context, *Transport) (any, *ResponseError) {
			return s.executeRefreshCatalog(params.Arguments)
		}, nil
	default:
		return nil, &ResponseError{Code: ErrCodeInvalidParams, Message: "unknown command: " + params.Command}
	}
}

// prepareApplyFixAll validates the URI and captures its snapshot synchronously
// on the dispatcher before checking workspace/applyEdit support.
func (s *Server) prepareApplyFixAll(
	args []json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	uri, ok := commandStringArg(args, "uri")
	if !ok {
		return nil, &ResponseError{Code: ErrCodeInvalidParams, Message: CommandApplyFixAll + " expects a document URI argument"}
	}

	// Malformed or unopened-URI parameters are reported before the capability
	// check, so a client learns about a bad URI whatever it advertises.
	snap, err := s.engine.Snapshot(uri)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	f := s.features()
	if !f.applyEdit {
		return nil, &ResponseError{Code: ErrCodeInvalidRequest, Message: "client does not support workspace/applyEdit"}
	}

	return func(ctx context.Context, tr *Transport) (any, *ResponseError) {
		return s.runApplyFixAll(ctx, tr, snap, f)
	}, nil
}

// runApplyFixAll computes the fix-all edit against snap and asks the client to
// apply it via workspace/applyEdit. It returns null when there is nothing to
// fix, and otherwise the client's ApplyWorkspaceEditResult.
func (s *Server) runApplyFixAll(
	ctx context.Context,
	tr *Transport,
	snap *analysis.Snapshot,
	f clientFeatures,
) (any, *ResponseError) {
	edit, rpcErr := s.computeFixAllEdit(ctx, snap, f)
	if rpcErr != nil {
		return nil, rpcErr
	}

	if isEmptyWorkspaceEdit(edit) {
		return nil, nil
	}

	if !f.documentChanges && !s.isDocAtVersion(snap.URI(), snap.Version(), snap.ContentGen()) {
		return ApplyWorkspaceEditResult{Applied: false}, nil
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
