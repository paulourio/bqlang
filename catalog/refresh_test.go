package catalog_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
)

// fakeTablesAPI serves tables.get for project "p", dataset "d". A table
// missing from cols answers 404. While gate is set, each request reports its
// arrival and waits for the gate to close before reading cols.
type fakeTablesAPI struct {
	mu       sync.Mutex
	cols     map[string][]string
	gate     chan struct{}
	arrived  chan string
	requests atomic.Int32
}

func newFakeTablesAPI(t *testing.T, cols map[string][]string) (*fakeTablesAPI, *httptest.Server) {
	t.Helper()

	f := &fakeTablesAPI{cols: cols, arrived: make(chan string, 1024)}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	return f, srv
}

func (f *fakeTablesAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const prefix = "/projects/p/datasets/d/tables/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}

	f.requests.Add(1)
	name := strings.TrimPrefix(r.URL.Path, prefix)

	f.mu.Lock()
	gate := f.gate
	f.mu.Unlock()

	if gate != nil {
		f.arrived <- name
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}

	f.mu.Lock()
	cols, ok := f.cols[name]
	f.mu.Unlock()

	if !ok {
		http.NotFound(w, r)
		return
	}

	fields := make([]map[string]string, 0, len(cols))
	for _, c := range cols {
		fields = append(fields, map[string]string{"name": c, "type": "STRING"})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"tableReference": map[string]string{"projectId": "p", "datasetId": "d", "tableId": name},
		"type":           "TABLE",
		"schema":         map[string]any{"fields": fields},
	})
}

func (f *fakeTablesAPI) set(table string, cols ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if cols == nil {
		delete(f.cols, table)
		return
	}

	f.cols[table] = cols
}

func (f *fakeTablesAPI) closeGateLater() chan struct{} {
	gate := make(chan struct{})
	f.mu.Lock()
	f.gate = gate
	f.mu.Unlock()

	return gate
}

func (f *fakeTablesAPI) openGate(gate chan struct{}) {
	f.mu.Lock()
	f.gate = nil
	f.mu.Unlock()
	close(gate)
}

func newRefreshTestStore(t *testing.T, baseURL, cacheDir string, apiEnabled bool, extra ...catalog.StoreOption) *catalog.Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.BigQueryAPIEnabled = apiEnabled
	opts.CacheDir = cacheDir
	opts.CacheTTLSeconds = 3600

	storeOpts := append([]catalog.StoreOption{
		catalog.WithRestClient(catalog.NewRestClient(
			catalog.WithBaseURL(baseURL),
			catalog.WithTokenProvider(func(context.Context) (string, error) { return "token", nil }),
		)),
	}, extra...)

	store, err := catalog.NewStore(opts, storeOpts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	return store
}

func tableColumns(meta *catalog.TableMeta) []string {
	if meta == nil {
		return nil
	}

	out := make([]string, 0, len(meta.Schema))
	for _, c := range meta.Schema {
		out = append(out, c.Name)
	}

	return out
}

func lookupColumns(store *catalog.Store, table string) []string {
	meta, ok := store.GetTable(catalog.TableRef{Table: table})
	if !ok {
		return nil
	}

	return tableColumns(meta)
}

func requireColumnsEventually(t *testing.T, store *catalog.Store, table string, want ...string) {
	t.Helper()

	require.Eventually(t, func() bool {
		return slicesEqual(lookupColumns(store, table), want)
	}, 10*time.Second, 5*time.Millisecond, "table %s never had columns %v (has %v)", table, want, lookupColumns(store, table))
}

func slicesEqual(a, b []string) bool {
	return fmt.Sprint(a) == fmt.Sprint(b)
}

