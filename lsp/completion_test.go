package lsp_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/lsp"
)

type wireCompletionItem struct {
	Label      string        `json:"label"`
	Detail     string        `json:"detail"`
	FilterText string        `json:"filterText"`
	InsertText string        `json:"insertText"`
	TextEdit   *lsp.TextEdit `json:"textEdit"`
}

func completeAt(t *testing.T, c *testClient, uri string, pos lsp.Position) []wireCompletionItem {
	t.Helper()

	resp := c.call("textDocument/completion", lsp.CompletionParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: uri},
		Position:     pos,
	})
	require.Nil(t, resp.Error)

	var list struct {
		Items []wireCompletionItem `json:"items"`
	}
	require.NoError(t, json.Unmarshal(resp.Result, &list))

	return list.Items
}

func wireItem(t *testing.T, items []wireCompletionItem, label string) wireCompletionItem {
	t.Helper()

	for _, it := range items {
		if it.Label == label {
			require.NotNil(t, it.TextEdit, "item %q has no textEdit", label)
			return it
		}
	}

	t.Fatalf("no completion item %q", label)

	return wireCompletionItem{}
}

// applyWireEdit applies edit to src the way a client applies an accepted
// completion item.
func applyWireEdit(src string, edit lsp.TextEdit) string {
	li := syntax.NewLineIndex(src)
	start, end := li.ByteRange(syntax.Range{
		Start: syntax.Position{Line: edit.Range.Start.Line, Character: edit.Range.Start.Character},
		End:   syntax.Position{Line: edit.Range.End.Line, Character: edit.Range.End.Character},
	})

	return src[:start] + edit.NewText + src[end:]
}

// TestServerCompletionTextEditReplacesTypedPrefix plays a client that types a
// prefix, accepts an item by applying its textEdit, and sends that edit back
// as didChange. The server's text must match the client's at every step.
func TestServerCompletionTextEditReplacesTypedPrefix(t *testing.T) {
	t.Parallel()

	wsDir, cfgPath, lspOpts := setupTestWorkspace(t)
	lspOpts.CostEstimationEnabled = false
	c := startTestServer(t, lsp.ServerOptions{ConfigPath: cfgPath, DefaultLSPOptions: lspOpts})

	initResp := c.call("initialize", defaultInitParams(wsDir))
	require.Nil(t, initResp.Error)
	c.notify("initialized", struct{}{})

	uri := pathToURI(filepath.Join(wsDir, "typed.sql"))
	text := "SEL"
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{URI: uri, LanguageID: "bqlang", Version: 1, Text: text},
	})

	sel := wireItem(t, completeAt(t, c, uri, lsp.Position{Line: 0, Character: 3}), "SELECT")
	assert.Equal(t, lsp.Range{Start: lsp.Position{Line: 0, Character: 0}, End: lsp.Position{Line: 0, Character: 3}}, sel.TextEdit.Range)
	text = applyWireEdit(text, *sel.TextEdit)
	require.Equal(t, "SELECT", text)

	editRange := sel.TextEdit.Range
	c.notify("textDocument/didChange", lsp.DidChangeTextDocumentParams{
		TextDocument: lsp.VersionedTextDocumentIdentifier{URI: uri, Version: 2},
		ContentChanges: []lsp.TextDocumentContentChangeEvent{
			{Range: &editRange, Text: sel.TextEdit.NewText},
		},
	})

	// Type a second line ending in a partial column name.
	appendAt := lsp.Range{Start: lsp.Position{Line: 0, Character: 6}, End: lsp.Position{Line: 0, Character: 6}}
	typed := " event_date\nFROM events e WHERE e.ten"
	c.notify("textDocument/didChange", lsp.DidChangeTextDocumentParams{
		TextDocument: lsp.VersionedTextDocumentIdentifier{URI: uri, Version: 3},
		ContentChanges: []lsp.TextDocumentContentChangeEvent{
			{Range: &appendAt, Text: typed},
		},
	})
	text += typed

	cursor := lsp.Position{Line: 1, Character: len("FROM events e WHERE e.ten")}
	col := wireItem(t, completeAt(t, c, uri, cursor), "tenant_id")
	assert.Equal(t, lsp.Range{Start: lsp.Position{Line: 1, Character: cursor.Character - 3}, End: cursor}, col.TextEdit.Range)
	assert.Equal(t, "SELECT event_date\nFROM events e WHERE e.tenant_id", applyWireEdit(text, *col.TextEdit))
}

