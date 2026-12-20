package lsp_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/lsp"
)

func formatViaLSP(
	t *testing.T,
	c *testClient,
	uri, text string,
	opts lsp.FormattingOptions,
) string {
	t.Helper()

	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{
			URI:        uri,
			LanguageID: "bqlang",
			Version:    1,
			Text:       text,
		},
	})

	resp := c.call("textDocument/formatting", lsp.DocumentFormattingParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: uri},
		Options:      opts,
	})
	require.Nil(t, resp.Error)

	var edits []lsp.TextEdit
	require.NoError(t, json.Unmarshal(resp.Result, &edits))

	formatted := applyLSPTextEdits(t, text, edits)

	// Verify idempotency on a second formatting pass.
	if formatted != text {
		c.notify("textDocument/didChange", lsp.DidChangeTextDocumentParams{
			TextDocument: lsp.VersionedTextDocumentIdentifier{URI: uri, Version: 2},
			ContentChanges: []lsp.TextDocumentContentChangeEvent{
				{Text: formatted},
			},
		})

		resp2 := c.call("textDocument/formatting", lsp.DocumentFormattingParams{
			TextDocument: lsp.TextDocumentIdentifier{URI: uri},
			Options:      opts,
		})
		require.Nil(t, resp2.Error)

		var edits2 []lsp.TextEdit
		require.NoError(t, json.Unmarshal(resp2.Result, &edits2))
		assert.Empty(t, edits2, "second formatting pass must be idempotent")
	}

	c.notify("textDocument/didClose", lsp.DidCloseTextDocumentParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: uri},
	})

	return formatted
}

func startFormattingServer(t *testing.T, ws string) *testClient {
	t.Helper()

	lspOpts := bqconfig.DefaultLSPOptions()
	lspOpts.BigQueryAPIEnabled = false
	lspOpts.DiagnosticsEnabled = false

	c := startTestServer(t, lsp.ServerOptions{DefaultLSPOptions: lspOpts})
	initResp := c.call("initialize", lsp.InitializeParams{
		RootURI: pathToURI(ws),
	})
	require.Nil(t, initResp.Error)
	c.notify("initialized", map[string]any{})

	return c
}