func TestParseTableRef(t *testing.T) {
	t.Parallel()

	cases := map[string]catalog.TableRef{
		"t":                             {Table: "t"},
		"d.t":                           {Dataset: "d", Table: "t"},
		"p.d.t":                         {Project: "p", Dataset: "d", Table: "t"},
		"p:d.t":                         {Project: "p", Dataset: "d", Table: "t"},
		"`my-proj.d.t`":                 {Project: "my-proj", Dataset: "d", Table: "t"},
		"`my-proj`.`d`.t":               {Project: "my-proj", Dataset: "d", Table: "t"},
		"`my-proj.d`.t":                 {Project: "my-proj", Dataset: "d", Table: "t"},
		"example.com:proj.d.events":     {Project: "example.com:proj", Dataset: "d", Table: "events"},
		"example.com:proj:d.events":     {Project: "example.com:proj", Dataset: "d", Table: "events"},
		"`example.com:proj`.d.events":   {Project: "example.com:proj", Dataset: "d", Table: "events"},
		"`example.com:proj.d`.events":   {Project: "example.com:proj", Dataset: "d", Table: "events"},
		"sub.example.com:proj:d.events": {Project: "sub.example.com:proj", Dataset: "d", Table: "events"},
		"sub.example.com:proj.d.events": {Project: "sub.example.com:proj", Dataset: "d", Table: "events"},
	}
	for in, want := range cases {
		got, err := catalog.ParseTableRef(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}

	for _, bad := range []string{
		"",
		"p..t",
		"`p..t`",
		".p.d.t",
		"a..b.c",
		"a.b.c.d",
		"`.`",
		"d.",
		".t",
		"example.com::d.t",
		":proj.d.t",
		".example.com:proj.d.t",
		"example..com:proj.d.t",
		"example.com:proj:d..t",
		"`unterminated",
	} {
		_, err := catalog.ParseTableRef(bad)
		assert.ErrorIs(t, err, catalog.ErrInvalidTableRef, bad)
	}
}

// TestStoreRefreshTableRefetchesSchema changes a cached table's schema in
// BigQuery: lookups keep the cached schema until RefreshTable, serve it while
// the refetch runs, and then see the new schema, which also reaches the disk
// cache.
func TestStoreRefreshTableRefetchesSchema(t *testing.T) {
	t.Parallel()

	api, srv := newFakeTablesAPI(t, map[string][]string{"t": {"a"}})
	cacheDir := t.TempDir()
	store := newRefreshTestStore(t, srv.URL, cacheDir, true)
	ref := catalog.TableRef{Table: "t"}

	meta, ok := store.WaitForTable(t.Context(), ref, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, []string{"a"}, tableColumns(meta))

	api.set("t", "a", "b")
	assert.Equal(t, []string{"a"}, lookupColumns(store, "t"), "cached schema must stay until a refresh")
	assert.Equal(t, int32(1), api.requests.Load())

	gate := api.closeGateLater()
	stats, err := store.RefreshTable(ref)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{Queued: 1}, stats)

	<-api.arrived
	assert.Equal(t, []string{"a"}, lookupColumns(store, "t"), "the cached schema is served while the refetch runs")
	api.openGate(gate)

	requireColumnsEventually(t, store, "t", "a", "b")

	reader := newRefreshTestStore(t, srv.URL, cacheDir, false)
	assert.Equal(t, []string{"a", "b"}, lookupColumns(reader, "t"), "the refetch must update the disk cache")
}

// TestStoreRefreshTableForgetsDeletedTable refreshes a table that BigQuery
// no longer has: its metadata leaves memory and the disk cache.
func TestStoreRefreshTableForgetsDeletedTable(t *testing.T) {
	t.Parallel()

	api, srv := newFakeTablesAPI(t, map[string][]string{"gone": {"a"}})
	cacheDir := t.TempDir()
	store := newRefreshTestStore(t, srv.URL, cacheDir, true)
	ref := catalog.TableRef{Table: "gone"}

	_, ok := store.WaitForTable(t.Context(), ref, 5*time.Second)
	require.True(t, ok)

	api.set("gone")
	assert.Equal(t, []string{"a"}, lookupColumns(store, "gone"))

	_, err := store.RefreshTable(ref)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_, found := store.GetTable(ref)
		return !found && !store.IsPending(ref)
	}, 10*time.Second, 5*time.Millisecond)

	reader := newRefreshTestStore(t, srv.URL, cacheDir, false)
	_, found := reader.GetTable(ref)
	assert.False(t, found, "the disk cache row must be deleted")
}

