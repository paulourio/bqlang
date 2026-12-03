package catalog

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestM4RefreshAllDoesNotResurrectLatestPartitionAndClearsDryRuns(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	dir := t.TempDir()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = dir
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(opts, WithClock(clock.Now))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	ref := TableRef{Project: "p", Dataset: "d", Table: "events"}
	lp := &LatestPartitionResult{
		HasPartition: true,
		Column:       "dt",
		Since:        "'2030-01-01'",
		HasData:      true,
		FetchedAt:    clock.Now(),
	}

	// Seed latest_partition in both memory and SQLite at T0.
	store.putLatestPartitionMemory(ref.NormalizedKey(), lp, clock.Now(), clock.Now())
	store.disk.putLatestPartition(ref, lp, clock.Now())

	// Seed a cached dry run entry.
	dryKey := dryRunDigest("p", "d", "SELECT 1")
	store.mu.Lock()
	store.putDryRunLocked(dryKey, &DryRunResult{TotalBytesProcessed: 42}, clock.Now())
	store.mu.Unlock()

	gotLP, ok := store.CachedLatestPartition(ref)
	require.True(t, ok)
	assert.Equal(t, "'2030-01-01'", gotLP.Since)

	// Call RefreshAll on the EXACT same clock tick T0 (tests monotonic refreshAt).
	store.RefreshAll()

	// CachedLatestPartition must not resurrect the stale SQLite row.
	_, ok = store.CachedLatestPartition(ref)
	assert.False(t, ok, "RefreshAll must not resurrect stale latest_partition_cache row from SQLite")

	// Dry-run cache must be cleared on RefreshAll.
	store.mu.RLock()
	assert.Empty(t, store.dryRuns)
	assert.Empty(t, store.dryRunOrder)
	assert.Zero(t, store.dryRunEntries.Load())
	firstRefreshAt := store.refreshAt.Load()
	store.mu.RUnlock()

	// Backward clock step + second RefreshAll must keep refreshAt strictly monotonic.
	clock.Advance(-time.Hour)
	store.RefreshAll()
	assert.Greater(t, store.refreshAt.Load(), firstRefreshAt, "refreshAt must remain monotonic across backward clock steps")

	// A post-RefreshAll latest partition written with fetchStartTime is served.
	postFetch := store.fetchStartTime()
	freshLP := &LatestPartitionResult{
		HasPartition: true,
		Column:       "dt",
		Since:        "'2030-01-02'",
		HasData:      true,
		FetchedAt:    postFetch,
	}
	store.disk.putLatestPartition(ref, freshLP, postFetch)

	gotLP, ok = store.CachedLatestPartition(ref)
	require.True(t, ok)
	assert.Equal(t, "'2030-01-02'", gotLP.Since)
}

func TestM4MissingTableClearsLatestPartitionInMemoryAndDisk(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	ref := TableRef{Project: "p", Dataset: "d", Table: "deleted_tbl"}
	lp := &LatestPartitionResult{HasPartition: true, Column: "dt", Since: "'2030-01-01'", HasData: true}

	t.Run("forgetMissingTable", func(t *testing.T) {
		t.Parallel()

		store := newDiskOnlyStore(t, t.TempDir(), clock.Now)
		store.putLatestPartitionMemory(ref.NormalizedKey(), lp, clock.Now(), clock.Now())
		store.disk.putLatestPartition(ref, lp, clock.Now())

		store.forgetMissingTable(ref)

		_, ok := store.CachedLatestPartition(ref)
		assert.False(t, ok, "forgetMissingTable must evict latest partition from memory and SQLite")
	})

	t.Run("processFetch 404", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(srv.Close)

		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = "p"
		opts.DefaultDataset = "d"
		opts.BigQueryAPIEnabled = true
		opts.CacheDir = t.TempDir()
		opts.CacheTTLSeconds = 3600

		store, err := NewStore(
			opts,
			WithClock(clock.Now),
			WithRestClient(NewRestClient(
				WithBaseURL(srv.URL),
				WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
			)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		store.putLatestPartitionMemory(ref.NormalizedKey(), lp, clock.Now(), clock.Now())
		store.disk.putLatestPartition(ref, lp, clock.Now())

		store.processFetch(ref)

		_, ok := store.CachedLatestPartition(ref)
		assert.False(t, ok, "404 in processFetch must clear latest partition from memory and SQLite")
	})
}

func TestM4RefreshTableInvalidatesDynamicModelsAndRoutines(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts, WithClock(clock.Now))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	dynRef := TableRef{Project: "p", Dataset: "d", Table: "item"}
	staticRef := TableRef{Project: "p", Dataset: "d", Table: "pinned_item"}

	store.mu.Lock()
	store.models.putLocked(store, dynRef.NormalizedKey(), dynRef, &ModelMeta{Ref: dynRef, ModelType: "KMEANS"}, clock.Now(), false)
	store.routines.putLocked(store, dynRef.NormalizedKey(), dynRef, &RoutineMeta{Ref: dynRef, RoutineType: "SCALAR_FUNCTION"}, clock.Now(), false)
	store.mu.Unlock()

	store.PutModel(&ModelMeta{Ref: staticRef, ModelType: "KMEANS"})
	store.PutRoutine(&RoutineMeta{Ref: staticRef, RoutineType: "SCALAR_FUNCTION"})

	_, err = store.RefreshTable(dynRef)
	require.NoError(t, err)
	_, err = store.RefreshTable(staticRef)
	require.NoError(t, err)

	store.mu.RLock()
	assert.NotContains(t, store.models.entries, dynRef.NormalizedKey(), "dynamic model must be invalidated by RefreshTable")
	assert.NotContains(t, store.routines.entries, dynRef.NormalizedKey(), "dynamic routine must be invalidated by RefreshTable")
	assert.Contains(t, store.models.entries, staticRef.NormalizedKey(), "static model must survive RefreshTable")
	assert.Contains(t, store.routines.entries, staticRef.NormalizedKey(), "static routine must survive RefreshTable")
	store.mu.RUnlock()
}

