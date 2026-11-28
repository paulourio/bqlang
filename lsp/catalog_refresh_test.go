package lsp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/lsp"
)

// schemaAPI serves tables.get for my-proj.analytics with mutable schemas.
type schemaAPI struct {
	mu       sync.Mutex
	cols     map[string][]string
	requests atomic.Int32
}

func (a *schemaAPI) set(table string, cols ...string) {
	a.mu.Lock()
	a.cols[table] = cols
	a.mu.Unlock()
}

func (a *schemaAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const prefix = "/projects/my-proj/datasets/analytics/tables/"
	name, ok := strings.CutPrefix(r.URL.Path, prefix)
	if !ok {
		http.NotFound(w, r)
		return
	}

	a.requests.Add(1)
	a.mu.Lock()
	cols, found := a.cols[name]
	a.mu.Unlock()
	if !found {
		http.NotFound(w, r)
		return
	}

	fields := make([]map[string]string, 0, len(cols))
	for _, c := range cols {
		fields = append(fields, map[string]string{"name": c, "type": "STRING"})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"tableReference": map[string]string{"projectId": "my-proj", "datasetId": "analytics", "tableId": name},
		"type":           "TABLE",
		"schema":         map[string]any{"fields": fields},
	})
}

type refreshFixture struct {
	c   *testClient
	api *schemaAPI
	uri string
	doc string
}

// startRefreshFixture opens "SELECT o. FROM orders AS o" and waits until the
// first fetch of orders, with columns amount, reached completion.
func startRefreshFixture(t *testing.T) *refreshFixture {
	t.Helper()

	api := &schemaAPI{cols: map[string][]string{"orders": {"amount"}, "users": {"id"}}}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)

	rest := catalog.NewRestClient(
		catalog.WithBaseURL(srv.URL),
		catalog.WithTokenProvider(func(context.Context) (string, error) { return "test-token", nil }),
	)

	wsDir := t.TempDir()
	cfgPath := filepath.Join(wsDir, ".bqfmt.toml")
	cfg := fmt.Sprintf(`
[lsp]
default_project = "my-proj"
default_dataset = "analytics"
cache_dir = %q
bigquery_api_enabled = true
cost_estimation_enabled = false
diagnostics_enabled = true
`, filepath.ToSlash(filepath.Join(wsDir, ".cache")))
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfg), 0o600))

	c := startTestServer(t, lsp.ServerOptions{
		ConfigPath:   cfgPath,
		StoreOptions: []catalog.StoreOption{catalog.WithRestClient(rest)},
	})
	initResp := c.call("initialize", defaultInitParams(wsDir))
	require.Nil(t, initResp.Error)
	c.notify("initialized", struct{}{})

	f := &refreshFixture{c: c, api: api, uri: pathToURI(filepath.Join(wsDir, "orders.sql")), doc: "SELECT o. FROM orders AS o"}
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{URI: f.uri, LanguageID: "bqlang", Version: 1, Text: f.doc},
	})

	require.Eventually(t, func() bool {
		return slices.Contains(f.columns(t), "amount")
	}, 10*time.Second, 10*time.Millisecond, "the first fetch of orders never reached completion")

	return f
}

// columns returns the labels completed after "o.".
func (f *refreshFixture) columns(t *testing.T) []string {
	t.Helper()

	var labels []string
	for _, it := range completeAt(t, f.c, f.uri, lsp.Position{Line: 0, Character: len("SELECT o.")}) {
		labels = append(labels, it.Label)
	}

	return labels
}

func (f *refreshFixture) tableHover(t *testing.T) string {
	t.Helper()

	resp := f.c.call("textDocument/hover", lsp.HoverParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: f.uri},
		Position:     lsp.Position{Line: 0, Character: strings.Index(f.doc, "orders") + 1},
	})
	require.Nil(t, resp.Error)

	var h struct {
		Contents struct {
			Value string `json:"value"`
		} `json:"contents"`
	}
	require.NoError(t, json.Unmarshal(resp.Result, &h))

	return h.Contents.Value
}

func (f *refreshFixture) execute(t *testing.T, command string, args ...any) lsp.RPCMessage {
	t.Helper()

	raw := make([]json.RawMessage, 0, len(args))
	for _, a := range args {
		b, err := json.Marshal(a)
		require.NoError(t, err)
		raw = append(raw, b)
	}

	return f.c.call("workspace/executeCommand", lsp.ExecuteCommandParams{Command: command, Arguments: raw})
}

