package lsp_test

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/linter"
	"github.com/paulourio/bqlang/lsp"
)

// modernCaps advertises every LSP 3.17 diagnostic and code action extension.
func modernCaps() lsp.ClientCapabilities {
	return lsp.ClientCapabilities{
		Workspace: &lsp.WorkspaceClientCapabilities{
			ApplyEdit:     true,
			WorkspaceEdit: &lsp.WorkspaceEditClientCapabilities{DocumentChanges: true},
		},
		TextDocument: &lsp.TextDocumentClientCapabilities{
			PublishDiagnostics: &lsp.PublishDiagnosticsClientCapabilities{
				TagSupport: &lsp.DiagnosticTagSupport{
					ValueSet: []lsp.DiagnosticTag{lsp.DiagnosticTagUnnecessary, lsp.DiagnosticTagDeprecated},
				},
				CodeDescriptionSupport: true,
				DataSupport:            true,
				VersionSupport:         true,
			},
			CodeAction: &lsp.CodeActionClientCapabilities{
				CodeActionLiteralSupport: &lsp.CodeActionLiteralSupport{
					CodeActionKind: lsp.CodeActionKindValueSet{ValueSet: []string{"quickfix", "source"}},
				},
				IsPreferredSupport: true,
				DataSupport:        true,
				ResolveSupport:     &lsp.CodeActionResolveSupport{Properties: []string{"edit"}},
			},
		},
	}
}

// literalOnlyCaps supports code action literals but neither diagnostic data
// nor lazy resolution, so every edit must be computed eagerly.
func literalOnlyCaps() lsp.ClientCapabilities {
	return lsp.ClientCapabilities{
		TextDocument: &lsp.TextDocumentClientCapabilities{
			PublishDiagnostics: &lsp.PublishDiagnosticsClientCapabilities{
				VersionSupport: true,
			},
			CodeAction: &lsp.CodeActionClientCapabilities{
				CodeActionLiteralSupport: &lsp.CodeActionLiteralSupport{
					CodeActionKind: lsp.CodeActionKindValueSet{ValueSet: []string{"quickfix", "source"}},
				},
			},
		},
	}
}

type caFixture struct {
	t   *testing.T
	c   *testClient
	uri string
}

func newCAFixture(t *testing.T, caps lsp.ClientCapabilities) (*caFixture, lsp.InitializeResult) {
	t.Helper()

	ws := t.TempDir()
	c := startTestServer(t, lsp.ServerOptions{})
	resp := c.call("initialize", lsp.InitializeParams{
		RootURI:      costFileURI(ws),
		Capabilities: caps,
	})
	require.Nil(t, resp.Error)

	var res lsp.InitializeResult
	require.NoError(t, json.Unmarshal(resp.Result, &res))
	c.notify("initialized", map[string]any{})

	return &caFixture{t: t, c: c, uri: costFileURI(filepath.Join(ws, "query.sql"))}, res
}

func (f *caFixture) open(text string) lsp.PublishDiagnosticsParams {
	f.t.Helper()

	cur := f.c.diagCount(f.uri)
	f.c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{URI: f.uri, LanguageID: "bqlang", Version: 1, Text: text},
	})

	return f.c.waitDiagnostics(f.uri, cur)
}

func (f *caFixture) replace(version int, text string) lsp.PublishDiagnosticsParams {
	f.t.Helper()

	f.c.notify("textDocument/didChange", lsp.DidChangeTextDocumentParams{
		TextDocument:   lsp.VersionedTextDocumentIdentifier{URI: f.uri, Version: version},
		ContentChanges: []lsp.TextDocumentContentChangeEvent{{Text: text}},
	})

	return f.c.waitDiagMatching(f.uri, func(p lsp.PublishDiagnosticsParams) bool {
		return p.Version != nil && *p.Version == version
	})
}

func (f *caFixture) codeActionsRaw(rng lsp.Range, only []string, diags ...lsp.Diagnostic) lsp.RPCMessage {
	f.t.Helper()

	raws := make([]json.RawMessage, len(diags))
	for i, d := range diags {
		raw, err := json.Marshal(d)
		require.NoError(f.t, err)
		raws[i] = raw
	}

	return f.c.call("textDocument/codeAction", lsp.CodeActionParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: f.uri},
		Range:        rng,
		Context:      lsp.CodeActionContext{Diagnostics: raws, Only: only},
	})
}

