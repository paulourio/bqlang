package lsp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/lsp"
)

type recheckClock struct {
	mu  sync.Mutex
	now time.Time
}

func newRecheckClock() *recheckClock {
	return &recheckClock{now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
}

func (c *recheckClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *recheckClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type recheckLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *recheckLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *recheckLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// gatedSchemaAPI extends schemaAPI with per-table request counters and an
// optional blocking gate for queue-full tests.
type gatedSchemaAPI struct {
	mu       sync.Mutex
	cols     map[string][]string
	gate     chan struct{}
	arrived  chan string
	requests atomic.Int32
	perTable map[string]int
}

func newGatedSchemaAPI(t *testing.T, cols map[string][]string) (*gatedSchemaAPI, *httptest.Server) {
	t.Helper()

	a := &gatedSchemaAPI{
		cols:     cols,
		arrived:  make(chan string, 1024),
		perTable: make(map[string]int),
	}
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)

	return a, srv
}

func (a *gatedSchemaAPI) set(table string, cols ...string) {
	a.mu.Lock()
	a.cols[table] = cols
	a.mu.Unlock()
}

func (a *gatedSchemaAPI) tableRequests(table string) int {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.perTable[table]
}

func (a *gatedSchemaAPI) closeGate() chan struct{} {
	g := make(chan struct{})
	a.mu.Lock()
	a.gate = g
	a.mu.Unlock()

	return g
}

func (a *gatedSchemaAPI) openGate(g chan struct{}) {
	a.mu.Lock()
	a.gate = nil
	a.mu.Unlock()
	close(g)
}

func (a *gatedSchemaAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const prefix = "/projects/my-proj/datasets/analytics/tables/"
	name, ok := strings.CutPrefix(r.URL.Path, prefix)
	if !ok {
		http.NotFound(w, r)

		return
	}

	a.requests.Add(1)
	a.mu.Lock()
	a.perTable[name]++
	gate := a.gate
	a.mu.Unlock()

	if gate != nil {
		a.arrived <- name
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}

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

type semanticRecheckFixture struct {
	c     *testClient
	api   *gatedSchemaAPI
	clk   *recheckClock
	store *catalog.Store
	logs  *recheckLogBuf
	wsDir string
	uri   string
}

func startSemanticRecheckFixture(
	t *testing.T,
	cols map[string][]string,
	recheckDelay time.Duration,
	thresholdSec int,
	logLevel slog.Level,
) *semanticRecheckFixture {
	t.Helper()

	api, srv := newGatedSchemaAPI(t, cols)
	clk := newRecheckClock()
	wsDir := t.TempDir()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "my-proj"
	opts.DefaultDataset = "analytics"
	opts.CacheDir = filepath.Join(wsDir, ".cache")
	opts.CacheTTLSeconds = 3600
	opts.BigQueryAPIEnabled = true
	opts.CostEstimationEnabled = false
	opts.DiagnosticsEnabled = true
	opts.SemanticRecheckAfterSeconds = thresholdSec

	var logs recheckLogBuf
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: logLevel}))

	rest := catalog.NewRestClient(
		catalog.WithBaseURL(srv.URL),
		catalog.WithTokenProvider(func(context.Context) (string, error) { return "test-token", nil }),
	)
	store, err := catalog.NewStore(opts,
		catalog.WithRestClient(rest),
		catalog.WithClock(clk.Now),
		catalog.WithLogger(logger),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	c := startTestServer(t, lsp.ServerOptions{
		DefaultLSPOptions: opts,
		Store:             store,
		Logger:            logger,
	})
	lsp.SetSemanticRecheckDelayForTest(c.srv, recheckDelay)

	initResp := c.call("initialize", defaultInitParams(wsDir))
	require.Nil(t, initResp.Error)
	c.notify("initialized", struct{}{})

	return &semanticRecheckFixture{
		c:     c,
		api:   api,
		clk:   clk,
		store: store,
		logs:  &logs,
		wsDir: wsDir,
		uri:   pathToURI(filepath.Join(wsDir, "query.sql")),
	}
}

func (f *semanticRecheckFixture) open(text string) {
	f.c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{URI: f.uri, LanguageID: "sql", Version: 1, Text: text},
	})
}

func (f *semanticRecheckFixture) edit(version int, text string) {
	f.c.notify("textDocument/didChange", lsp.DidChangeTextDocumentParams{
		TextDocument: lsp.VersionedTextDocumentIdentifier{URI: f.uri, Version: version},
		ContentChanges: []lsp.TextDocumentContentChangeEvent{{
			Text: text,
		}},
	})
}