func (f *refreshFixture) semanticRefreshCount() int {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()

	n := 0
	for _, req := range f.c.serverRequests {
		if req.Method == "workspace/semanticTokens/refresh" {
			n++
		}
	}

	return n
}

// requireSchemaChangeHidden changes the orders schema in BigQuery and checks
// that hover and completion keep the cached one.
func (f *refreshFixture) requireSchemaChangeHidden(t *testing.T) {
	t.Helper()

	f.api.set("orders", "amount", "region")
	requests := f.api.requests.Load()

	assert.NotContains(t, f.columns(t), "region", "completion must keep the cached schema before a refresh")
	hover := f.tableHover(t)
	assert.Contains(t, hover, "`amount`")
	assert.NotContains(t, hover, "region", "hover must keep the cached schema before a refresh")
	assert.Equal(t, requests, f.api.requests.Load(), "nothing refetches before a refresh")
}

func (f *refreshFixture) requireNewSchemaVisible(t *testing.T) {
	t.Helper()

	require.Eventually(t, func() bool {
		return slices.Contains(f.columns(t), "region")
	}, 10*time.Second, 10*time.Millisecond, "completion never showed the refreshed schema")
	assert.Contains(t, f.tableHover(t), "`region`")
}

func TestServerRefreshTableCommand(t *testing.T) {
	t.Parallel()

	f := startRefreshFixture(t)
	f.requireSchemaChangeHidden(t)
	diagsBefore := f.c.diagCount(f.uri)
	refreshesBefore := f.semanticRefreshCount()

	resp := f.execute(t, lsp.CommandRefreshTable, "`my-proj.analytics.orders`")
	require.Nil(t, resp.Error)
	var stats catalog.RefreshStats
	require.NoError(t, json.Unmarshal(resp.Result, &stats))
	assert.Equal(t, catalog.RefreshStats{Queued: 1}, stats)

	f.requireNewSchemaVisible(t)
	_ = f.c.waitDiagnostics(f.uri, diagsBefore)
	require.Eventually(t, func() bool {
		return f.semanticRefreshCount() > refreshesBefore
	}, 10*time.Second, 10*time.Millisecond, "the refresh must ask the client to refresh semantic tokens")

	// The object form names the table by parts and limits the refresh to the
	// document's catalog.
	resp = f.execute(t, lsp.CommandRefreshTable, map[string]string{"tableId": "orders", "uri": f.uri})
	require.Nil(t, resp.Error)
}

func TestServerRefreshCatalogCommand(t *testing.T) {
	t.Parallel()

	f := startRefreshFixture(t)
	f.requireSchemaChangeHidden(t)
	requests := f.api.requests.Load()
	diagsBefore := f.c.diagCount(f.uri)

	resp := f.execute(t, lsp.CommandRefreshCatalog)
	require.Nil(t, resp.Error)
	var stats catalog.RefreshStats
	require.NoError(t, json.Unmarshal(resp.Result, &stats))
	assert.Equal(t, catalog.RefreshStats{Stale: 1}, stats, "only orders was fetched, so only orders is cached")

	// With no further request from the client, the open document is analyzed
	// again, which looks up orders and starts its refetch, and its
	// diagnostics are republished.
	_ = f.c.waitDiagnostics(f.uri, diagsBefore)
	require.Eventually(t, func() bool {
		return f.api.requests.Load() > requests
	}, 10*time.Second, 10*time.Millisecond, "re-analyzing the open document must refetch orders")

	f.requireNewSchemaVisible(t)
}

func TestServerRefreshTableCommandErrors(t *testing.T) {
	t.Parallel()

	f := startRefreshFixture(t)

	cases := []struct {
		name string
		args []any
	}{
		{name: "no argument"},
		{name: "empty segment", args: []any{"my-proj..orders"}},
		{name: "number", args: []any{42}},
		{name: "unknown document", args: []any{map[string]string{"table": "orders", "uri": "file:///nope.sql"}}},
	}
	for _, tc := range cases {
		resp := f.execute(t, lsp.CommandRefreshTable, tc.args...)
		require.NotNil(t, resp.Error, tc.name)
		assert.Equal(t, lsp.ErrCodeInvalidParams, resp.Error.Code, tc.name)
	}
}
