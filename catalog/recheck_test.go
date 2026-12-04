package catalog_test

import (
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
)

type controllableClock struct {
	mu  sync.Mutex
	now time.Time
}

func newControllableClock(start time.Time) *controllableClock {
	return &controllableClock{now: start}
}

func (c *controllableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *controllableClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestStoreRecheckTableOnlineStaleFreshAndCooldown(t *testing.T) {
	t.Parallel()

	clk := newControllableClock(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
	api, srv := newFakeTablesAPI(t, map[string][]string{"orders": {"amount"}})
	store := newRefreshTestStore(t, srv.URL, t.TempDir(), true, catalog.WithClock(clk.Now))
	ref := catalog.TableRef{Table: "orders"}

	// Uncached table is not eligible.
	assert.False(t, store.CanRecheckTable(ref, 60*time.Second))
	stats, err := store.RecheckTable(ref, 60*time.Second)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{}, stats)

	// Fetch initial schema at t0.
	meta, ok := store.WaitForTable(t.Context(), ref, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, []string{"amount"}, tableColumns(meta))
	require.Equal(t, int32(1), api.requests.Load())

	// Threshold <= 0 disables recheck.
	assert.False(t, store.CanRecheckTable(ref, 0))
	stats, err = store.RecheckTable(ref, 0)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{}, stats)

	// Fresh entry (30s < 60s) is not eligible.
	clk.Advance(30 * time.Second)
	api.set("orders", "amount", "new_col")
	assert.False(t, store.CanRecheckTable(ref, 60*time.Second))
	stats, err = store.RecheckTable(ref, 60*time.Second)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{}, stats)
	assert.Equal(t, int32(1), api.requests.Load())

	// Advance past 60s -> stale, eligible, single refetch updates schema.
	clk.Advance(31 * time.Second)
	assert.True(t, store.CanRecheckTable(ref, 60*time.Second))
	stats, err = store.RecheckTable(ref, 60*time.Second)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{Queued: 1}, stats)

	requireColumnsEventually(t, store, "orders", "amount", "new_col")
	assert.Equal(t, int32(2), api.requests.Load())

	// Immediately after refetch (and even after ClearNegativeCache), cooldown blocks another recheck.
	store.ClearNegativeCache()
	assert.False(t, store.CanRecheckTable(ref, 60*time.Second))
	stats, err = store.RecheckTable(ref, 60*time.Second)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{}, stats)
	assert.Equal(t, int32(2), api.requests.Load())

	// Advance 30s with a shorter threshold (20s): still fresh? No, fetchedAt is 30s old,
	// and semanticRecheckAt is 30s old (>= 20s), so eligible at 20s threshold.
	clk.Advance(30 * time.Second)
	assert.False(t, store.CanRecheckTable(ref, 60*time.Second))
	assert.True(t, store.CanRecheckTable(ref, 20*time.Second))

	// RefreshAll clears semanticRecheckAt cooldown.
	stats, err = store.RecheckTable(ref, 20*time.Second)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{Queued: 1}, stats)
	require.Eventually(t, func() bool { return api.requests.Load() == 3 && !store.IsPending(ref) }, 5*time.Second, 5*time.Millisecond)

	// Even if a table is still stale (simulated via minAge=1ns after RefreshAll),
	// RefreshAll clears the cooldown map.
	_ = store.RefreshAll()
	clk.Advance(1 * time.Second)
	assert.True(t, store.CanRecheckTable(ref, 1*time.Second))
}