func (f *semanticRecheckFixture) latestDiags() []lsp.Diagnostic {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()

	list := f.c.diagnostics[f.uri]
	if len(list) == 0 {
		return nil
	}

	return list[len(list)-1].Diagnostics
}

func hasSemanticDiag(diags []lsp.Diagnostic) bool {
	for _, d := range diags {
		if d.Code == "semantic" {
			return true
		}
	}

	return false
}

// TestSemanticRecheckStaleClearsAfterOneRefetch verifies mandatory behavior #1:
// stale schema clears after one refetch following the debounce delay.
func TestSemanticRecheckStaleClearsAfterOneRefetch(t *testing.T) {
	t.Parallel()

	f := startSemanticRecheckFixture(t, map[string][]string{"orders": {"amount"}}, 80*time.Millisecond, 60, slog.LevelWarn)
	_, ok := f.store.WaitForTable(t.Context(), catalog.TableRef{Table: "orders"}, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, int32(1), f.api.requests.Load())

	f.open("SELECT amount FROM orders")
	_ = f.c.waitDiagnostics(f.uri, 0)
	require.Empty(t, f.latestDiags())

	// Advance clock past 60s threshold and add new_col on fake REST server.
	f.clk.Advance(61 * time.Second)
	f.api.set("orders", "amount", "new_col")

	before := f.c.diagCount(f.uri)
	f.edit(2, "SELECT amount, new_col FROM orders")

	// Initial publish carries the stale semantic diagnostic.
	first := f.c.waitDiagnostics(f.uri, before)
	require.True(t, hasSemanticDiag(first.Diagnostics), "expected initial semantic diagnostic, got %+v", first.Diagnostics)

	// After debounce + single refetch, diagnostics clear and total requests == 2.
	require.Eventually(t, func() bool {
		return len(f.latestDiags()) == 0 && f.api.requests.Load() == 2
	}, 5*time.Second, 10*time.Millisecond, "expected diagnostics to clear after 1 refetch; requests=%d diags=%+v", f.api.requests.Load(), f.latestDiags())
}

// TestSemanticRecheckFreshEntryNotRefetched verifies mandatory behavior #2:
// an entry younger than semantic_recheck_after_seconds is not refetched.
func TestSemanticRecheckFreshEntryNotRefetched(t *testing.T) {
	t.Parallel()

	f := startSemanticRecheckFixture(t, map[string][]string{"orders": {"amount"}}, 60*time.Millisecond, 60, slog.LevelWarn)
	_, ok := f.store.WaitForTable(t.Context(), catalog.TableRef{Table: "orders"}, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, int32(1), f.api.requests.Load())

	f.open("SELECT amount FROM orders")
	_ = f.c.waitDiagnostics(f.uri, 0)

	// Advance only 30s (< 60s).
	f.clk.Advance(30 * time.Second)

	f.edit(2, "SELECT missing_col FROM orders")
	// A catalog update can publish another set of diagnostics for version 1.
	got := f.c.waitDiagMatching(f.uri, func(d lsp.PublishDiagnosticsParams) bool {
		return d.Version != nil && *d.Version == 2
	})
	require.True(t, hasSemanticDiag(got.Diagnostics))

	// Wait well past debounce window; no refetch may occur.
	time.Sleep(220 * time.Millisecond)
	assert.Equal(t, int32(1), f.api.requests.Load(), "fresh entry must not be refetched")
}

// TestSemanticRecheckPersistentErrorAtMostOncePerThreshold verifies mandatory
// behavior #3: a persistent error triggers at most one refetch per threshold
// window (even across edits and didSave), then permits one more after the
// window elapses.
func TestSemanticRecheckPersistentErrorAtMostOncePerThreshold(t *testing.T) {
	t.Parallel()

	f := startSemanticRecheckFixture(t, map[string][]string{"orders": {"amount"}}, 60*time.Millisecond, 60, slog.LevelWarn)
	_, ok := f.store.WaitForTable(t.Context(), catalog.TableRef{Table: "orders"}, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, int32(1), f.api.requests.Load())

	f.open("SELECT amount FROM orders")
	_ = f.c.waitDiagnostics(f.uri, 0)

	// Advance past 60s and introduce a genuinely non-existent column.
	f.clk.Advance(61 * time.Second)
	before := f.c.diagCount(f.uri)
	f.edit(2, "SELECT never_exists FROM orders")
	got := f.c.waitDiagnostics(f.uri, before)
	require.True(t, hasSemanticDiag(got.Diagnostics))

	require.Eventually(t, func() bool {
		return f.api.requests.Load() == 2
	}, 5*time.Second, 10*time.Millisecond, "expected 1 refetch for stale table")

	// Wait for post-refetch reanalysis to settle, then send didSave and another edit within 60s.
	time.Sleep(180 * time.Millisecond)
	assert.Equal(t, int32(2), f.api.requests.Load())

	f.c.notify("textDocument/didSave", lsp.DidSaveTextDocumentParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: f.uri},
	})
	before = f.c.diagCount(f.uri)
	f.edit(3, "SELECT never_exists, 1 FROM orders")
	got = f.c.waitDiagnostics(f.uri, before)
	require.True(t, hasSemanticDiag(got.Diagnostics))

	time.Sleep(220 * time.Millisecond)
	assert.Equal(t, int32(2), f.api.requests.Load(), "must not refetch a second time within the 60s window")

	// Advance another 61s and edit again -> exactly one more refetch permitted.
	f.clk.Advance(61 * time.Second)
	before = f.c.diagCount(f.uri)
	f.edit(4, "SELECT never_exists, 2 FROM orders")
	_ = f.c.waitDiagnostics(f.uri, before)

	require.Eventually(t, func() bool {
		return f.api.requests.Load() == 3
	}, 5*time.Second, 10*time.Millisecond, "expected one more refetch after threshold window elapsed")

	time.Sleep(180 * time.Millisecond)
	assert.Equal(t, int32(3), f.api.requests.Load())
}