func (f *caFixture) codeActions(rng lsp.Range, only []string, diags ...lsp.Diagnostic) []lsp.CodeAction {
	f.t.Helper()

	resp := f.codeActionsRaw(rng, only, diags...)
	require.Nil(f.t, resp.Error)

	var actions []lsp.CodeAction
	require.NoError(f.t, json.Unmarshal(resp.Result, &actions))

	return actions
}

func (f *caFixture) resolve(action lsp.CodeAction) lsp.CodeAction {
	f.t.Helper()

	resp := f.c.call("codeAction/resolve", action)
	require.Nil(f.t, resp.Error)

	var out lsp.CodeAction
	require.NoError(f.t, json.Unmarshal(resp.Result, &out))

	return out
}

func findDiag(t *testing.T, p lsp.PublishDiagnosticsParams, code string) lsp.Diagnostic {
	t.Helper()

	for _, d := range p.Diagnostics {
		if d.Code == code {
			return d
		}
	}

	require.Failf(t, "diagnostic not found", "code %s in %+v", code, p.Diagnostics)

	return lsp.Diagnostic{}
}

func findAction(t *testing.T, actions []lsp.CodeAction, pred func(lsp.CodeAction) bool) lsp.CodeAction {
	t.Helper()

	for _, a := range actions {
		if pred(a) {
			return a
		}
	}

	require.Failf(t, "code action not found", "%+v", actions)

	return lsp.CodeAction{}
}

// editsFor extracts the TextEdits for uri and the guarded version (or -1).
func editsFor(t *testing.T, we *lsp.WorkspaceEdit, uri string) ([]lsp.TextEdit, int) {
	t.Helper()
	require.NotNil(t, we)

	if len(we.DocumentChanges) > 0 {
		require.Len(t, we.DocumentChanges, 1)
		require.Equal(t, uri, we.DocumentChanges[0].TextDocument.URI)

		return we.DocumentChanges[0].Edits, we.DocumentChanges[0].TextDocument.Version
	}

	return we.Changes[uri], -1
}

// utf16Offset converts an LSP position to a byte offset with an independent
// UTF-16 implementation so tests do not trust the server's LineIndex.
func utf16Offset(t *testing.T, text string, pos lsp.Position) int {
	t.Helper()

	off := 0
	for range pos.Line {
		nl := strings.IndexByte(text[off:], '\n')
		require.GreaterOrEqual(t, nl, 0, "line %d out of range", pos.Line)
		off += nl + 1
	}

	units := 0
	for units < pos.Character {
		r, size := utf8.DecodeRuneInString(text[off:])
		require.NotEqual(t, '\n', r, "character %d past end of line %d", pos.Character, pos.Line)
		units += len(utf16.Encode([]rune{r}))
		off += size
	}

	require.Equal(t, pos.Character, units, "position splits a surrogate pair")

	return off
}

func applyTextEdits(t *testing.T, text string, edits []lsp.TextEdit) string {
	t.Helper()

	type span struct {
		start, end int
		text       string
	}

	spans := make([]span, len(edits))
	for i, e := range edits {
		spans[i] = span{utf16Offset(t, text, e.Range.Start), utf16Offset(t, text, e.Range.End), e.NewText}
	}

	sort.Slice(spans, func(i, j int) bool { return spans[i].start > spans[j].start })
	for _, s := range spans {
		text = text[:s.start] + s.text + text[s.end:]
	}

	return text
}

func TestCodeActionCapabilitiesAdvertised(t *testing.T) {
	t.Parallel()

	_, res := newCAFixture(t, literalOnlyCaps())
	require.NotNil(t, res.Capabilities.CodeActionProvider)
	require.NotNil(t, res.Capabilities.CodeActionProvider.CodeActionOptions)
	assert.ElementsMatch(t, []string{"quickfix", "source.fixAll", "source.fixAll.bqpls"},
		res.Capabilities.CodeActionProvider.CodeActionKinds)
	assert.True(t, res.Capabilities.CodeActionProvider.ResolveProvider)
	require.NotNil(t, res.Capabilities.ExecuteCommandProvider)
	assert.ElementsMatch(t, []string{"bqpls.applyFixAll", "bqpls.explainRule", "bqpls.refreshTable", "bqpls.refreshCatalog"},
		res.Capabilities.ExecuteCommandProvider.Commands)
}