func TestLSPFormattingOptions(t *testing.T) {
	t.Setenv(bqconfig.UserConfigEnv, "")

	const tableSQL = "CREATE TABLE t (id INT64, name STRING)"

	t.Run("tabSize_used_as_fallback_when_no_config_exists", func(t *testing.T) {
		ws := t.TempDir()
		c := startFormattingServer(t, ws)

		got := formatViaLSP(t, c, pathToURI(filepath.Join(ws, "q.sql")), tableSQL, lsp.FormattingOptions{
			TabSize:      4,
			InsertSpaces: true,
		})
		assert.Equal(t, "CREATE TABLE t\n(\n    id   INT64,\n    name STRING\n)\n", got)
	})

	t.Run("tabSize_used_when_config_omits_indentation", func(t *testing.T) {
		ws := t.TempDir()
		cfgPath := bqconfig.FolderConfigPath(ws)
		require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o750))
		require.NoError(t, os.WriteFile(cfgPath, []byte("[format]\nkeyword_style = \"LOWER_CASE\"\n"), 0o600))

		c := startFormattingServer(t, ws)

		got := formatViaLSP(t, c, pathToURI(filepath.Join(ws, "q.sql")), tableSQL, lsp.FormattingOptions{
			TabSize:      4,
			InsertSpaces: true,
		})
		assert.Equal(t, "create table t\n(\n    id   INT64,\n    name STRING\n)\n", got)
	})

	t.Run("config_indentation_overrides_tabSize", func(t *testing.T) {
		ws := t.TempDir()
		cfgPath := bqconfig.FolderConfigPath(ws)
		require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o750))
		require.NoError(t, os.WriteFile(cfgPath, []byte("[format]\nindentation = 2\n"), 0o600))

		c := startFormattingServer(t, ws)

		got := formatViaLSP(t, c, pathToURI(filepath.Join(ws, "q.sql")), tableSQL, lsp.FormattingOptions{
			TabSize:      4,
			InsertSpaces: true,
		})
		assert.Equal(t, "CREATE TABLE t\n(\n  id   INT64,\n  name STRING\n)\n", got)
	})

	t.Run("style_overlay_indentation_overrides_tabSize", func(t *testing.T) {
		ws := t.TempDir()
		cfgPath := bqconfig.FolderConfigPath(ws)
		require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o750))
		require.NoError(t, os.WriteFile(cfgPath, []byte(
			"[[format.styles]]\nname = \"models\"\ninclude = \"models/*.sql\"\n[format.styles.options]\nindentation = 3\n",
		), 0o600))

		c := startFormattingServer(t, ws)

		modelGot := formatViaLSP(t, c, pathToURI(filepath.Join(ws, "models", "m.sql")), tableSQL, lsp.FormattingOptions{
			TabSize:      4,
			InsertSpaces: true,
		})
		assert.Equal(t, "CREATE TABLE t\n(\n   id   INT64,\n   name STRING\n)\n", modelGot)

		otherGot := formatViaLSP(t, c, pathToURI(filepath.Join(ws, "other.sql")), tableSQL, lsp.FormattingOptions{
			TabSize:      4,
			InsertSpaces: true,
		})
		assert.Equal(t, "CREATE TABLE t\n(\n    id   INT64,\n    name STRING\n)\n", otherGot)
	})

	t.Run("in_file_directive_overrides_tabSize", func(t *testing.T) {
		ws := t.TempDir()
		c := startFormattingServer(t, ws)

		src := "-- bqlang: format.indentation = 3\n" + tableSQL
		got := formatViaLSP(t, c, pathToURI(filepath.Join(ws, "q.sql")), src, lsp.FormattingOptions{
			TabSize:      4,
			InsertSpaces: true,
		})
		assert.Equal(t, "-- bqlang: format.indentation = 3\nCREATE TABLE t\n(\n   id   INT64,\n   name STRING\n)\n", got)
	})

	t.Run("insertFinalNewline_false_omits_added_newline_when_input_has_none", func(t *testing.T) {
		ws := t.TempDir()
		c := startFormattingServer(t, ws)

		noNL := formatViaLSP(t, c, pathToURI(filepath.Join(ws, "a.sql")), "select 1", lsp.FormattingOptions{
			TabSize:            2,
			InsertSpaces:       true,
			InsertFinalNewline: new(false),
		})
		assert.Equal(t, "SELECT 1", noNL)

		withNL := formatViaLSP(t, c, pathToURI(filepath.Join(ws, "b.sql")), "select 1\n", lsp.FormattingOptions{
			TabSize:            2,
			InsertSpaces:       true,
			InsertFinalNewline: new(false),
		})
		assert.Equal(t, "SELECT 1\n", withNL)

		forcedNL := formatViaLSP(t, c, pathToURI(filepath.Join(ws, "c.sql")), "select 1", lsp.FormattingOptions{
			TabSize:            2,
			InsertSpaces:       true,
			InsertFinalNewline: new(true),
		})
		assert.Equal(t, "SELECT 1\n", forcedNL)
	})

	t.Run("trimFinalNewlines_controls_extra_trailing_newlines", func(t *testing.T) {
		ws := t.TempDir()
		c := startFormattingServer(t, ws)

		for i, endings := range []string{"\n\n\n", "\r\n\r\n\r\n", "\n\r\n\n", "\r\r\r"} {
			for _, trim := range []bool{false, true} {
				uri := pathToURI(filepath.Join(ws, fmt.Sprintf("q%d_%t.sql", i, trim)))
				got := formatViaLSP(t, c, uri, "select 1"+endings, lsp.FormattingOptions{
					TabSize: 2, InsertSpaces: true, TrimFinalNewlines: new(trim),
				})
				want := "SELECT 1\n\n\n"
				if trim {
					want = "SELECT 1\n"
				}
				assert.Equal(t, want, got, "endings=%q trim=%t", endings, trim)
			}
		}
	})

	t.Run("trimTrailingWhitespace_true_removes_trailing_spaces", func(t *testing.T) {
		ws := t.TempDir()
		c := startFormattingServer(t, ws)

		got := formatViaLSP(t, c, pathToURI(filepath.Join(ws, "a.sql")), "select 1   \n", lsp.FormattingOptions{
			TabSize:                2,
			InsertSpaces:           true,
			TrimTrailingWhitespace: new(true),
		})
		assert.Equal(t, "SELECT 1\n", got)
	})
}