// TestSemanticRecheckBurstOfEditsCausesNoRefetch verifies mandatory behavior #4:
// half-typed identifiers in a burst of edits spaced under the debounce window
// cancel pending timers and cause zero refetches.
func TestSemanticRecheckBurstOfEditsCausesNoRefetch(t *testing.T) {
	t.Parallel()

	f := startSemanticRecheckFixture(t, map[string][]string{"orders": {"amount"}}, 180*time.Millisecond, 60, slog.LevelWarn)
	_, ok := f.store.WaitForTable(t.Context(), catalog.TableRef{Table: "orders"}, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, int32(1), f.api.requests.Load())

	f.open("SELECT amount FROM orders")
	_ = f.c.waitDiagnostics(f.uri, 0)

	f.clk.Advance(61 * time.Second)

	burst := []string{
		"SELECT n FROM orders",
		"SELECT ne FROM orders",
		"SELECT new_ FROM orders",
		"SELECT a FROM orders",
		"SELECT am FROM orders",
		"SELECT amount FROM orders",
	}
	for i, text := range burst {
		f.edit(i+2, text)
		time.Sleep(25 * time.Millisecond)
	}

	require.Eventually(t, func() bool {
		return len(f.latestDiags()) == 0
	}, 5*time.Second, 10*time.Millisecond)

	// Wait past the debounce delay; zero refetches must have occurred.
	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, int32(1), f.api.requests.Load(), "typing burst ending in valid query must cause zero refetches")

	// Also verify a rapid unspaced burst (exercising queue coalescing and
	// applySupersededDidChangeParams) after an armed semantic error causes zero refetches.
	before := f.c.diagCount(f.uri)
	f.edit(10, "SELECT broken_start FROM orders")
	got := f.c.waitDiagnostics(f.uri, before)
	require.True(t, hasSemanticDiag(got.Diagnostics))

	rapidBurst := []string{
		"SELECT b FROM orders",
		"SELECT br FROM orders",
		"SELECT bro FROM orders",
		"SELECT a FROM orders",
		"SELECT am FROM orders",
		"SELECT amo FROM orders",
		"SELECT amou FROM orders",
		"SELECT amount FROM orders",
	}
	for i, text := range rapidBurst {
		f.edit(11+i, text)
	}

	require.Eventually(t, func() bool {
		return len(f.latestDiags()) == 0
	}, 5*time.Second, 10*time.Millisecond)

	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, int32(1), f.api.requests.Load(), "rapid unspaced burst after armed semantic error must cause zero refetches")
}

