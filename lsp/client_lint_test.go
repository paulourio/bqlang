package lsp_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/lsp"
)

// clientLintDoc triggers CV04 (on by default) and CV08 (opt-in).
const clientLintDoc = "SELECT COUNT(1) AS n FROM a RIGHT JOIN b ON a.id = b.id\n"

func lintCodes(d lsp.PublishDiagnosticsParams, codes ...string) []string {
	var out []string
	for _, diag := range d.Diagnostics {
		if slices.Contains(codes, diag.Code) {
			out = append(out, diag.Code)
		}
	}

	slices.Sort(out)

	return out
}

// waitLintCodes waits until the latest diagnostics for uri carry exactly
// want among codes. A configuration change can follow a publish that the
// previous step already caused, so the first new publish may be stale.
func waitLintCodes(t *testing.T, c *testClient, uri string, want []string, codes ...string) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for {
		cur := c.diagCount(uri)
		if cur == 0 {
			c.waitDiagnostics(uri, 0)

			continue
		}

		got := lintCodes(c.waitDiagnostics(uri, cur-1), codes...)
		if slices.Equal(got, want) {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("diagnostics on %s carry %v, want %v", uri, got, want)
		}

		c.waitDiagnostics(uri, cur)
	}
}

func startClientLintServer(t *testing.T, wsDir string, initOpts map[string]any) (*testClient, string) {
	t.Helper()

	raw, err := json.Marshal(initOpts)
	require.NoError(t, err)

	c := startTestServer(t, lsp.ServerOptions{})
	resp := c.call("initialize", lsp.InitializeParams{RootURI: costFileURI(wsDir), InitializationOptions: raw})
	require.Nil(t, resp.Error)
	c.notify("initialized", map[string]any{})

	return c, costFileURI(filepath.Join(wsDir, "q.sql"))
}

// TestClientLintSettingsSelectRules follows the client's lint selection
// through initialize and didChangeConfiguration.
func TestClientLintSettingsSelectRules(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	c, uri := startClientLintServer(t, wsDir, map[string]any{"lint": map[string]any{"ignore": []string{"CV04"}}})

	cur := c.diagCount(uri)
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{URI: uri, LanguageID: "bqlang", Version: 1, Text: clientLintDoc},
	})
	assert.Empty(t, lintCodes(c.waitDiagnostics(uri, cur), "CV04", "CV08"), "initializationOptions ignore CV04, and CV08 is opt-in")

	// New settings replace the old ones: the ignore is gone and a rule set
	// opts into CV08.
	c.notify("workspace/didChangeConfiguration", lsp.DidChangeConfigurationParams{
		Settings: json.RawMessage(`{"bqpls": {"lint": {"extendSelect": ["@no-catalog"]}}}`),
	})
	waitLintCodes(t, c, uri, []string{"CV04", "CV08"}, "CV04", "CV08")

	// Settings without a lint object return to the defaults.
	c.notify("workspace/didChangeConfiguration", lsp.DidChangeConfigurationParams{Settings: json.RawMessage(`{}`)})
	waitLintCodes(t, c, uri, []string{"CV04"}, "CV04", "CV08")
}

// TestFolderLintConfigWinsOverClientLint keeps the documented precedence:
// the folder's [lint] table overrides the client's lint settings.
func TestFolderLintConfigWinsOverClientLint(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(wsDir, bqconfig.DirName), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(wsDir, bqconfig.DirName, "config.toml"),
		[]byte("[lint]\nselect = [\"CV04\", \"CV08\"]\n"), 0o600))

	c, uri := startClientLintServer(t, wsDir, map[string]any{"lint": map[string]any{"ignore": []string{"CV04", "CV08"}}})

	cur := c.diagCount(uri)
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{URI: uri, LanguageID: "bqlang", Version: 1, Text: clientLintDoc},
	})
	assert.Equal(t, []string{"CV04", "CV08"}, lintCodes(c.waitDiagnostics(uri, cur), "CV04", "CV08"))
}
