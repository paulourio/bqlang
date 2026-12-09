package lsp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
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

type wireCompletionList struct {
	IsIncomplete bool                 `json:"isIncomplete"`
	Items        []wireCompletionItem `json:"items"`
}

func completeListAt(t *testing.T, c *testClient, uri string, pos lsp.Position) wireCompletionList {
	t.Helper()

	resp := c.call("textDocument/completion", lsp.CompletionParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: uri},
		Position:     pos,
	})
	require.Nil(t, resp.Error)

	var list wireCompletionList
	require.NoError(t, json.Unmarshal(resp.Result, &list))

	return list
}

func completeAt(t *testing.T, c *testClient, uri string, pos lsp.Position) []wireCompletionItem {
	t.Helper()

	return completeListAt(t, c, uri, pos).Items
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

func waitCatalogSearches(
	t *testing.T,
	c *testClient,
	uri string,
	pred func([]lsp.CatalogSearchProgress) bool,
) []lsp.CatalogSearchProgress {
	t.Helper()

	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()

	for {
		c.mu.Lock()
		hist := append([]lsp.CatalogSearchProgress(nil), c.catalogSearches[uri]...)
		c.mu.Unlock()
		if pred(hist) {
			return hist
		}

		select {
		case <-c.searchSig:
		case <-deadline.C:
			t.Fatalf("timed out waiting for bqpls/catalogSearch on %s (got %+v)", uri, hist)

			return nil
		}
	}
}

func TestServerCompletionCatalogSearchProgress(t *testing.T) {
	t.Parallel()

	wsDir, cfgPath, baseOpts := setupTestWorkspace(t)
	cacheDir := t.TempDir()
	now := time.Now()
	seedClock := now.Add(-2 * time.Hour)

	// Seed a 2-hour-old cache.db (> 5m cache_ttl_seconds, < 30d SWR retention)
	// with 2 known datasets, only 1 of which has its table list indexed.
	seedOpts := bqconfig.CloneOrDefaultLSPOptions(baseOpts)
	seedOpts.DefaultProject = "proj-a"
	seedOpts.DefaultDataset = ""
	seedOpts.CacheDir = cacheDir
	seedOpts.CacheTTLSeconds = 300
	seedOpts.BigQueryAPIEnabled = false

	seedStore, err := catalog.NewStore(seedOpts, catalog.WithClock(func() time.Time { return seedClock }))
	require.NoError(t, err)
	seedStore.PutProjects([]catalog.ProjectSummary{{ID: "proj-a"}})
	seedStore.PutDatasetList("proj-a", []catalog.DatasetSummary{
		{Ref: catalog.DatasetRef{Project: "proj-a", Dataset: "analytics"}},
		{Ref: catalog.DatasetRef{Project: "proj-a", Dataset: "billing"}},
	})
	seedStore.PutTableList("proj-a", "analytics", []catalog.TableSummary{
		{Ref: catalog.TableRef{Project: "proj-a", Dataset: "analytics", Table: "accounts"}, Type: catalog.TableTypeTable},
	})
	require.NoError(t, seedStore.Close())

	// Mock BigQuery REST API that fills the unindexed billing dataset and an unlisted project.
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/proj-a/datasets/billing/tables":
			_, _ = w.Write([]byte(`{"tables":[{"tableReference":{"projectId":"proj-a","datasetId":"billing","tableId":"bills_summary"},"type":"TABLE"}]}`))
		case "/projects/unlisted-proj/datasets":
			_, _ = w.Write([]byte(`{"datasets":[{"datasetReference":{"projectId":"unlisted-proj","datasetId":"raw_data"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	liveOpts := bqconfig.CloneOrDefaultLSPOptions(seedOpts)
	liveOpts.BigQueryAPIEnabled = true
	liveOpts.CostEstimationEnabled = false

	sharedStore, err := catalog.NewStore(
		liveOpts,
		catalog.WithClock(func() time.Time { return now }),
		catalog.WithRestClient(catalog.NewRestClient(
			catalog.WithBaseURL(apiSrv.URL),
			catalog.WithHTTPClient(apiSrv.Client()),
			catalog.WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sharedStore.Close() })

	c := startTestServer(t, lsp.ServerOptions{
		ConfigPath:        cfgPath,
		DefaultLSPOptions: liveOpts,
		Store:             sharedStore,
	})

	initResp := c.call("initialize", defaultInitParams(wsDir))
	require.Nil(t, initResp.Error)

	var initRes lsp.InitializeResult
	require.NoError(t, json.Unmarshal(initResp.Result, &initRes))
	require.NotNil(t, initRes.Capabilities.Experimental)
	assert.True(t, initRes.Capabilities.Experimental.BQPLSCatalogSearch)

	c.notify("initialized", struct{}{})

	// 1. Cached hits first, then background live fill updates coverage and cache.db.
	uriCached := pathToURI(filepath.Join(wsDir, "cached_then_live.sql"))
	textCached := "SELECT * FROM a"
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{URI: uriCached, LanguageID: "bqlang", Version: 1, Text: textCached},
	})

	items := completeAt(t, c, uriCached, lsp.Position{Line: 0, Character: len(textCached)})
	var labels []string
	for _, it := range items {
		labels = append(labels, it.Label)
	}
	assert.Contains(t, labels, "accounts", "cached SWR hit must be returned immediately")

	hist := waitCatalogSearches(t, c, uriCached, func(h []lsp.CatalogSearchProgress) bool {
		return len(h) >= 2 && h[len(h)-1].Phase == catalog.SearchPhaseDone
	})
	assert.Equal(t, catalog.SearchPhaseLocal, hist[0].Phase)
	assert.Equal(t, "a", hist[0].Query)
	assert.Equal(t, 1, hist[0].Coverage.IndexedDatasets)
	assert.Equal(t, 2, hist[0].Coverage.KnownDatasets)

	last := hist[len(hist)-1]
	assert.Equal(t, catalog.SearchPhaseDone, last.Phase)
	assert.Equal(t, 2, last.Coverage.IndexedDatasets)

	// The background fill populated billing; a follow-up completion sees bills_summary immediately.
	uriFollow := pathToURI(filepath.Join(wsDir, "after_fill.sql"))
	textFollow := "SELECT * FROM bills"
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{URI: uriFollow, LanguageID: "bqlang", Version: 1, Text: textFollow},
	})
	followItems := completeAt(t, c, uriFollow, lsp.Position{Line: 0, Character: len(textFollow)})
	var followDetails []string
	for _, it := range followItems {
		followDetails = append(followDetails, it.Detail)
	}
	assert.Contains(t, followDetails, "proj-a.billing.bills_summary")

	// 2. Cold miss on an unlisted project runs live fill synchronously and emits local -> done.
	uriCold := pathToURI(filepath.Join(wsDir, "cold_unlisted.sql"))
	textCold := "SELECT * FROM unlisted-proj."
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{URI: uriCold, LanguageID: "bqlang", Version: 1, Text: textCold},
	})
	coldItems := completeAt(t, c, uriCold, lsp.Position{Line: 0, Character: len(textCold)})
	var coldLabels []string
	for _, it := range coldItems {
		coldLabels = append(coldLabels, it.Label)
	}
	assert.Contains(t, coldLabels, "raw_data")

	coldHist := waitCatalogSearches(t, c, uriCold, func(h []lsp.CatalogSearchProgress) bool {
		return len(h) >= 2 && h[len(h)-1].Phase == catalog.SearchPhaseDone
	})
	assert.Equal(t, catalog.SearchPhaseLocal, coldHist[0].Phase)
	assert.Equal(t, catalog.SearchPhaseDone, coldHist[len(coldHist)-1].Phase)
	assert.GreaterOrEqual(t, coldHist[len(coldHist)-1].Matches, 1)
}

func TestServerCompletionAfterClosedBacktickAndFromTable(t *testing.T) {
	t.Parallel()

	wsDir, cfgPath, lspOpts := setupTestWorkspace(t)
	lspOpts.CostEstimationEnabled = false
	c := startTestServer(t, lsp.ServerOptions{ConfigPath: cfgPath, DefaultLSPOptions: lspOpts})

	initResp := c.call("initialize", defaultInitParams(wsDir))
	require.Nil(t, initResp.Error)
	c.notify("initialized", struct{}{})

	openAndComplete := func(name, text string) []wireCompletionItem {
		uri := pathToURI(filepath.Join(wsDir, name))
		c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
			TextDocument: lsp.TextDocumentItem{URI: uri, LanguageID: "bqlang", Version: 1, Text: text},
		})

		return completeAt(t, c, uri, lsp.Position{Line: 0, Character: len(text)})
	}

	// Closing backtick fires the "`" trigger character and must return no completions.
	assert.Empty(t, openAndComplete("closed_from.sql", "FROM `events`"))
	assert.Empty(t, openAndComplete("closed_select_from.sql", "SELECT * FROM `events`"))
	assert.Empty(t, openAndComplete("explicit_as.sql", "SELECT * FROM `events` AS "))

	// After space following FROM `events`, only post-FROM clause keywords are offered.
	items := openAndComplete("after_from_space.sql", "SELECT * FROM `events` ")
	labels := make([]string, 0, len(items))
	for _, it := range items {
		labels = append(labels, it.Label)
	}
	assert.Contains(t, labels, "WHERE")
	assert.Contains(t, labels, "AS")
	assert.NotContains(t, labels, "ABS")
	assert.NotContains(t, labels, "COALESCE")
	assert.NotContains(t, labels, "event_date")
}

func TestServerCompletionSearchesBeyondCache(t *testing.T) {
	t.Parallel()

	itemLabels := func(items []wireCompletionItem) []string {
		out := make([]string, 0, len(items))
		for _, it := range items {
			out = append(out, it.Label)
		}

		return out
	}

	// Behaviour 1 & 2:
	// - Empty prefix sends zero API requests even when DefaultProject/DefaultDataset
	//   listings are uncached.
	// - Non-empty prefix "a" whose only cached hit is a1 (and even with a matching
	//   CTE a_cte and complete local coverage for known projects) still runs the
	//   live phase of Store.Search and returns uncached a2 once done lands.
	// - Repeated completion for "a" after done reuses the finished search (0 extra calls).
	t.Run("cached a1 discovers uncached a2 and empty prefix sends no API request", func(t *testing.T) {
		t.Parallel()

		wsDir, cfgPath, baseOpts := setupTestWorkspace(t)
		cacheDir := t.TempDir()

		var totalCalls atomic.Int32
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			totalCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/projects/proj-a/datasets":
				_, _ = w.Write([]byte(`{"datasets":[
					{"datasetReference":{"projectId":"proj-a","datasetId":"analytics"}},
					{"datasetReference":{"projectId":"proj-a","datasetId":"billing"}}
				]}`))
			case "/projects/proj-a/datasets/billing/tables":
				_, _ = w.Write([]byte(`{"tables":[
					{"tableReference":{"projectId":"proj-a","datasetId":"billing","tableId":"a2"},"type":"TABLE"}
				]}`))
			case "/projects/proj-b/datasets":
				_, _ = w.Write([]byte(`{"datasets":[
					{"datasetReference":{"projectId":"proj-b","datasetId":"sales"}}
				]}`))
			case "/projects/proj-b/datasets/sales/tables":
				_, _ = w.Write([]byte(`{"tables":[
					{"tableReference":{"projectId":"proj-b","datasetId":"sales","tableId":"a3"},"type":"TABLE"}
				]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer apiSrv.Close()

		liveOpts := bqconfig.CloneOrDefaultLSPOptions(baseOpts)
		liveOpts.DefaultProject = "proj-a"
		liveOpts.DefaultDataset = "analytics"
		liveOpts.CacheDir = cacheDir
		liveOpts.CacheTTLSeconds = 3600
		liveOpts.BigQueryAPIEnabled = true
		liveOpts.CostEstimationEnabled = false

		store, err := catalog.NewStore(
			liveOpts,
			catalog.WithRestClient(catalog.NewRestClient(
				catalog.WithBaseURL(apiSrv.URL),
				catalog.WithHTTPClient(apiSrv.Client()),
				catalog.WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
			)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		// Cache only table a1 in proj-a.analytics; proj-b is a priority project
		// whose dataset/table listings have not been cached yet.
		store.PutTableList("proj-a", "analytics", []catalog.TableSummary{
			{Ref: catalog.TableRef{Project: "proj-a", Dataset: "analytics", Table: "a1"}, Type: catalog.TableTypeTable},
		})
		store.SetIndexConfig(catalog.IndexConfig{
			PriorityProjects: []string{"proj-b"},
		})

		c := startTestServer(t, lsp.ServerOptions{
			ConfigPath:        cfgPath,
			DefaultLSPOptions: liveOpts,
			Store:             store,
		})
		require.Nil(t, c.call("initialize", defaultInitParams(wsDir)).Error)
		c.notify("initialized", struct{}{})

		// 1. Empty prefix ("FROM " and "FROM `") must send ZERO API requests.
		for _, tc := range []struct {
			name, text string
		}{
			{"empty_unquoted", "SELECT * FROM "},
			{"empty_backtick", "SELECT * FROM `"},
		} {
			uri := pathToURI(filepath.Join(wsDir, tc.name+".sql"))
			c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
				TextDocument: lsp.TextDocumentItem{URI: uri, LanguageID: "bqlang", Version: 1, Text: tc.text},
			})
			list := completeListAt(t, c, uri, lsp.Position{Line: 0, Character: len(tc.text)})
			assert.True(t, list.IsIncomplete)
			assert.Contains(t, itemLabels(list.Items), "a1")
		}
		assert.Zero(t, totalCalls.Load(), "empty prefix must send no API requests")

		// 2. Non-empty prefix "a" with cached hit a1 AND matching CTE a_cte:
		// returns a1 at once, marks incomplete, and runs live Store.Search in background.
		uriA := pathToURI(filepath.Join(wsDir, "prefix_a.sql"))
		textA := "WITH a_cte AS (SELECT 1 AS id) SELECT * FROM a"
		c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
			TextDocument: lsp.TextDocumentItem{URI: uriA, LanguageID: "bqlang", Version: 1, Text: textA},
		})
		first := completeListAt(t, c, uriA, lsp.Position{Line: 0, Character: len(textA)})
		assert.True(t, first.IsIncomplete)
		assert.Contains(t, itemLabels(first.Items), "a1")

		// Wait for live phase to finish via bqpls/catalogSearch.
		hist := waitCatalogSearches(t, c, uriA, func(h []lsp.CatalogSearchProgress) bool {
			return len(h) >= 2 && h[len(h)-1].Phase == catalog.SearchPhaseDone
		})
		assert.Equal(t, catalog.SearchPhaseLocal, hist[0].Phase)
		assert.Equal(t, "a", hist[0].Query)
		assert.Equal(t, catalog.SearchPhaseDone, hist[len(hist)-1].Phase)
		assert.Positive(t, totalCalls.Load(), "live phase must query BigQuery API")

		callsAfterLive := totalCalls.Load()

		// Re-querying "a" picks up uncached a2 (and a3 from priority project) and
		// reuses the just-finished search without issuing additional API requests.
		second := completeListAt(t, c, uriA, lsp.Position{Line: 0, Character: len(textA)})
		secondLabels := itemLabels(second.Items)
		assert.Contains(t, secondLabels, "a1")
		assert.Contains(t, secondLabels, "a2")
		assert.Contains(t, secondLabels, "a3")
		assert.Equal(t, callsAfterLive, totalCalls.Load(), "repeated prefix right after finish must reuse completed search")
	})

	// Behaviour 3: a burst of keystrokes leaves at most one live search per settled
	// prefix, and repeated requests while a search is in flight reuse it.
	t.Run("burst of keystrokes leaves at most one live search per settled prefix and reuses in-flight", func(t *testing.T) {
		t.Parallel()

		wsDir, cfgPath, baseOpts := setupTestWorkspace(t)
		cacheDir := t.TempDir()

		var (
			mu             sync.Mutex
			completedPaths []string
			gateEntered    = make(chan struct{}, 4)
			releaseGate    = make(chan struct{})
		)
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/projects/proj-a/datasets/billing/tables" {
				select {
				case gateEntered <- struct{}{}:
				default:
				}
				select {
				case <-releaseGate:
				case <-r.Context().Done():
					return
				}
				mu.Lock()
				completedPaths = append(completedPaths, r.URL.Path)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"tables":[
					{"tableReference":{"projectId":"proj-a","datasetId":"billing","tableId":"bill_items"},"type":"TABLE"}
				]}`))

				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer apiSrv.Close()
		defer close(releaseGate)

		liveOpts := bqconfig.CloneOrDefaultLSPOptions(baseOpts)
		liveOpts.DefaultProject = "proj-a"
		liveOpts.DefaultDataset = ""
		liveOpts.CacheDir = cacheDir
		liveOpts.CacheTTLSeconds = 3600
		liveOpts.BigQueryAPIEnabled = true
		liveOpts.CostEstimationEnabled = false

		store, err := catalog.NewStore(
			liveOpts,
			catalog.WithRestClient(catalog.NewRestClient(
				catalog.WithBaseURL(apiSrv.URL),
				catalog.WithHTTPClient(apiSrv.Client()),
				catalog.WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
			)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		store.PutDatasetList("proj-a", []catalog.DatasetSummary{
			{Ref: catalog.DatasetRef{Project: "proj-a", Dataset: "analytics"}},
			{Ref: catalog.DatasetRef{Project: "proj-a", Dataset: "billing"}},
		})
		store.PutTableList("proj-a", "analytics", []catalog.TableSummary{
			{Ref: catalog.TableRef{Project: "proj-a", Dataset: "analytics", Table: "bill_local"}, Type: catalog.TableTypeTable},
		})

		c := startTestServer(t, lsp.ServerOptions{
			ConfigPath:        cfgPath,
			DefaultLSPOptions: liveOpts,
			Store:             store,
		})
		require.Nil(t, c.call("initialize", defaultInitParams(wsDir)).Error)
		c.notify("initialized", struct{}{})

		uri := pathToURI(filepath.Join(wsDir, "burst.sql"))
		c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
			TextDocument: lsp.TextDocumentItem{URI: uri, LanguageID: "bqlang", Version: 1, Text: "SELECT * FROM b"},
		})

		// Rapid burst: "b" -> "bi" -> "bil" -> "bill".
		burstTexts := []string{
			"SELECT * FROM b",
			"SELECT * FROM bi",
			"SELECT * FROM bil",
			"SELECT * FROM bill",
		}
		for i, txt := range burstTexts {
			if i > 0 {
				c.notify("textDocument/didChange", lsp.DidChangeTextDocumentParams{
					TextDocument:   lsp.VersionedTextDocumentIdentifier{URI: uri, Version: i + 1},
					ContentChanges: []lsp.TextDocumentContentChangeEvent{{Text: txt}},
				})
			}
			list := completeListAt(t, c, uri, lsp.Position{Line: 0, Character: len(txt)})
			assert.True(t, list.IsIncomplete)
		}

		// Wait until the single settled live search ("bill") enters the fake REST server.
		select {
		case <-gateEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for settled live search to hit fake REST server")
		}

		// Send a repeated completion for the exact same prefix "bill" while in flight:
		// it must reuse the in-flight search without cancelling or launching another request.
		inFlight := completeListAt(t, c, uri, lsp.Position{Line: 0, Character: len("SELECT * FROM bill")})
		assert.True(t, inFlight.IsIncomplete)

		// Unblock the single REST request and wait for its terminal "done" notification.
		releaseGate <- struct{}{}
		hist := waitCatalogSearches(t, c, uri, func(h []lsp.CatalogSearchProgress) bool {
			return len(h) > 0 && h[len(h)-1].Phase == catalog.SearchPhaseDone
		})

		var doneQueries []string
		for _, ev := range hist {
			if ev.Phase == catalog.SearchPhaseDone {
				doneQueries = append(doneQueries, ev.Query)
			}
		}
		assert.Equal(t, []string{"bill"}, doneQueries, "only the settled prefix must emit a done notification")

		mu.Lock()
		gotPaths := append([]string(nil), completedPaths...)
		mu.Unlock()
		assert.Equal(t, []string{"/projects/proj-a/datasets/billing/tables"}, gotPaths, "burst + in-flight repeat must complete exactly one live fetch")

		// Follow-up completion sees the newly discovered table bill_items.
		after := completeListAt(t, c, uri, lsp.Position{Line: 0, Character: len("SELECT * FROM bill")})
		assert.Contains(t, itemLabels(after.Items), "bill_local")
		assert.Contains(t, itemLabels(after.Items), "bill_items")
	})

	// Behaviour 4: with the BigQuery API off, zero requests are sent.
	t.Run("api off sends no request", func(t *testing.T) {
		t.Parallel()

		wsDir, cfgPath, baseOpts := setupTestWorkspace(t)
		var totalCalls atomic.Int32
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			totalCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer apiSrv.Close()

		offOpts := bqconfig.CloneOrDefaultLSPOptions(baseOpts)
		offOpts.DefaultProject = "proj-a"
		offOpts.CacheDir = t.TempDir()
		offOpts.BigQueryAPIEnabled = false
		offOpts.CostEstimationEnabled = false

		store, err := catalog.NewStore(
			offOpts,
			catalog.WithRestClient(catalog.NewRestClient(
				catalog.WithBaseURL(apiSrv.URL),
				catalog.WithHTTPClient(apiSrv.Client()),
				catalog.WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
			)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		store.PutTableList("proj-a", "analytics", []catalog.TableSummary{
			{Ref: catalog.TableRef{Project: "proj-a", Dataset: "analytics", Table: "a1"}, Type: catalog.TableTypeTable},
		})

		c := startTestServer(t, lsp.ServerOptions{
			ConfigPath:        cfgPath,
			DefaultLSPOptions: offOpts,
			Store:             store,
		})
		require.Nil(t, c.call("initialize", defaultInitParams(wsDir)).Error)
		c.notify("initialized", struct{}{})

		uri := pathToURI(filepath.Join(wsDir, "api_off.sql"))
		text := "SELECT * FROM a"
		c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
			TextDocument: lsp.TextDocumentItem{URI: uri, LanguageID: "bqlang", Version: 1, Text: text},
		})
		items := completeAt(t, c, uri, lsp.Position{Line: 0, Character: len(text)})
		assert.Contains(t, itemLabels(items), "a1")

		hist := waitCatalogSearches(t, c, uri, func(h []lsp.CatalogSearchProgress) bool {
			return len(h) >= 1 && h[len(h)-1].Phase == catalog.SearchPhaseDone
		})
		assert.Equal(t, catalog.SearchPhaseDone, hist[len(hist)-1].Phase)
		assert.Zero(t, totalCalls.Load(), "API off must never send a network request")
	})
}