// TestSemanticRecheckPerAnalysisCapControlAndOverflow verifies the 16-table
// per-analysis bound: a control query with 16 stale joined tables rechecks all
// 16 without warning, while a query with 20 stale joined tables rechecks 16
// and logs a warning naming the limit.
func TestSemanticRecheckPerAnalysisCapControlAndOverflow(t *testing.T) {
	t.Parallel()

	buildQuery := func(n int) string {
		var b strings.Builder
		b.WriteString("SELECT t0.missing_col FROM t0")
		for i := 1; i < n; i++ {
			fmt.Fprintf(&b, " JOIN t%d ON t0.id = t%d.id", i, i)
		}

		return b.String()
	}

	runCase := func(t *testing.T, tableCount int) (refetched int32, logs string) {
		t.Helper()

		cols := make(map[string][]string, tableCount)
		for i := range tableCount {
			cols[fmt.Sprintf("t%d", i)] = []string{"id"}
		}

		f := startSemanticRecheckFixture(t, cols, 60*time.Millisecond, 60, slog.LevelWarn)
		for i := range tableCount {
			_, ok := f.store.WaitForTable(t.Context(), catalog.TableRef{Table: fmt.Sprintf("t%d", i)}, 5*time.Second)
			require.True(t, ok)
		}
		initialReqs := f.api.requests.Load()
		require.Equal(t, int32(tableCount), initialReqs)

		f.clk.Advance(61 * time.Second)
		f.open(buildQuery(tableCount))
		got := f.c.waitDiagnostics(f.uri, 0)
		require.True(t, hasSemanticDiag(got.Diagnostics))

		wantDelta := int32(min(tableCount, 16))
		require.Eventually(t, func() bool {
			return f.api.requests.Load()-initialReqs >= wantDelta
		}, 10*time.Second, 10*time.Millisecond)

		time.Sleep(220 * time.Millisecond)

		return f.api.requests.Load() - initialReqs, f.logs.String()
	}

	t.Run("control at 16 stale tables rechecks all 16 without cap warning", func(t *testing.T) {
		t.Parallel()

		delta, logs := runCase(t, 16)
		assert.Equal(t, int32(16), delta)
		assert.NotContains(t, logs, "per-analysis limit")
	})

	t.Run("overflow at 20 stale tables rechecks 16 and warns naming limit", func(t *testing.T) {
		t.Parallel()

		delta, logs := runCase(t, 20)
		assert.Equal(t, int32(16), delta)
		assert.Contains(t, logs, "per-analysis limit")
		assert.Contains(t, logs, "limit=16")
		assert.Contains(t, logs, "skipped=4")
	})
}

// TestSemanticRecheckFetchQueueFullLogsDebugAndKeepsEligible verifies that
// hitting ErrFetchQueueFull logs at DEBUG (never WARN) and leaves the table
// eligible once the queue drains.
func TestSemanticRecheckFetchQueueFullLogsDebugAndKeepsEligible(t *testing.T) {
	t.Parallel()

	f := startSemanticRecheckFixture(t, map[string][]string{"orders": {"amount"}}, 60*time.Millisecond, 60, slog.LevelDebug)
	ref := catalog.TableRef{Table: "orders"}
	_, ok := f.store.WaitForTable(t.Context(), ref, 5*time.Second)
	require.True(t, ok)

	f.clk.Advance(61 * time.Second)
	f.api.set("orders", "amount", "new_col")

	// Block both fetch workers and fill all 128 fetch queue slots.
	gate := f.api.closeGate()
	gateOpen := false
	openOnce := func() {
		if !gateOpen {
			gateOpen = true
			f.api.openGate(gate)
		}
	}
	t.Cleanup(openOnce)

	for i := range 2 {
		_, err := f.store.RefreshTable(catalog.TableRef{Table: fmt.Sprintf("fill_%03d", i)})
		require.NoError(t, err)
	}
	for range 2 {
		select {
		case <-f.api.arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("workers did not block at API gate")
		}
	}
	for i := 2; i < 130; i++ {
		_, err := f.store.RefreshTable(catalog.TableRef{Table: fmt.Sprintf("fill_%03d", i)})
		require.NoError(t, err)
	}

	f.open("SELECT amount, new_col FROM orders")
	got := f.c.waitDiagnostics(f.uri, 0)
	require.True(t, hasSemanticDiag(got.Diagnostics))

	// Wait for the debounce timer to fire and hit ErrFetchQueueFull.
	require.Eventually(t, func() bool {
		return strings.Contains(f.logs.String(), "semantic metadata recheck skipped: fetch queue full")
	}, 5*time.Second, 10*time.Millisecond)

	logText := f.logs.String()
	assert.Contains(t, logText, "level=DEBUG")
	assert.NotContains(t, logText, "level=WARN")
	assert.True(t, f.store.CanRecheckTable(ref, 60*time.Second), "orders must remain eligible once queue drains")

	// Drain queue -> background fetch completions notify onCatalogUpdate, which
	// sees orders is still eligible (recheckedGen was not locked on queue-full),
	// schedules the recheck, fetches orders, and clears the diagnostic.
	openOnce()
	require.Eventually(t, func() bool {
		return len(f.latestDiags()) == 0
	}, 10*time.Second, 15*time.Millisecond, "expected diagnostic to clear once fetch queue drained; diags=%+v", f.latestDiags())
}