func TestServerCompletionCrossProjectCachedTables(t *testing.T) {
	t.Parallel()

	wsDir, cfgPath, lspOpts := setupTestWorkspace(t)
	lspOpts.CostEstimationEnabled = false
	lspOpts.CacheDir = t.TempDir()

	sharedStore, err := catalog.NewStore(lspOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sharedStore.Close() })

	sharedStore.PutTableList("project", "dataset", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "project", Dataset: "dataset", Table: "name"}, Type: catalog.TableTypeTable},
		{Ref: catalog.TableRef{Project: "project", Dataset: "dataset", Table: "name_another"}, Type: catalog.TableTypeTable},
	})
	sharedStore.PutTableList("other-proj", "sales", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "other-proj", Dataset: "sales", Table: "name_sales"}, Type: catalog.TableTypeView},
	})

	c := startTestServer(t, lsp.ServerOptions{
		ConfigPath:        cfgPath,
		DefaultLSPOptions: lspOpts,
		Store:             sharedStore,
	})

	initResp := c.call("initialize", defaultInitParams(wsDir))
	require.Nil(t, initResp.Error)
	c.notify("initialized", struct{}{})

	uri := pathToURI(filepath.Join(wsDir, "cross_project.sql"))
	text := "SELECT * FROM name"
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{URI: uri, LanguageID: "bqlang", Version: 1, Text: text},
	})

	wireByDetail := func(items []wireCompletionItem, detail string) wireCompletionItem {
		t.Helper()
		for _, it := range items {
			if it.Detail == detail {
				require.NotNil(t, it.TextEdit, "item %q has no textEdit", detail)

				return it
			}
		}

		t.Fatalf("no completion item with detail %q", detail)

		return wireCompletionItem{}
	}

	items := completeAt(t, c, uri, lsp.Position{Line: 0, Character: len(text)})

	exact := wireByDetail(items, "project.dataset.name")
	assert.Equal(t, "name", exact.Label)
	assert.Equal(t, "name project.dataset.name", exact.FilterText)
	assert.Equal(t, "SELECT * FROM project.dataset.name", applyWireEdit(text, *exact.TextEdit))

	another := wireByDetail(items, "project.dataset.name_another")
	assert.Equal(t, "name_another", another.Label)
	assert.Equal(t, "name_another project.dataset.name_another", another.FilterText)
	assert.Equal(t, "SELECT * FROM project.dataset.name_another", applyWireEdit(text, *another.TextEdit))

	hyphen := wireByDetail(items, "other-proj.sales.name_sales")
	assert.Equal(t, "name_sales", hyphen.Label)
	assert.Equal(t, "name_sales other-proj.sales.name_sales", hyphen.FilterText)
	assert.Equal(t, "SELECT * FROM `other-proj.sales.name_sales`", applyWireEdit(text, *hyphen.TextEdit))
}

func TestServerCompletionBacktickExpressionsRespectAsIs(t *testing.T) {
	t.Parallel()

	wsDir, cfgPath, lspOpts := setupTestWorkspace(t)
	lspOpts.CostEstimationEnabled = false
	lspOpts.CacheDir = t.TempDir()

	sharedStore, err := catalog.NewStore(lspOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sharedStore.Close() })

	sharedStore.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "project", Dataset: "dataset", Table: "orders"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "OrderID", Type: "INT64"},
			{Name: "First-Name", Type: "STRING"},
		},
	})

	c := startTestServer(t, lsp.ServerOptions{
		ConfigPath:        cfgPath,
		DefaultLSPOptions: lspOpts,
		Store:             sharedStore,
	})

	initResp := c.call("initialize", defaultInitParams(wsDir))
	require.Nil(t, initResp.Error)
	c.notify("initialized", struct{}{})

	cases := []struct {
		name   string
		before string
		char   int
		accept string
		want   string
	}{
		{
			name:   "unclosed dotted backtick",
			before: "-- bqlang: format.identifier_style = LOWER_CASE\nSELECT `s.  from `project.dataset.orders` as s",
			char:   len("SELECT `s."),
			accept: "OrderID",
			want:   "-- bqlang: format.identifier_style = LOWER_CASE\nSELECT `s`.`OrderID`  from `project.dataset.orders` as s",
		},
		{
			name:   "unclosed backtick after dot",
			before: "-- bqlang: format.identifier_style = LOWER_CASE\nSELECT s.`  from `project.dataset.orders` as s",
			char:   len("SELECT s.`"),
			accept: "OrderID",
			want:   "-- bqlang: format.identifier_style = LOWER_CASE\nSELECT s.`OrderID`  from `project.dataset.orders` as s",
		},
		{
			name:   "unquoted dot quotes hyphenated column AS_IS",
			before: "-- bqlang: format.identifier_style = LOWER_CASE\nSELECT s.  from `project.dataset.orders` as s",
			char:   len("SELECT s."),
			accept: "First-Name",
			want:   "-- bqlang: format.identifier_style = LOWER_CASE\nSELECT s.`First-Name`  from `project.dataset.orders` as s",
		},
	}

	for i, tc := range cases {
		uri := pathToURI(filepath.Join(wsDir, filepath.FromSlash(tc.name+".sql")))
		c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
			TextDocument: lsp.TextDocumentItem{URI: uri, LanguageID: "bqlang", Version: 1, Text: tc.before},
		})

		items := completeAt(t, c, uri, lsp.Position{Line: 1, Character: tc.char})
		chosen := wireItem(t, items, tc.accept)
		got := applyWireEdit(tc.before, *chosen.TextEdit)
		assert.Equal(t, tc.want, got, "case %d (%s)", i, tc.name)
	}
}