// TestStoreRefreshTableWithoutAPIRereadsDiskCache has a store without API
// access share a disk cache with one that refetches: the reader keeps its
// in-memory copy until RefreshTable, then reads the updated row.
func TestStoreRefreshTableWithoutAPIRereadsDiskCache(t *testing.T) {
	t.Parallel()

	api, srv := newFakeTablesAPI(t, map[string][]string{"t": {"a"}})
	cacheDir := t.TempDir()
	writer := newRefreshTestStore(t, srv.URL, cacheDir, true)
	reader := newRefreshTestStore(t, srv.URL, cacheDir, false)
	ref := catalog.TableRef{Table: "t"}

	_, ok := writer.WaitForTable(t.Context(), ref, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, []string{"a"}, lookupColumns(reader, "t"))

	api.set("t", "a", "b")
	_, err := writer.RefreshTable(ref)
	require.NoError(t, err)
	requireColumnsEventually(t, writer, "t", "a", "b")

	assert.Equal(t, []string{"a"}, lookupColumns(reader, "t"), "the reader keeps its copy until a refresh")

	stats, err := reader.RefreshTable(ref)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{Evicted: 1}, stats)
	assert.Equal(t, []string{"a", "b"}, lookupColumns(reader, "t"))
	assert.Equal(t, int32(2), api.requests.Load(), "the reader never calls the API")
}

func TestStoreRefreshTableKeepsStaticTables(t *testing.T) {
	t.Parallel()

	api, srv := newFakeTablesAPI(t, map[string][]string{})
	store := newRefreshTestStore(t, srv.URL, t.TempDir(), true)
	store.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "p", Dataset: "d", Table: "pinned"},
		Schema: []catalog.ColumnMeta{{Name: "a", Type: "STRING"}},
	})

	stats, err := store.RefreshTable(catalog.TableRef{Table: "pinned"})
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{Static: 1}, stats)
	assert.Equal(t, []string{"a"}, lookupColumns(store, "pinned"))
	assert.Equal(t, int32(0), api.requests.Load())

	opts := bqconfig.DefaultLSPOptions()
	bare, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = bare.Close() })
	_, err = bare.RefreshTable(catalog.TableRef{Table: "t"})
	require.ErrorIs(t, err, catalog.ErrInvalidTableRef, "without defaults the reference is incomplete")
}

// TestStoreRefreshTableFetchQueueBound fills the fetch queue behind two
// blocked workers. Refreshes up to the queue size succeed; the next one
// fails with ErrFetchQueueFull instead of blocking.
func TestStoreRefreshTableFetchQueueBound(t *testing.T) {
	t.Parallel()

	const (
		workers   = 2
		queueSize = 128
	)

	api, srv := newFakeTablesAPI(t, map[string][]string{})
	store := newRefreshTestStore(t, srv.URL, t.TempDir(), true)
	gate := api.closeGateLater()
	t.Cleanup(func() { api.openGate(gate) })

	refresh := func(i int) error {
		_, err := store.RefreshTable(catalog.TableRef{Table: fmt.Sprintf("t%03d", i)})
		return err
	}

	for i := range workers {
		require.NoError(t, refresh(i))
	}
	for range workers {
		select {
		case <-api.arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("fetch workers never reached the API")
		}
	}

	for i := workers; i < workers+queueSize; i++ {
		require.NoError(t, refresh(i), "refresh %d is within the queue size", i)
	}

	err := refresh(workers + queueSize)
	require.ErrorIs(t, err, catalog.ErrFetchQueueFull)
	assert.Contains(t, err.Error(), "128")
}

// TestStoreRefreshAllRefetchesOnLookup marks every cached table stale. No
// fetch starts until a table is looked up, a looked-up table serves its
// cached schema until the refetch lands, and unused tables are never
// fetched.
func TestStoreRefreshAllRefetchesOnLookup(t *testing.T) {
	t.Parallel()

	api, srv := newFakeTablesAPI(t, map[string][]string{"t1": {"a"}, "t2": {"a"}})
	store := newRefreshTestStore(t, srv.URL, t.TempDir(), true)
	store.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "p", Dataset: "d", Table: "pinned"},
		Schema: []catalog.ColumnMeta{{Name: "a", Type: "STRING"}},
	})

	for _, name := range []string{"t1", "t2"} {
		_, ok := store.WaitForTable(t.Context(), catalog.TableRef{Table: name}, 5*time.Second)
		require.True(t, ok)
	}
	require.Equal(t, int32(2), api.requests.Load())

	api.set("t1", "a", "b")
	api.set("t2", "a", "b")
	assert.Equal(t, []string{"a"}, lookupColumns(store, "t1"), "cached schema must stay until a refresh")
	assert.Equal(t, int32(2), api.requests.Load())

	stats := store.RefreshAll()
	assert.Equal(t, catalog.RefreshStats{Stale: 2, Static: 1}, stats)
	assert.Equal(t, int32(2), api.requests.Load(), "RefreshAll must not fetch by itself")

	requireColumnsEventually(t, store, "t1", "a", "b")
	assert.Equal(t, int32(3), api.requests.Load(), "only the looked-up table is refetched")

	requireColumnsEventually(t, store, "t2", "a", "b")
	assert.Equal(t, int32(4), api.requests.Load())

	// Once refetched, a table is fresh again: more lookups fetch nothing.
	for range 10 {
		lookupColumns(store, "t1")
	}
	assert.Equal(t, int32(4), api.requests.Load())
}