func TestCodeActionProviderIsTrueWithoutLiteralSupport(t *testing.T) {
	t.Parallel()

	// LSP 3.17: CodeActionOptions may only be sent to clients that declare
	// codeActionLiteralSupport; others get the plain boolean.
	c := startTestServer(t, lsp.ServerOptions{})
	resp := c.call("initialize", lsp.InitializeParams{RootURI: costFileURI(t.TempDir())})
	require.Nil(t, resp.Error)

	var raw struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	require.NoError(t, json.Unmarshal(resp.Result, &raw))
	assert.JSONEq(t, "true", string(raw.Capabilities["codeActionProvider"]))
	assert.Contains(t, string(raw.Capabilities["executeCommandProvider"]), "bqpls.applyFixAll")

	var res lsp.InitializeResult
	require.NoError(t, json.Unmarshal(resp.Result, &res))
	require.NotNil(t, res.Capabilities.CodeActionProvider)
	assert.Nil(t, res.Capabilities.CodeActionProvider.CodeActionOptions)
}

func TestDiagnosticExtensionsNegotiation(t *testing.T) {
	t.Parallel()

	const src = "SELECT a AS a FROM t\n"

	tests := []struct {
		name         string
		caps         lsp.ClientCapabilities
		wantTags     []lsp.DiagnosticTag
		wantCodeDesc bool
		wantData     bool
	}{
		{name: "old client", caps: lsp.ClientCapabilities{}},
		{
			name: "deprecated tag only",
			caps: lsp.ClientCapabilities{TextDocument: &lsp.TextDocumentClientCapabilities{
				PublishDiagnostics: &lsp.PublishDiagnosticsClientCapabilities{
					TagSupport: &lsp.DiagnosticTagSupport{ValueSet: []lsp.DiagnosticTag{lsp.DiagnosticTagDeprecated}},
				},
			}},
		},
		{
			name:         "modern client",
			caps:         modernCaps(),
			wantTags:     []lsp.DiagnosticTag{lsp.DiagnosticTagUnnecessary},
			wantCodeDesc: true,
			wantData:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f, _ := newCAFixture(t, tt.caps)
			d := findDiag(t, f.open(src), "AL09")

			assert.Equal(t, tt.wantTags, d.Tags)
			if tt.wantCodeDesc {
				require.NotNil(t, d.CodeDescription)
				assert.Contains(t, d.CodeDescription.Href, "al09")
			} else {
				assert.Nil(t, d.CodeDescription)
			}

			if !tt.wantData {
				assert.Empty(t, d.Data)

				// Old clients see exactly the pre-extension wire shape.
				raw, err := json.Marshal(d)
				require.NoError(t, err)
				var keys map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(raw, &keys))
				for _, k := range []string{"tags", "codeDescription", "data"} {
					assert.NotContains(t, keys, k)
				}

				return
			}

			var data lsp.DiagnosticFixData
			require.NoError(t, json.Unmarshal(d.Data, &data))
			assert.Equal(t, lsp.DiagnosticFixDataVersion, data.Schema)
			assert.Equal(t, 1, data.DocVersion)
			assert.Equal(t, "AL09", data.Code)
			require.NotEmpty(t, data.Fixes)
			assert.Equal(t, "safe", data.Fixes[0].Applicability)
			require.NotNil(t, data.Noqa)
		})
	}
}

func TestCodeActionQuickFixAndNoqa(t *testing.T) {
	t.Parallel()

	const src = "SELECT COUNT(1) AS n FROM t WHERE x = NULL\n"

	for name, caps := range map[string]lsp.ClientCapabilities{
		"with data":    modernCaps(),
		"without data": literalOnlyCaps(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, _ := newCAFixture(t, caps)
			pub := f.open(src)
			cv04 := findDiag(t, pub, "CV04")

			actions := f.codeActions(cv04.Range, nil, cv04)
			fix := findAction(t, actions, func(a lsp.CodeAction) bool {
				return a.Kind == "quickfix" && strings.HasPrefix(a.Title, "CV04:")
			})
			assert.True(t, fix.IsPreferred, "safe fixes are preferred")
			require.Len(t, fix.Diagnostics, 1)
			edits, ver := editsFor(t, fix.Edit, f.uri)
			if caps.Workspace != nil {
				assert.Equal(t, 1, ver)
			}
			assert.Equal(t, "SELECT COUNT(*) AS n FROM t WHERE x = NULL\n", applyTextEdits(t, src, edits))

			noqa := findAction(t, actions, func(a lsp.CodeAction) bool { return a.Title == "Disable CV04 for this line" })
			assert.False(t, noqa.IsPreferred)
			noqaEdits, _ := editsFor(t, noqa.Edit, f.uri)
			assert.Contains(t, applyTextEdits(t, src, noqaEdits), "noqa: CV04")

			cv05 := findDiag(t, pub, "CV05")
			unsafeActions := f.codeActions(cv05.Range, []string{"quickfix"}, cv05)
			unsafe := findAction(t, unsafeActions, func(a lsp.CodeAction) bool {
				return strings.HasPrefix(a.Title, "CV05:")
			})
			assert.Contains(t, unsafe.Title, "(unsafe)")
			assert.False(t, unsafe.IsPreferred, "unsafe fixes are offered but never preferred")
			for _, a := range unsafeActions {
				assert.Equal(t, "quickfix", a.Kind, "only=quickfix excludes source actions")
			}
		})
	}
}