// TestSemanticRecheckStaticTablesAndZeroDisabled verifies that schema_dirs
// tables, PutTable entries, and semantic_recheck_after_seconds=0 never refetch,
// and that didChangeConfiguration updates keep an injected Store shared.
func TestSemanticRecheckStaticTablesAndZeroDisabled(t *testing.T) {
	t.Parallel()

	t.Run("static tables from schema_dirs and PutTable never recheck", func(t *testing.T) {
		t.Parallel()

		api, srv := newGatedSchemaAPI(t, map[string][]string{})
		clk := newRecheckClock()
		wsDir := t.TempDir()

		schemaDir := filepath.Join(wsDir, "schemas")
		schemaPath := filepath.Join(schemaDir, "my-proj", "analytics", "from_dir.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(schemaPath), 0o750))
		require.NoError(t, os.WriteFile(schemaPath, []byte(`{
			"tableReference": {"projectId": "my-proj", "datasetId": "analytics", "tableId": "from_dir"},
			"type": "TABLE",
			"schema": {"fields": [{"name": "a", "type": "STRING"}]}
		}`), 0o600))

		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = "my-proj"
		opts.DefaultDataset = "analytics"
		opts.SchemaDirs = []string{schemaDir}
		opts.CacheDir = filepath.Join(wsDir, ".cache")
		opts.BigQueryAPIEnabled = true
		opts.CostEstimationEnabled = false
		opts.DiagnosticsEnabled = true
		opts.SemanticRecheckAfterSeconds = 60

		store, err := catalog.NewStore(opts,
			catalog.WithRestClient(catalog.NewRestClient(
				catalog.WithBaseURL(srv.URL),
				catalog.WithTokenProvider(func(context.Context) (string, error) { return "test-token", nil }),
			)),
			catalog.WithClock(clk.Now),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		store.PutTable(&catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "put_tbl"},
			Schema: []catalog.ColumnMeta{{Name: "a", Type: "STRING"}},
		})

		c := startTestServer(t, lsp.ServerOptions{
			DefaultLSPOptions: opts,
			Store:             store,
		})
		lsp.SetSemanticRecheckDelayForTest(c.srv, 50*time.Millisecond)

		initResp := c.call("initialize", defaultInitParams(wsDir))
		require.Nil(t, initResp.Error)
		c.notify("initialized", struct{}{})

		clk.Advance(10 * time.Minute)
		uri := pathToURI(filepath.Join(wsDir, "static.sql"))
		c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
			TextDocument: lsp.TextDocumentItem{
				URI:        uri,
				LanguageID: "sql",
				Version:    1,
				Text:       "SELECT missing_col FROM from_dir JOIN put_tbl ON from_dir.a = put_tbl.a",
			},
		})
		got := c.waitDiagnostics(uri, 0)
		require.True(t, hasSemanticDiag(got.Diagnostics))

		time.Sleep(200 * time.Millisecond)
		assert.Equal(t, int32(0), api.requests.Load(), "static tables must never be refetched")
	})

	t.Run("semantic_recheck_after_seconds=0 disables recheck and didChangeConfiguration preserves shared Store", func(t *testing.T) {
		t.Parallel()

		f := startSemanticRecheckFixture(t, map[string][]string{"orders": {"amount"}}, 60*time.Millisecond, 0, slog.LevelWarn)
		_, ok := f.store.WaitForTable(t.Context(), catalog.TableRef{Table: "orders"}, 5*time.Second)
		require.True(t, ok)
		require.Equal(t, int32(1), f.api.requests.Load())

		f.clk.Advance(61 * time.Second)
		f.api.set("orders", "amount", "new_col")

		f.open("SELECT amount, new_col FROM orders")
		got := f.c.waitDiagnostics(f.uri, 0)
		require.True(t, hasSemanticDiag(got.Diagnostics))

		time.Sleep(220 * time.Millisecond)
		assert.Equal(t, int32(1), f.api.requests.Load(), "threshold=0 must disable semantic rechecks")

		// Enable semantic recheck dynamically via didChangeConfiguration; the
		// injected Store must remain shared (so the cached stale entry is reused
		// and rechecked, clearing diagnostics with exactly 1 additional API call).
		f.c.notify("workspace/didChangeConfiguration", lsp.DidChangeConfigurationParams{
			Settings: json.RawMessage(`{"bqpls": {"semanticRecheckAfterSeconds": 60}}`),
		})

		require.Eventually(t, func() bool {
			return len(f.latestDiags()) == 0 && f.api.requests.Load() == 2
		}, 5*time.Second, 10*time.Millisecond, "enabling recheck via didChangeConfiguration must reuse shared Store and clear diagnostic")
	})
}