// TestStoreRefreshAllPastFetchQueue refreshes more cached tables than the
// fetch queue holds and looks all of them up while the API is blocked.
// Lookups never block and serve the cached schema, the overflow is logged,
// and every table reaches its new schema once the API answers.
func TestStoreRefreshAllPastFetchQueue(t *testing.T) {
	t.Parallel()

	const tables = 200 // more than the 128-entry fetch queue plus 2 workers

	cols := make(map[string][]string, tables)
	names := make([]string, 0, tables)
	for i := range tables {
		name := fmt.Sprintf("t%03d", i)
		names = append(names, name)
		cols[name] = []string{"a"}
	}

	api, srv := newFakeTablesAPI(t, cols)
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	store := newRefreshTestStore(t, srv.URL, t.TempDir(), true, catalog.WithLogger(logger))

	for _, name := range names {
		_, ok := store.WaitForTable(t.Context(), catalog.TableRef{Table: name}, 5*time.Second)
		require.True(t, ok, name)
	}

	for _, name := range names {
		api.set(name, "a", "b")
	}

	gate := api.closeGateLater()
	assert.Equal(t, catalog.RefreshStats{Stale: tables}, store.RefreshAll())

	for _, name := range names {
		assert.Equal(t, []string{"a"}, lookupColumns(store, name), "%s serves its cached schema", name)
	}
	assert.Contains(t, logs.String(), "bigquery fetch queue is full")

	api.openGate(gate)
	for _, name := range names {
		requireColumnsEventually(t, store, name, "a", "b")
	}
}

// TestStoreRefreshAllRefetchesDiskRowsOnLookup looks up, after RefreshAll, a
// table that is only in the disk cache, written before the refresh. The row
// is served and refetched like a stale in-memory entry.
func TestStoreRefreshAllRefetchesDiskRowsOnLookup(t *testing.T) {
	t.Parallel()

	api, srv := newFakeTablesAPI(t, map[string][]string{"t": {"a"}})
	cacheDir := t.TempDir()
	writer := newRefreshTestStore(t, srv.URL, cacheDir, true)
	_, ok := writer.WaitForTable(t.Context(), catalog.TableRef{Table: "t"}, 5*time.Second)
	require.True(t, ok)

	store := newRefreshTestStore(t, srv.URL, cacheDir, true)
	assert.Equal(t, catalog.RefreshStats{}, store.RefreshAll())

	api.set("t", "a", "b")
	gate := api.closeGateLater()
	assert.Equal(t, []string{"a"}, lookupColumns(store, "t"), "the disk row is served while it is refetched")
	select {
	case <-api.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the first lookup of a stale disk row must queue its refetch")
	}
	api.openGate(gate)
	requireColumnsEventually(t, store, "t", "a", "b")
	assert.Equal(t, int32(2), api.requests.Load())
}

func TestStoreRefreshAllWithoutAPIRereadsDiskCache(t *testing.T) {
	t.Parallel()

	api, srv := newFakeTablesAPI(t, map[string][]string{"t": {"a"}})
	cacheDir := t.TempDir()
	writer := newRefreshTestStore(t, srv.URL, cacheDir, true)
	reader := newRefreshTestStore(t, srv.URL, cacheDir, false)

	_, ok := writer.WaitForTable(t.Context(), catalog.TableRef{Table: "t"}, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, []string{"a"}, lookupColumns(reader, "t"))

	api.set("t", "a", "b")
	_, err := writer.RefreshTable(catalog.TableRef{Table: "t"})
	require.NoError(t, err)
	requireColumnsEventually(t, writer, "t", "a", "b")
	assert.Equal(t, []string{"a"}, lookupColumns(reader, "t"))

	assert.Equal(t, catalog.RefreshStats{Evicted: 1}, reader.RefreshAll())
	assert.Equal(t, []string{"a", "b"}, lookupColumns(reader, "t"))
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}