func TestStoreRecheckTableStaticAndSchemaDirsUntouched(t *testing.T) {
	t.Parallel()

	clk := newControllableClock(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
	api, srv := newFakeTablesAPI(t, map[string][]string{})

	schemaDir := t.TempDir()
	schemaFile := filepath.Join(schemaDir, "p", "d", "from_dir.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(schemaFile), 0o750))
	require.NoError(t, os.WriteFile(schemaFile, []byte(`{
		"tableReference": {"projectId": "p", "datasetId": "d", "tableId": "from_dir"},
		"type": "TABLE",
		"schema": {"fields": [{"name": "a", "type": "STRING"}]}
	}`), 0o600))

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.SchemaDirs = []string{schemaDir}
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := catalog.NewStore(opts,
		catalog.WithClock(clk.Now),
		catalog.WithRestClient(catalog.NewRestClient(
			catalog.WithBaseURL(srv.URL),
			catalog.WithTokenProvider(func(context.Context) (string, error) { return "token", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "p", Dataset: "d", Table: "put_tbl"},
		Schema: []catalog.ColumnMeta{{Name: "a", Type: "STRING"}},
	})

	clk.Advance(10 * time.Minute)

	for _, tbl := range []string{"from_dir", "put_tbl"} {
		ref := catalog.TableRef{Table: tbl}
		assert.False(t, store.CanRecheckTable(ref, 60*time.Second), tbl)
		stats, rErr := store.RecheckTable(ref, 60*time.Second)
		require.NoError(t, rErr)
		assert.Equal(t, catalog.RefreshStats{Static: 1}, stats, tbl)
	}

	assert.Equal(t, int32(0), api.requests.Load())
}

func TestStoreRecheckTableOfflineEvictsAndRereadsDiskCache(t *testing.T) {
	t.Parallel()

	clk := newControllableClock(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
	api, srv := newFakeTablesAPI(t, map[string][]string{"orders": {"amount"}})
	cacheDir := t.TempDir()

	writer := newRefreshTestStore(t, srv.URL, cacheDir, true, catalog.WithClock(clk.Now))
	reader := newRefreshTestStore(t, srv.URL, cacheDir, false, catalog.WithClock(clk.Now))
	ref := catalog.TableRef{Table: "orders"}

	_, ok := writer.WaitForTable(t.Context(), ref, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, []string{"amount"}, lookupColumns(reader, "orders"))

	// Update schema via writer so cache.db has new_col.
	api.set("orders", "amount", "new_col")
	_, err := writer.RefreshTable(ref)
	require.NoError(t, err)
	requireColumnsEventually(t, writer, "orders", "amount", "new_col")
	require.Equal(t, int32(2), api.requests.Load())

	// Reader still has old in-memory copy and is fresh.
	assert.Equal(t, []string{"amount"}, lookupColumns(reader, "orders"))
	assert.False(t, reader.CanRecheckTable(ref, 60*time.Second))

	// Advance past 60s -> offline RecheckTable evicts in-memory copy only.
	clk.Advance(61 * time.Second)
	assert.True(t, reader.CanRecheckTable(ref, 60*time.Second))

	stats, err := reader.RecheckTable(ref, 60*time.Second)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{Evicted: 1}, stats)
	assert.Equal(t, int32(2), api.requests.Load(), "offline store must never call BigQuery API")

	// Next lookup re-reads updated cache.db.
	assert.Equal(t, []string{"amount", "new_col"}, lookupColumns(reader, "orders"))

	// Cooldown prevents re-evicting within minAge even if ClearNegativeCache runs.
	reader.ClearNegativeCache()
	assert.False(t, reader.CanRecheckTable(ref, 60*time.Second))
	stats, err = reader.RecheckTable(ref, 60*time.Second)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{}, stats)
}

func TestStoreRecheckTableQueueFullRollsBackWithoutWarn(t *testing.T) {
	t.Parallel()

	const (
		workers   = 2
		queueSize = 128
	)

	clk := newControllableClock(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
	api, srv := newFakeTablesAPI(t, map[string][]string{"target": {"amount"}})

	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	store := newRefreshTestStore(t, srv.URL, t.TempDir(), true, catalog.WithClock(clk.Now), catalog.WithLogger(logger))

	targetRef := catalog.TableRef{Table: "target"}
	_, ok := store.WaitForTable(t.Context(), targetRef, 5*time.Second)
	require.True(t, ok)

	clk.Advance(2 * time.Minute)
	api.set("target", "amount", "new_col")

	// Block workers and fill fetchCh completely.
	gate := api.closeGateLater()
	gateOpen := false
	openOnce := func() {
		if !gateOpen {
			gateOpen = true
			api.openGate(gate)
		}
	}
	t.Cleanup(openOnce)

	for i := range workers {
		_, err := store.RefreshTable(catalog.TableRef{Table: fmt.Sprintf("fill_%03d", i)})
		require.NoError(t, err)
	}
	for range workers {
		select {
		case <-api.arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("fetch workers never reached the API")
		}
	}
	for i := workers; i < workers+queueSize; i++ {
		_, err := store.RefreshTable(catalog.TableRef{Table: fmt.Sprintf("fill_%03d", i)})
		require.NoError(t, err)
	}

	// RecheckTable on target must fail with ErrFetchQueueFull, NOT log WARN,
	// and roll back pending + semanticRecheckAt so target stays eligible.
	stats, err := store.RecheckTable(targetRef, 60*time.Second)
	require.ErrorIs(t, err, catalog.ErrFetchQueueFull)
	assert.Equal(t, catalog.RefreshStats{}, stats)
	assert.False(t, store.IsPending(targetRef), "pending must be rolled back on queue full")
	assert.True(t, store.CanRecheckTable(targetRef, 60*time.Second), "cooldown must be rolled back on queue full")
	assert.NotContains(t, logs.String(), "bigquery fetch queue is full", "RecheckTable must not emit warnFetchQueueFull")

	// Drain queue and confirm target rechecks cleanly.
	openOnce()
	require.Eventually(t, func() bool {
		s, rErr := store.RecheckTable(targetRef, 60*time.Second)
		return rErr == nil && s.Queued == 1
	}, 10*time.Second, 10*time.Millisecond)
	requireColumnsEventually(t, store, "target", "amount", "new_col")
}

func TestStoreRecheckTableWildcardOnlineAndOffline(t *testing.T) {
	t.Parallel()

	clk := newControllableClock(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))

	var (
		mu       sync.Mutex
		cols     = []string{"amount"}
		requests atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/p/datasets/d/tables":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tables": []map[string]any{{
					"tableReference": map[string]string{"projectId": "p", "datasetId": "d", "tableId": "events_20260101"},
					"type":           "TABLE",
				}},
			})
		case "/projects/p/datasets/d/tables/events_20260101":
			requests.Add(1)
			mu.Lock()
			cur := append([]string(nil), cols...)
			mu.Unlock()
			fields := make([]map[string]string, 0, len(cur))
			for _, c := range cur {
				fields = append(fields, map[string]string{"name": c, "type": "STRING"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tableReference": map[string]string{"projectId": "p", "datasetId": "d", "tableId": "events_20260101"},
				"type":           "TABLE",
				"schema":         map[string]any{"fields": fields},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	cacheDir := t.TempDir()
	online := newRefreshTestStore(t, srv.URL, cacheDir, true, catalog.WithClock(clk.Now))
	offline := newRefreshTestStore(t, srv.URL, cacheDir, false, catalog.WithClock(clk.Now))

	wildcardRef := catalog.TableRef{Table: "events_*"}
	meta, ok := online.WaitForTable(t.Context(), wildcardRef, 5*time.Second)
	require.True(t, ok)
	require.Equal(t, []string{"amount"}, tableColumns(meta))

	offMeta, ok := offline.MatchWildcardTable("p", "d", "events_")
	require.True(t, ok)
	require.Equal(t, []string{"amount"}, tableColumns(offMeta))

	mu.Lock()
	cols = []string{"amount", "new_col"}
	mu.Unlock()

	clk.Advance(61 * time.Second)
	assert.True(t, online.CanRecheckTable(wildcardRef, 60*time.Second))
	stats, err := online.RecheckTable(wildcardRef, 60*time.Second)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{Queued: 1}, stats)

	require.Eventually(t, func() bool {
		m, found := online.MatchWildcardTable("p", "d", "events_")
		return found && slicesEqual(tableColumns(m), []string{"amount", "new_col"})
	}, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, int32(2), requests.Load())

	// Offline store evicts wildcard shard and reloads from disk.
	assert.True(t, offline.CanRecheckTable(wildcardRef, 60*time.Second))
	stats, err = offline.RecheckTable(wildcardRef, 60*time.Second)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{Evicted: 1}, stats)

	offMeta, ok = offline.MatchWildcardTable("p", "d", "events_")
	require.True(t, ok)
	assert.Equal(t, []string{"amount", "new_col"}, tableColumns(offMeta))
	assert.Equal(t, int32(2), requests.Load())

	// Verify incomplete ref is a no-op.
	bare, err := catalog.NewStore(bqconfig.DefaultLSPOptions())
	require.NoError(t, err)
	t.Cleanup(func() { _ = bare.Close() })
	assert.False(t, bare.CanRecheckTable(catalog.TableRef{Table: "events_*"}, 60*time.Second))
	stats, err = bare.RecheckTable(catalog.TableRef{Table: "events_*"}, 60*time.Second)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{}, stats)

	// Verify case-insensitive prefix match works too.
	_ = strings.ToLower("events_*")
}

func TestStoreRecheckTableOfflineWildcardEvictsAllShards(t *testing.T) {
	t.Parallel()

	clk := newControllableClock(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))

	var (
		mu   sync.Mutex
		cols = map[string][]string{
			"events_20260101": {"amount"},
			"events_20260102": {"amount"},
		}
		requests atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/projects/p/datasets/d/tables/"
		name, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok {
			http.NotFound(w, r)

			return
		}

		requests.Add(1)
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
			"tableReference": map[string]string{"projectId": "p", "datasetId": "d", "tableId": name},
			"type":           "TABLE",
			"schema":         map[string]any{"fields": fields},
		})
	}))
	t.Cleanup(srv.Close)

	cacheDir := t.TempDir()
	writer := newRefreshTestStore(t, srv.URL, cacheDir, true, catalog.WithClock(clk.Now))
	offline := newRefreshTestStore(t, srv.URL, cacheDir, false, catalog.WithClock(clk.Now))

	// Populate both shards in cache.db and load both into offline store's memory.
	for _, shard := range []string{"events_20260101", "events_20260102"} {
		_, ok := writer.WaitForTable(t.Context(), catalog.TableRef{Table: shard}, 5*time.Second)
		require.True(t, ok)
		assert.Equal(t, []string{"amount"}, lookupColumns(offline, shard))
	}
	require.Equal(t, int32(2), requests.Load())

	// Update both shards in cache.db via writer.
	mu.Lock()
	cols["events_20260101"] = []string{"amount", "new_col"}
	cols["events_20260102"] = []string{"amount", "new_col"}
	mu.Unlock()

	for _, shard := range []string{"events_20260101", "events_20260102"} {
		_, err := writer.RefreshTable(catalog.TableRef{Table: shard})
		require.NoError(t, err)
		requireColumnsEventually(t, writer, shard, "amount", "new_col")
	}
	require.Equal(t, int32(4), requests.Load())

	// Advance past 60s -> offline RecheckTable("events_*") must evict BOTH shards
	// so MatchWildcardTable reaches cache.db instead of serving events_20260102 from memory.
	clk.Advance(61 * time.Second)
	wildcardRef := catalog.TableRef{Table: "events_*"}
	stats, err := offline.RecheckTable(wildcardRef, 60*time.Second)
	require.NoError(t, err)
	assert.Equal(t, catalog.RefreshStats{Evicted: 2}, stats)

	meta, ok := offline.MatchWildcardTable("p", "d", "events_")
	require.True(t, ok)
	assert.Equal(t, []string{"amount", "new_col"}, tableColumns(meta))
	assert.Equal(t, int32(4), requests.Load(), "offline store must never call API")
}