func TestCodeActionStaleDiagnosticDataRecomputes(t *testing.T) {
	t.Parallel()

	const v1 = "SELECT COUNT(1) AS n FROM t\n"
	const v2 = "-- leading comment shifts every byte offset\nSELECT COUNT(1) AS n FROM t\n"

	f, _ := newCAFixture(t, modernCaps())
	stale := findDiag(t, f.open(v1), "CV04")
	require.NotEmpty(t, stale.Data)

	fresh := findDiag(t, f.replace(2, v2), "CV04")

	// The client still holds the v1 diagnostic (stale data, stale range) but
	// asks for actions at the current location.
	actions := f.codeActions(fresh.Range, []string{"quickfix"}, stale)
	fix := findAction(t, actions, func(a lsp.CodeAction) bool { return strings.HasPrefix(a.Title, "CV04:") })
	edits, ver := editsFor(t, fix.Edit, f.uri)
	assert.Equal(t, 2, ver, "edits are guarded by the current version")
	assert.Equal(t, "-- leading comment shifts every byte offset\nSELECT COUNT(*) AS n FROM t\n",
		applyTextEdits(t, v2, edits))

	noqa := findAction(t, actions, func(a lsp.CodeAction) bool { return a.Title == "Disable CV04 for this line" })
	noqaEdits, _ := editsFor(t, noqa.Edit, f.uri)
	got := applyTextEdits(t, v2, noqaEdits)
	assert.True(t, strings.HasPrefix(got, "-- leading comment shifts every byte offset\n"), got)
	assert.Contains(t, strings.Split(got, "\n")[1], "noqa: CV04")
}

func TestCodeActionUTF16Positions(t *testing.T) {
	t.Parallel()

	const src = "SELECT 'é😀ü' AS s, COUNT(1) AS n FROM t\n"
	const want = "SELECT 'é😀ü' AS s, COUNT(*) AS n FROM t\n"

	f, _ := newCAFixture(t, modernCaps())
	cv04 := findDiag(t, f.open(src), "CV04")
	// 'é😀ü' is 4 UTF-16 units but 8 bytes: COUNT starts at UTF-16 column 20, byte 24.
	assert.Equal(t, 20, cv04.Range.Start.Character)

	fix := findAction(t, f.codeActions(cv04.Range, nil, cv04), func(a lsp.CodeAction) bool {
		return strings.HasPrefix(a.Title, "CV04:")
	})
	edits, _ := editsFor(t, fix.Edit, f.uri)
	assert.Equal(t, want, applyTextEdits(t, src, edits))

	fixAll := f.resolve(findAction(t, f.codeActions(cv04.Range, []string{"source.fixAll"}), func(a lsp.CodeAction) bool {
		return a.Kind == "source.fixAll.bqpls"
	}))
	allEdits, _ := editsFor(t, fixAll.Edit, f.uri)
	assert.Equal(t, want, applyTextEdits(t, src, allEdits))
}