// TestSemanticRecheckOfflineReloadsDiskCache verifies that when
// bigquery_api_enabled=false, a stale semantic failure evicts the in-memory
// entry (0 API calls) and reloads updated schema written to cache.db.
func TestSemanticRecheckOfflineReloadsDiskCache(t *testing.T) {
	t.Parallel()

	api, srv := newGatedSchemaAPI(t, map[string][]string{"orders": {"amount"}})
	clk := newRecheckClock()
	wsDir := t.TempDir()
	cacheDir := filepath.Join(wsDir, ".cache")

	// Writer store populates cache.db with orders(amount).
	writerOpts := bqconfig.DefaultLSPOptions()
	writerOpts.DefaultProject = "my-proj"
	writerOpts.DefaultDataset = "analytics"
	writerOpts.CacheDir = cacheDir
	writerOpts.CacheTTLSeconds = 3600
	writerOpts.BigQueryAPIEnabled = true

	writer, err := catalog.NewStore(writerOpts,
		catalog.WithRestClient(catalog.NewRestClient(
			catalog.WithBaseURL(srv.URL),
			catalog.WithTokenProvider(func(context.Context) (string, error) { return "test-token", nil }),
		)),
		catalog.WithClock(clk.Now),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })

	_, ok := writer.WaitForTable(t.Context(), catalog.TableRef{Table: "orders"}, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, int32(1), api.requests.Load())

	// Offline LSP server reads from the same cacheDir with BigQueryAPIEnabled=false.
	offlineOpts := bqconfig.DefaultLSPOptions()
	offlineOpts.DefaultProject = "my-proj"
	offlineOpts.DefaultDataset = "analytics"
	offlineOpts.CacheDir = cacheDir
	offlineOpts.CacheTTLSeconds = 3600
	offlineOpts.BigQueryAPIEnabled = false
	offlineOpts.CostEstimationEnabled = false
	offlineOpts.DiagnosticsEnabled = true
	offlineOpts.SemanticRecheckAfterSeconds = 60

	offlineStore, err := catalog.NewStore(offlineOpts, catalog.WithClock(clk.Now))
	require.NoError(t, err)
	t.Cleanup(func() { _ = offlineStore.Close() })

	c := startTestServer(t, lsp.ServerOptions{
		DefaultLSPOptions: offlineOpts,
		Store:             offlineStore,
	})
	lsp.SetSemanticRecheckDelayForTest(c.srv, 60*time.Millisecond)

	initResp := c.call("initialize", defaultInitParams(wsDir))
	require.Nil(t, initResp.Error)
	c.notify("initialized", struct{}{})

	uri := pathToURI(filepath.Join(wsDir, "offline.sql"))
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{URI: uri, LanguageID: "sql", Version: 1, Text: "SELECT amount FROM orders"},
	})
	_ = c.waitDiagnostics(uri, 0)

	// Writer refreshes orders with new_col into cache.db.
	api.set("orders", "amount", "new_col")
	_, err = writer.RefreshTable(catalog.TableRef{Table: "orders"})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		m, found := writer.GetTable(catalog.TableRef{Table: "orders"})
		return found && len(m.Schema) == 2
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(2), api.requests.Load())

	// Advance clock past 60s and edit query on offline server.
	clk.Advance(61 * time.Second)
	before := c.diagCount(uri)
	c.notify("textDocument/didChange", lsp.DidChangeTextDocumentParams{
		TextDocument:   lsp.VersionedTextDocumentIdentifier{URI: uri, Version: 2},
		ContentChanges: []lsp.TextDocumentContentChangeEvent{{Text: "SELECT amount, new_col FROM orders"}},
	})
	first := c.waitDiagnostics(uri, before)
	require.True(t, hasSemanticDiag(first.Diagnostics))

	// Offline server evicts in-memory entry and reloads updated cache.db with 0 extra API calls.
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		list := c.diagnostics[uri]
		return len(list) > 0 && len(list[len(list)-1].Diagnostics) == 0
	}, 5*time.Second, 10*time.Millisecond, "offline server must reload updated cache.db and clear diagnostic")

	assert.Equal(t, int32(2), api.requests.Load(), "offline server must make zero BigQuery API calls")
}

