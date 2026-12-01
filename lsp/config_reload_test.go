package lsp_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/lsp"
)

const duplicateAliasSQL = "SELECT a FROM t AS x JOIN u AS x ON TRUE;\n"

// openWithFolderConfig starts a server over a folder whose
// .bqlang/config.toml reports AL04, and opens one query below it.
func openWithFolderConfig(t *testing.T, caps lsp.ClientCapabilities) (*testClient, string, string) {
	t.Helper()

	dir := t.TempDir()
	cfgPath := bqconfig.FolderConfigPath(dir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o750))
	require.NoError(t, os.WriteFile(cfgPath, []byte(reportAL04), 0o600))

	loader, err := bqconfig.NewLoader("", bqconfig.WithUserConfig(filepath.Join(t.TempDir(), "bqlang", bqconfig.FileName)))
	require.NoError(t, err)

	c := startTestServer(t, lsp.ServerOptions{Loader: loader})
	initResp := c.call("initialize", lsp.InitializeParams{RootURI: costFileURI(dir), Capabilities: caps})
	require.Nil(t, initResp.Error)
	c.notify("initialized", map[string]any{})

	uri := costFileURI(filepath.Join(dir, "q.sql"))
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{URI: uri, LanguageID: "bqlang", Version: 1, Text: duplicateAliasSQL},
	})

	return c, uri, cfgPath
}

func hasAL04(p lsp.PublishDiagnosticsParams) bool {
	return slices.ContainsFunc(p.Diagnostics, func(d lsp.Diagnostic) bool { return d.Code == "AL04" })
}

const (
	reportAL04 = "[lint]\nenabled = true\nselect = [\"AL04\"]\n"
	ignoreAL04 = "[lint]\nenabled = true\nselect = [\"AL04\"]\nignore = [\"AL04\"]\n"
)

// TestConfigEditedOutsideTheClient covers a configuration file changed by
// another program: the open document keeps its old diagnostics until the
// client reports the change, by a watched-file event or by bqpls/reloadConfig.
func TestConfigEditedOutsideTheClient(t *testing.T) {
	t.Parallel()

	triggers := map[string]func(c *testClient, cfgPath string){
		"bqpls/reloadConfig": func(c *testClient, _ string) {
			c.notify("bqpls/reloadConfig", map[string]any{})
		},
		"workspace/didChangeWatchedFiles": func(c *testClient, cfgPath string) {
			c.notify("workspace/didChangeWatchedFiles", lsp.DidChangeWatchedFilesParams{
				Changes: []lsp.FileEvent{{URI: costFileURI(cfgPath), Type: 2}},
			})
		},
	}

	for name, trigger := range triggers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c, uri, cfgPath := openWithFolderConfig(t, lsp.ClientCapabilities{})
			c.waitDiagMatching(uri, hasAL04)

			require.NoError(t, os.WriteFile(cfgPath, []byte(ignoreAL04), 0o600))
			trigger(c, cfgPath)

			c.waitDiagMatching(uri, func(p lsp.PublishDiagnosticsParams) bool { return !hasAL04(p) })
		})
	}
}

func TestWatchedFileEventForOtherFilesIsIgnored(t *testing.T) {
	t.Parallel()

	c, uri, cfgPath := openWithFolderConfig(t, lsp.ClientCapabilities{})
	c.waitDiagMatching(uri, hasAL04)

	require.NoError(t, os.WriteFile(cfgPath, []byte(ignoreAL04), 0o600))
	before := c.diagCount(uri)
	c.notify("workspace/didChangeWatchedFiles", lsp.DidChangeWatchedFilesParams{
		Changes: []lsp.FileEvent{{URI: costFileURI(filepath.Join(filepath.Dir(filepath.Dir(cfgPath)), "other.sql")), Type: 2}},
	})

	// A round trip through the dispatcher orders the check after the event.
	resp := c.call("textDocument/documentSymbol", lsp.DocumentSymbolParams{TextDocument: lsp.TextDocumentIdentifier{URI: uri}})
	require.Nil(t, resp.Error)
	assert.Equal(t, before, c.diagCount(uri), "no reload for a file that is not configuration")
}

func TestConfigWatchersRegistered(t *testing.T) {
	t.Parallel()

	caps := lsp.ClientCapabilities{Workspace: &lsp.WorkspaceClientCapabilities{
		DidChangeWatchedFiles: &lsp.DidChangeWatchedFilesClientCapabilities{DynamicRegistration: true, RelativePatternSupport: true},
	}}
	c, _, _ := openWithFolderConfig(t, caps)
	c.waitServerRequest("client/registerCapability")

	c.mu.Lock()
	defer c.mu.Unlock()

	var params struct {
		Registrations []struct {
			Method          string `json:"method"`
			RegisterOptions struct {
				Watchers []struct {
					GlobPattern json.RawMessage `json:"globPattern"`
				} `json:"watchers"`
			} `json:"registerOptions"`
		} `json:"registrations"`
	}

	for _, req := range c.serverRequests {
		if req.Method == "client/registerCapability" {
			require.NoError(t, json.Unmarshal(req.Params, &params))
		}
	}

	require.Len(t, params.Registrations, 1)
	reg := params.Registrations[0]
	assert.Equal(t, "workspace/didChangeWatchedFiles", reg.Method)

	var globs []string
	for _, w := range reg.RegisterOptions.Watchers {
		globs = append(globs, string(w.GlobPattern))
	}

	assert.Contains(t, globs, `"**/.bqlang/config.toml"`)
	assert.NotContains(t, globs, `"**/.bqfmt.toml"`)
	assert.Len(t, globs, 2, "plus a relative pattern for the user file")
}

func TestConfigWatchersNotRegisteredWithoutClientSupport(t *testing.T) {
	t.Parallel()

	c, uri, _ := openWithFolderConfig(t, lsp.ClientCapabilities{})
	c.waitDiagMatching(uri, hasAL04)

	c.mu.Lock()
	defer c.mu.Unlock()

	for _, req := range c.serverRequests {
		assert.NotEqual(t, "client/registerCapability", req.Method)
	}
}