func TestCodeActionFixAllResolveMinimalAndConverges(t *testing.T) {
	t.Parallel()

	const src = "SELECT\n  COUNT(1) AS n,\n  a AS a\nFROM\n  t\n"

	f, _ := newCAFixture(t, modernCaps())
	pub := f.open(src)
	whole := lsp.Range{End: lsp.Position{Line: 5}}

	actions := f.codeActions(whole, []string{"source.fixAll"})
	require.Len(t, actions, 1)
	deferred := actions[0]
	assert.Equal(t, "source.fixAll.bqpls", deferred.Kind)
	assert.Nil(t, deferred.Edit, "edit is deferred to codeAction/resolve")
	require.NotEmpty(t, deferred.Data)

	resolved := f.resolve(deferred)
	edits, ver := editsFor(t, resolved.Edit, f.uri)
	assert.Equal(t, 1, ver)
	require.Len(t, edits, 1, "fix-all is one minimal edit")
	assert.Equal(t, lsp.Position{Line: 1, Character: 8}, edits[0].Range.Start, "common prefix is trimmed")
	assert.NotContains(t, edits[0].NewText, "FROM", "common suffix is trimmed")

	fixed := applyTextEdits(t, src, edits)
	assert.Contains(t, fixed, "COUNT(*)")
	assert.NotContains(t, fixed, "a AS a")

	// source.fixAll (parent kind) and source.fixAll.bqpls both select the action.
	assert.Len(t, f.codeActions(whole, []string{"source.fixAll.bqpls"}), 1)
	assert.Empty(t, f.codeActions(whole, []string{"refactor"}))
	_ = pub

	// Apply fix-all, then format; fix-all must have nothing left to do.
	f.replace(2, fixed)
	fmtResp := f.c.call("textDocument/formatting", lsp.DocumentFormattingParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: f.uri},
		Options:      lsp.FormattingOptions{TabSize: 2, InsertSpaces: true},
	})
	require.Nil(t, fmtResp.Error)
	var fmtEdits []lsp.TextEdit
	require.NoError(t, json.Unmarshal(fmtResp.Result, &fmtEdits))
	formatted := applyTextEdits(t, fixed, fmtEdits)
	f.replace(3, formatted)

	assert.Empty(t, f.codeActions(whole, []string{"source.fixAll"}), "Check(Format(Fix(src))) has no safe fixes")
}

func TestCodeActionFixAllEagerWithoutResolveSupport(t *testing.T) {
	t.Parallel()

	const src = "SELECT COUNT(1) AS n FROM t\n"

	f, _ := newCAFixture(t, literalOnlyCaps())
	f.open(src)

	actions := f.codeActions(lsp.Range{}, []string{"source.fixAll"})
	require.Len(t, actions, 1)
	assert.Empty(t, actions[0].Data)
	edits, ver := editsFor(t, actions[0].Edit, f.uri)
	assert.Equal(t, -1, ver, "plain changes without documentChanges support")
	assert.Equal(t, "SELECT COUNT(*) AS n FROM t\n", applyTextEdits(t, src, edits))
}

func TestCodeActionFixAllLightbulbUsesCommandWithoutResolveSupport(t *testing.T) {
	t.Parallel()

	caps := literalOnlyCaps()
	caps.Workspace = &lsp.WorkspaceClientCapabilities{ApplyEdit: true}

	f, _ := newCAFixture(t, caps)
	f.open("SELECT COUNT(1) AS n FROM t\n")

	// An unfiltered (lightbulb) request must not run the fixer eagerly.
	fixAll := findAction(t, f.codeActions(lsp.Range{}, nil), func(a lsp.CodeAction) bool {
		return a.Kind == "source.fixAll.bqpls"
	})
	assert.Nil(t, fixAll.Edit)
	require.NotNil(t, fixAll.Command)
	assert.Equal(t, "bqpls.applyFixAll", fixAll.Command.Command)
	assert.Equal(t, []any{f.uri}, fixAll.Command.Arguments)

	// An explicit source request (codeActionsOnSave) still gets the edit.
	explicit := f.codeActions(lsp.Range{}, []string{"source.fixAll.bqpls"})
	require.Len(t, explicit, 1)
	assert.NotNil(t, explicit[0].Edit)
}

func TestCodeActionFixAllResolveStaleVersion(t *testing.T) {
	t.Parallel()

	f, _ := newCAFixture(t, modernCaps())
	f.open("SELECT COUNT(1) AS n FROM t\n")
	actions := f.codeActions(lsp.Range{}, []string{"source.fixAll"})
	require.Len(t, actions, 1)

	const v2 = "-- moved\nSELECT COUNT(0) AS n, COUNT(1) AS m FROM t\n"
	f.replace(2, v2)

	resolved := f.resolve(actions[0])
	edits, ver := editsFor(t, resolved.Edit, f.uri)
	assert.Equal(t, 2, ver)
	assert.Equal(t, "-- moved\nSELECT COUNT(*) AS n, COUNT(*) AS m FROM t\n", applyTextEdits(t, v2, edits))
}

func TestCodeActionOldClientGetsCommands(t *testing.T) {
	t.Parallel()

	f, _ := newCAFixture(t, lsp.ClientCapabilities{
		Workspace: &lsp.WorkspaceClientCapabilities{ApplyEdit: true},
	})
	f.open("SELECT COUNT(1) AS n FROM t\n")

	resp := f.codeActionsRaw(lsp.Range{}, nil)
	require.Nil(t, resp.Error)
	var cmds []lsp.Command
	require.NoError(t, json.Unmarshal(resp.Result, &cmds))
	require.Len(t, cmds, 1)
	assert.Equal(t, "bqpls.applyFixAll", cmds[0].Command)
	assert.Equal(t, []any{f.uri}, cmds[0].Arguments)
}