func TestM4AnyRefPendingLockedCaseInsensitive(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts, WithClock(clock.Now))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	mixedRef := TableRef{Project: "MyProj", Dataset: "MyDS", Table: "MyTable"}

	store.mu.Lock()
	store.pending[mixedRef.NormalizedKey()] = struct{}{}
	isPending := store.anyRefPendingLocked([]TableRef{mixedRef}, clock.Now())
	store.mu.Unlock()

	assert.True(t, isPending, "anyRefPendingLocked must look up s.pending with NormalizedKey()")
}

func TestM4CacheDiskReadCachesStaleDiskRowInMemory(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	dir := t.TempDir()
	ref := TableRef{Project: "p", Dataset: "d", Table: "stale_tbl"}
	meta := &TableMeta{Ref: ref, Type: TableTypeTable, Schema: []ColumnMeta{{Name: "id", Type: "INT64"}}}

	// Seed SQLite at T0.
	seeder := newDiskOnlyStore(t, dir, clock.Now)
	seeder.disk.putTable(meta, clock.Now())

	// Create API-enabled store with failing REST server (simulates offline/backoff).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = dir
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(
		opts,
		WithClock(clock.Now),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	var diskReads atomic.Int32
	store.afterDiskRead = func(TableRef) {
		diskReads.Add(1)
	}

	clock.Advance(time.Second)
	store.RefreshAll()

	// First GetTable reads from SQLite and caches the stale row in memory.
	got, ok := store.GetTable(ref)
	require.True(t, ok)
	assert.Equal(t, "id", got.Schema[0].Name)
	assert.Equal(t, int32(1), diskReads.Load())

	// Subsequent lookups must hit memory instead of re-reading SQLite on every keystroke.
	for range 5 {
		got, ok = store.GetTable(ref)
		require.True(t, ok)
		assert.Equal(t, "id", got.Schema[0].Name)
	}
	assert.Equal(t, int32(1), diskReads.Load(), "stale disk row must be cached in memory to avoid repeated SQLite reads")
}

func TestM4ResolveStage2BaseTableSkipsStaleDiskAndBroadcastsFetchDone(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	dir := t.TempDir()
	baseRef := TableRef{Project: "p", Dataset: "d", Table: "base"}
	staleMeta := &TableMeta{
		Ref:    baseRef,
		Type:   TableTypeTable,
		Schema: []ColumnMeta{{Name: "old_col", Type: "INT64"}},
	}

	seeder := newDiskOnlyStore(t, dir, clock.Now)
	seeder.disk.putTable(staleMeta, clock.Now())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/projects/p/datasets/d/tables/base" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tableReference": map[string]string{"projectId": "p", "datasetId": "d", "tableId": "base"},
				"type":           "TABLE",
				"schema":         map[string]any{"fields": []map[string]string{{"name": "fresh_col", "type": "INT64"}}},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = dir
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(
		opts,
		WithClock(clock.Now),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	clock.Advance(time.Second)
	store.RefreshAll()

	// Snapshot fetchDoneCh before resolveStage2BaseTable runs.
	store.mu.Lock()
	doneCh := store.fetchDoneCh
	store.mu.Unlock()

	got, ok := store.resolveStage2BaseTable(baseRef)
	require.True(t, ok)
	require.Len(t, got.Schema, 1)
	assert.Equal(t, "fresh_col", got.Schema[0].Name, "stale disk row must be bypassed in favor of fresh REST fetch")

	select {
	case <-doneCh:
	default:
		t.Fatal("resolveStage2BaseTable must call broadcastFetchDoneLocked after storing fresh metadata")
	}
}