// TestSemanticRecheckPendingTableUnmasksStaleJoin verifies the onCatalogUpdate
// path: when a join references both an uncached (pending) table and a stale
// table, the initial error is suppressed while pending; once the pending table
// loads, onCatalogUpdate exposes the semantic diagnostic and schedules the
// stale table's recheck without looping.
func TestSemanticRecheckPendingTableUnmasksStaleJoin(t *testing.T) {
	t.Parallel()

	f := startSemanticRecheckFixture(t, map[string][]string{
		"stale_b":   {"id"},
		"pending_a": {"id"},
	}, 60*time.Millisecond, 60, slog.LevelWarn)

	// Pre-populate stale_b only, then age it past 60s and add new_col on server.
	_, ok := f.store.WaitForTable(t.Context(), catalog.TableRef{Table: "stale_b"}, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, 1, f.api.tableRequests("stale_b"))
	require.Equal(t, 0, f.api.tableRequests("pending_a"))

	f.clk.Advance(61 * time.Second)
	f.api.set("stale_b", "id", "new_col")

	// Open join reading both pending_a (uncached) and stale_b (stale).
	f.open("SELECT a.id, b.new_col FROM pending_a AS a JOIN stale_b AS b ON a.id = b.id")

	// pending_a fetches first -> unmasks semantic error on stale_b -> debounce
	// triggers 1 refetch of stale_b -> diagnostics clear!
	require.Eventually(t, func() bool {
		return f.api.tableRequests("pending_a") == 1 &&
			f.api.tableRequests("stale_b") == 2 &&
			len(f.latestDiags()) == 0
	}, 10*time.Second, 15*time.Millisecond,
		"expected pending_a=1, stale_b=2, empty diags; got pending_a=%d stale_b=%d diags=%+v",
		f.api.tableRequests("pending_a"), f.api.tableRequests("stale_b"), f.latestDiags())
}