func TestCodeActionNoFixAllCommandWithoutApplyEdit(t *testing.T) {
	t.Parallel()

	// bqpls.applyFixAll fails without workspace/applyEdit, so a client
	// lacking it is never offered the command.
	f, _ := newCAFixture(t, lsp.ClientCapabilities{})
	f.open("SELECT COUNT(1) AS n FROM t\n")

	resp := f.codeActionsRaw(lsp.Range{}, nil)
	require.Nil(t, resp.Error)
	assert.JSONEq(t, "[]", string(resp.Result))
}

func TestCodeActionLightbulbSkipsFixAllWithoutResolveOrApplyEdit(t *testing.T) {
	t.Parallel()

	const src = "SELECT COUNT(1) AS n FROM t\n"

	f, _ := newCAFixture(t, literalOnlyCaps())
	pub := f.open(src)

	// Neither lazy resolution nor applyEdit: an unfiltered request would
	// have to run the fixer on every cursor move, so fix-all is omitted.
	for _, a := range f.codeActions(lsp.Range{}, nil, findDiag(t, pub, "CV04")) {
		assert.NotEqual(t, "source.fixAll.bqpls", a.Kind)
	}

	// An explicit request still computes the edit eagerly.
	explicit := f.codeActions(lsp.Range{}, []string{"source.fixAll.bqpls"})
	require.Len(t, explicit, 1)
	edits, _ := editsFor(t, explicit[0].Edit, f.uri)
	assert.Equal(t, "SELECT COUNT(*) AS n FROM t\n", applyTextEdits(t, src, edits))
}

func TestExecuteCommandExplainRule(t *testing.T) {
	t.Parallel()

	f, _ := newCAFixture(t, lsp.ClientCapabilities{})

	for _, arg := range []any{"CV04", "count-rows-style", map[string]string{"code": "cv04"}} {
		resp := f.c.call("workspace/executeCommand", map[string]any{
			"command":   "bqpls.explainRule",
			"arguments": []any{arg},
		})
		require.Nil(t, resp.Error, "arg %v", arg)

		var exp lsp.RuleExplanation
		require.NoError(t, json.Unmarshal(resp.Result, &exp))
		assert.Equal(t, "CV04", exp.Code)
		assert.Equal(t, "count-rows-style", exp.Slug)
		assert.Equal(t, "safe", exp.Fixability)
		assert.Contains(t, exp.Markdown, "### CV04")
		assert.Contains(t, exp.Markdown, "noqa: CV04")

		// The rationale and examples come from linter/ruledocs/CV04.toml.
		doc, ok := linter.LookupRuleDoc("CV04")
		require.True(t, ok)
		assert.Equal(t, exp.Rationale, doc.Rationale)
		require.Len(t, exp.Examples, len(doc.Examples))
		assert.Equal(t, doc.Examples[0].Bad, exp.Examples[0].Reported)
		assert.Equal(t, doc.Examples[0].Good, exp.Examples[0].Accepted)
		assert.Contains(t, exp.Markdown, doc.Rationale)
		assert.Contains(t, exp.Markdown, "```sql\n"+doc.Examples[0].Bad+"```")
	}

	resp := f.c.call("workspace/executeCommand", map[string]any{
		"command":   "bqpls.explainRule",
		"arguments": []any{"NOPE999"},
	})
	require.NotNil(t, resp.Error)
	assert.Equal(t, lsp.ErrCodeInvalidParams, resp.Error.Code)

	resp = f.c.call("workspace/executeCommand", map[string]any{"command": "bqpls.nope"})
	require.NotNil(t, resp.Error)
	assert.Equal(t, lsp.ErrCodeInvalidParams, resp.Error.Code)
}

func TestExecuteCommandApplyFixAll(t *testing.T) {
	t.Parallel()

	const src = "SELECT COUNT(1) AS n FROM t\n"

	f, _ := newCAFixture(t, modernCaps())
	f.open(src)

	resp := f.c.call("workspace/executeCommand", map[string]any{
		"command":   "bqpls.applyFixAll",
		"arguments": []any{map[string]string{"uri": f.uri}},
	})
	require.Nil(t, resp.Error)
	f.c.waitServerRequest("workspace/applyEdit")

	var params lsp.ApplyWorkspaceEditParams
	f.c.mu.Lock()
	for _, req := range f.c.serverRequests {
		if req.Method == "workspace/applyEdit" {
			require.NoError(t, json.Unmarshal(req.Params, &params))
		}
	}
	f.c.mu.Unlock()

	edits, ver := editsFor(t, &params.Edit, f.uri)
	assert.Equal(t, 1, ver)
	assert.Equal(t, "SELECT COUNT(*) AS n FROM t\n", applyTextEdits(t, src, edits))

	// Nothing left to fix: the command returns null without asking the client.
	f.replace(2, "SELECT COUNT(*) AS n FROM t\n")
	resp = f.c.call("workspace/executeCommand", map[string]any{
		"command":   "bqpls.applyFixAll",
		"arguments": []any{f.uri},
	})
	require.Nil(t, resp.Error)
	assert.Equal(t, "null", string(resp.Result))
}

func TestExecuteCommandApplyFixAllRequiresApplyEdit(t *testing.T) {
	t.Parallel()

	f, _ := newCAFixture(t, lsp.ClientCapabilities{})
	f.open("SELECT COUNT(1) AS n FROM t\n")

	resp := f.c.call("workspace/executeCommand", map[string]any{
		"command":   "bqpls.applyFixAll",
		"arguments": []any{f.uri},
	})
	require.NotNil(t, resp.Error)
	assert.Equal(t, lsp.ErrCodeInvalidRequest, resp.Error.Code)
}

func TestExecuteCommandApplyFixAllUnopenedIsInvalidParams(t *testing.T) {
	t.Parallel()

	// Argument validation precedes the applyEdit capability check, so a
	// client without applyEdit still learns that the URI is wrong.
	for name, caps := range map[string]lsp.ClientCapabilities{
		"with applyEdit":    modernCaps(),
		"without applyEdit": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, _ := newCAFixture(t, caps)
			resp := f.c.call("workspace/executeCommand", map[string]any{
				"command":   "bqpls.applyFixAll",
				"arguments": []any{f.uri},
			})
			require.NotNil(t, resp.Error)
			assert.Equal(t, lsp.ErrCodeInvalidParams, resp.Error.Code)

			resp = f.c.call("workspace/executeCommand", map[string]any{"command": "bqpls.applyFixAll"})
			require.NotNil(t, resp.Error)
			assert.Equal(t, lsp.ErrCodeInvalidParams, resp.Error.Code)
		})
	}
}