// TestSemanticRecheckMultiStatementPendingAlongsideFailingStmt verifies both
// < debounce and > debounce pending-table completion in Statement 2 alongside
// an already-failing Statement 1 at the same contentGen.
func TestSemanticRecheckMultiStatementPendingAlongsideFailingStmt(t *testing.T) {
	t.Parallel()

	const script = "SELECT never_exists FROM orders;\nSELECT a.id, b.new_col FROM pending_a AS a JOIN stale_b AS b ON a.id = b.id;"

	t.Run("pending table completes before debounce expires", func(t *testing.T) {
		t.Parallel()

		f := startSemanticRecheckFixture(t, map[string][]string{
			"orders":    {"amount"},
			"stale_b":   {"id"},
			"pending_a": {"id"},
		}, 220*time.Millisecond, 60, slog.LevelWarn)

		for _, tbl := range []string{"orders", "stale_b"} {
			_, ok := f.store.WaitForTable(t.Context(), catalog.TableRef{Table: tbl}, 5*time.Second)
			require.True(t, ok)
		}

		f.clk.Advance(61 * time.Second)
		f.api.set("stale_b", "id", "new_col")

		// Hold pending_a at the gate until Stmt 1 publishes its semantic diagnostic
		// and arms the timer with [Stmt 1], then release BEFORE the 220ms debounce expires.
		gate := f.api.closeGate()
		gateOpen := false
		openOnce := func() {
			if !gateOpen {
				gateOpen = true
				f.api.openGate(gate)
			}
		}
		t.Cleanup(openOnce)

		f.open(script)
		first := f.c.waitDiagnostics(f.uri, 0)
		require.True(t, hasSemanticDiag(first.Diagnostics), "Stmt 1 must publish semantic diagnostic while pending_a is in flight")
		assert.Equal(t, 1, f.api.tableRequests("orders"), "Stmt 1 timer must not have fired yet")

		select {
		case tbl := <-f.api.arrived:
			require.Equal(t, "pending_a", tbl)
		case <-time.After(5 * time.Second):
			t.Fatal("pending_a fetch never reached API gate")
		}
		openOnce()

		// Both orders (Stmt 1) and stale_b (Stmt 2) must be rechecked once; Stmt 2's
		// diagnostic clears leaving only Stmt 1's persistent never_exists error.
		require.Eventually(t, func() bool {
			diags := f.latestDiags()
			return f.api.tableRequests("orders") == 2 &&
				f.api.tableRequests("stale_b") == 2 &&
				len(diags) == 1 &&
				strings.Contains(diags[0].Message, "never_exists")
		}, 10*time.Second, 15*time.Millisecond,
			"expected orders=2, stale_b=2, only never_exists remaining; got orders=%d stale_b=%d diags=%+v",
			f.api.tableRequests("orders"), f.api.tableRequests("stale_b"), f.latestDiags())
	})

	t.Run("pending table completes after debounce expires", func(t *testing.T) {
		t.Parallel()

		// Gate only pending_a so Stmt 1's recheck of orders completes FIRST (locking
		// Stmt 1's span in recheckedSpans) while pending_a is still in flight.
		pendingGate := make(chan struct{})
		pendingArrived := make(chan struct{}, 1)
		pendingGateOpen := false
		openPending := func() {
			if !pendingGateOpen {
				pendingGateOpen = true
				close(pendingGate)
			}
		}
		t.Cleanup(openPending)

		// Build a custom server where only pending_a is gated.
		var (
			mu       sync.Mutex
			cols     = map[string][]string{"orders": {"amount"}, "stale_b": {"id"}, "pending_a": {"id"}}
			perTable = make(map[string]int)
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			const prefix = "/projects/my-proj/datasets/analytics/tables/"
			name, ok := strings.CutPrefix(r.URL.Path, prefix)
			if !ok {
				http.NotFound(w, r)

				return
			}

			mu.Lock()
			perTable[name]++
			mu.Unlock()

			if name == "pending_a" {
				select {
				case pendingArrived <- struct{}{}:
				default:
				}
				select {
				case <-pendingGate:
				case <-r.Context().Done():
					return
				}
			}

			mu.Lock()
			cur, found := cols[name]
			mu.Unlock()
			if !found {
				http.NotFound(w, r)

				return
			}

			fields := make([]map[string]string, 0, len(cur))
			for _, c := range cur {
				fields = append(fields, map[string]string{"name": c, "type": "STRING"})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tableReference": map[string]string{"projectId": "my-proj", "datasetId": "analytics", "tableId": name},
				"type":           "TABLE",
				"schema":         map[string]any{"fields": fields},
			})
		}))
		t.Cleanup(srv.Close)

		countOf := func(tbl string) int {
			mu.Lock()
			defer mu.Unlock()

			return perTable[tbl]
		}

		clk := newRecheckClock()
		wsDir := t.TempDir()
		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = "my-proj"
		opts.DefaultDataset = "analytics"
		opts.CacheDir = filepath.Join(wsDir, ".cache")
		opts.CacheTTLSeconds = 3600
		opts.BigQueryAPIEnabled = true
		opts.CostEstimationEnabled = false
		opts.DiagnosticsEnabled = true
		opts.SemanticRecheckAfterSeconds = 60

		store, err := catalog.NewStore(opts,
			catalog.WithRestClient(catalog.NewRestClient(
				catalog.WithBaseURL(srv.URL),
				catalog.WithTokenProvider(func(context.Context) (string, error) { return "test-token", nil }),
			)),
			catalog.WithClock(clk.Now),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		for _, tbl := range []string{"orders", "stale_b"} {
			_, ok := store.WaitForTable(t.Context(), catalog.TableRef{Table: tbl}, 5*time.Second)
			require.True(t, ok)
		}

		clk.Advance(61 * time.Second)
		mu.Lock()
		cols["stale_b"] = []string{"id", "new_col"}
		mu.Unlock()

		c := startTestServer(t, lsp.ServerOptions{
			DefaultLSPOptions: opts,
			Store:             store,
		})
		lsp.SetSemanticRecheckDelayForTest(c.srv, 60*time.Millisecond)

		initResp := c.call("initialize", defaultInitParams(wsDir))
		require.Nil(t, initResp.Error)
		c.notify("initialized", struct{}{})

		uri := pathToURI(filepath.Join(wsDir, "multi_after.sql"))
		c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
			TextDocument: lsp.TextDocumentItem{URI: uri, LanguageID: "sql", Version: 1, Text: script},
		})

		select {
		case <-pendingArrived:
		case <-time.After(5 * time.Second):
			t.Fatal("pending_a fetch never arrived")
		}

		// Wait until Stmt 1's 60ms debounce fires and completes refetching orders.
		require.Eventually(t, func() bool {
			return countOf("orders") == 2 && !store.IsPending(catalog.TableRef{Table: "orders"})
		}, 5*time.Second, 10*time.Millisecond, "Stmt 1 must finish its recheck while pending_a is still blocked")
		assert.Equal(t, 1, countOf("stale_b"), "stale_b must still be un-rechecked while pending_a is blocked")

		// Now release pending_a AFTER Stmt 1's debounce already completed.
		openPending()

		// Stmt 2's newly unmasked stale_b must still be rechecked (not locked out by
		// Stmt 1's recheckedGen), clearing Stmt 2's diagnostic without re-fetching orders.
		require.Eventually(t, func() bool {
			c.mu.Lock()
			list := c.diagnostics[uri]
			var diags []lsp.Diagnostic
			if len(list) > 0 {
				diags = list[len(list)-1].Diagnostics
			}
			c.mu.Unlock()

			return countOf("stale_b") == 2 &&
				len(diags) == 1 &&
				strings.Contains(diags[0].Message, "never_exists")
		}, 10*time.Second, 15*time.Millisecond, "Stmt 2 stale_b must recheck after pending_a finishes")

		time.Sleep(180 * time.Millisecond)
		assert.Equal(t, 2, countOf("orders"), "Stmt 1 persistent error must not loop")
		assert.Equal(t, 2, countOf("stale_b"))
	})
}