func TestCodeActionBareSetOperationRepairs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		src       string
		want      map[string]string // title -> fixed text
		preferred string
	}{
		{
			name: "union offers all and distinct",
			src:  "SELECT 1 AS a\nUNION\nSELECT 2 AS a\n",
			want: map[string]string{
				"Use UNION ALL":      "SELECT 1 AS a\nUNION ALL\nSELECT 2 AS a\n",
				"Use UNION DISTINCT": "SELECT 1 AS a\nUNION DISTINCT\nSELECT 2 AS a\n",
			},
		},
		{
			// The parser reports EXCEPT itself rather than the next token.
			name:      "except offers distinct only",
			src:       "SELECT 1 AS a EXCEPT SELECT 2 AS a\n",
			want:      map[string]string{"Use EXCEPT DISTINCT": "SELECT 1 AS a EXCEPT DISTINCT SELECT 2 AS a\n"},
			preferred: "Use EXCEPT DISTINCT",
		},
		{
			name:      "intersect offers distinct only",
			src:       "SELECT 1 AS a INTERSECT SELECT 2 AS a\n",
			want:      map[string]string{"Use INTERSECT DISTINCT": "SELECT 1 AS a INTERSECT DISTINCT SELECT 2 AS a\n"},
			preferred: "Use INTERSECT DISTINCT",
		},
		{
			name: "comment between operator and query",
			src:  "SELECT 1 AS a UNION -- keep\n(SELECT 2)\n",
			want: map[string]string{
				"Use UNION ALL":      "SELECT 1 AS a UNION ALL -- keep\n(SELECT 2)\n",
				"Use UNION DISTINCT": "SELECT 1 AS a UNION DISTINCT -- keep\n(SELECT 2)\n",
			},
		},
		{
			name: "operator at end of input",
			src:  "SELECT 1 AS a UNION\n",
			want: map[string]string{
				"Use UNION ALL":      "SELECT 1 AS a UNION ALL\n",
				"Use UNION DISTINCT": "SELECT 1 AS a UNION DISTINCT\n",
			},
		},
		{
			name: "pipe union",
			src:  "FROM t\n|> UNION (SELECT 1)\n",
			want: map[string]string{
				"Use UNION ALL":      "FROM t\n|> UNION ALL (SELECT 1)\n",
				"Use UNION DISTINCT": "FROM t\n|> UNION DISTINCT (SELECT 1)\n",
			},
		},
		{
			name: "by name modifier follows the inserted keyword",
			src:  "SELECT 1 AS a UNION BY NAME SELECT 2 AS a\n",
			want: map[string]string{
				"Use UNION ALL":      "SELECT 1 AS a UNION ALL BY NAME SELECT 2 AS a\n",
				"Use UNION DISTINCT": "SELECT 1 AS a UNION DISTINCT BY NAME SELECT 2 AS a\n",
			},
		},
		{
			// Inserted keywords follow keyword_style (UPPER_CASE by default),
			// as bqfmt would print them.
			name: "keyword style applies to inserted keyword",
			src:  "select 1 as a union select 2 as a\n",
			want: map[string]string{
				"Use UNION ALL":      "select 1 as a union ALL select 2 as a\n",
				"Use UNION DISTINCT": "select 1 as a union DISTINCT select 2 as a\n",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f, _ := newCAFixture(t, modernCaps())
			syn := findDiag(t, f.open(tt.src), "syntax")

			actions := f.codeActions(syn.Range, []string{"quickfix"}, syn)
			got := make(map[string]string, len(actions))
			for _, a := range actions {
				assert.NotContains(t, a.Title, "Disable", "syntax errors cannot be suppressed")
				assert.Equal(t, tt.preferred == a.Title, a.IsPreferred, "isPreferred of %q", a.Title)
				require.Len(t, a.Diagnostics, 1)
				edits, ver := editsFor(t, a.Edit, f.uri)
				assert.Equal(t, 1, ver)
				got[a.Title] = applyTextEdits(t, tt.src, edits)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCodeActionNoRepairForOtherSyntaxErrors(t *testing.T) {
	t.Parallel()

	f, _ := newCAFixture(t, modernCaps())
	syn := findDiag(t, f.open("SELECT 1 AS a FROM\n"), "syntax")
	assert.Empty(t, f.codeActions(syn.Range, []string{"quickfix"}, syn))
}

func TestCodeActionQuickFixGlueGuard(t *testing.T) {
	t.Parallel()

	// ST04 flattens the nested CASE by replacing "ELSE(CASE ... 2 END)" with
	// "WHEN ... 2", which used to glue onto the parent's END as "2END".
	const src = "SELECT CASE WHEN a > 0 THEN 1 ELSE(CASE WHEN b > 0 THEN 2 END)END AS z FROM t\n"

	for name, caps := range map[string]lsp.ClientCapabilities{
		"with data":    modernCaps(),
		"without data": literalOnlyCaps(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, _ := newCAFixture(t, caps)
			st04 := findDiag(t, f.open(src), "ST04")
			fix := findAction(t, f.codeActions(st04.Range, []string{"quickfix"}, st04), func(a lsp.CodeAction) bool {
				return strings.HasPrefix(a.Title, "ST04:")
			})
			edits, _ := editsFor(t, fix.Edit, f.uri)
			out := applyTextEdits(t, src, edits)
			assert.Equal(t, "SELECT CASE WHEN a > 0 THEN 1 WHEN b > 0 THEN 2 END AS z FROM t\n", out)

			for _, d := range f.replace(2, out).Diagnostics {
				assert.NotEqual(t, "syntax", d.Code, "quick fix produced a syntax error: %s", d.Message)
			}
		})
	}
}

func TestCodeActionQuickFixNeverLeaksJinjaPlaceholders(t *testing.T) {
	t.Parallel()

	// ST02 rewrites the CASE from projected SQL, where {{ cond }} reads as
	// __bqpls_expr_0__; applying it would destroy the template expression.
	const src = "SELECT CASE WHEN {{ cond }} THEN TRUE ELSE FALSE END AS z FROM t\n"

	f, _ := newCAFixture(t, modernCaps())
	f.uri = strings.TrimSuffix(f.uri, ".sql") + ".sql.j2"
	st02 := findDiag(t, f.open(src), "ST02")

	actions := f.codeActions(st02.Range, nil, st02)
	require.NotEmpty(t, actions, "the noqa action is still offered")
	for _, a := range actions {
		if a.Edit == nil {
			a = f.resolve(a)
		}

		assert.False(t, strings.HasPrefix(a.Title, "ST02:"), "placeholder-leaking fix offered: %q", a.Title)
		if a.Edit == nil {
			continue
		}

		edits, _ := editsFor(t, a.Edit, f.uri)
		assert.NotContains(t, applyTextEdits(t, src, edits), "__bqpls_expr_", a.Title)
	}
}
