package catalog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

type safeLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *safeLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// --- CB16: Approximated ML.PREDICT PCA & K-means columns ---

func TestApproximatedMLPredictProfilePCAAndKMeans(t *testing.T) {
	t.Parallel()

	tvfs := []tvfProfile{builtinTVFProfile("ML.PREDICT")}
	ctx := func() ApproximationContext {
		return ApproximationContext{
			InputsKnown:  true,
			InputColumns: []string{"user_id", "amount"},
		}
	}

	for _, col := range []string{
		"predicted_label",
		"predicted_label_probs",
		"principal_component_1",
		"PRINCIPAL_COMPONENT_4",
		"centroid_id",
		"CENTROID_ID",
		"nearest_centroids_distance",
		"NEAREST_CENTROIDS_DISTANCE",
		"user_id",
	} {
		assert.True(t, tvfsExplainName(tvfs, col, ctx), "ML.PREDICT profile should accept %q", col)
	}

	for _, bad := range []string{
		"principal_comp_1",
		"centroid_idx",
		"bogus_col",
	} {
		assert.False(t, tvfsExplainName(tvfs, bad, ctx), "ML.PREDICT profile should reject %q", bad)
	}
}

// --- CB17: Model cache expiry, 404 eviction, RefreshAll/ClearNegativeCache/PruneExpired, queue drop log ---

func TestWaitForModelRefetchesExpiredAnd404EvictsAndRefreshAllClears(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		status   = http.StatusOK
		response = `{"modelType":"PCA","trainingRuns":[{"results":[{"principalComponentInfos":[{"principalComponentId":"0"}]}]}]}`
		calls    atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		mu.Lock()
		st := status
		body := response
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = true
	opts.CacheTTLSeconds = 60
	opts.DefaultProject = "my-proj"
	opts.DefaultDataset = "analytics"

	s, err := NewStore(opts,
		WithClock(clock.Now),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	ref := TableRef{Table: "emb"}
	meta, ok := s.WaitForModel(t.Context(), ref, 5*time.Second)
	require.True(t, ok)
	assert.Equal(t, 1, meta.Components)

	// Expire the cached model and update server to return 3 components.
	clock.Advance(2 * time.Minute)
	mu.Lock()
	response = `{"modelType":"PCA","trainingRuns":[{"results":[{"principalComponentInfos":[{"principalComponentId":"0"},{"principalComponentId":"1"},{"principalComponentId":"2"}]}]}]}`
	mu.Unlock()

	meta, ok = s.WaitForModel(t.Context(), ref, 5*time.Second)
	require.True(t, ok)
	assert.Equal(t, 3, meta.Components, "WaitForModel must wait for refetch instead of returning expired entry")

	// RefreshAll must clear s.models, s.models.neg, and s.dryRunNeg.
	s.mu.Lock()
	recordNegBackoff(s.models.neg, "my-proj.analytics.missing", clock.Now())
	s.recordDryRunNegativeLocked(dryRunDigest("p", "d", "dr-key"), clock.Now(), errors.New("boom"))
	s.mu.Unlock()

	s.RefreshAll()

	s.mu.RLock()
	assert.Empty(t, s.models.entries, "RefreshAll must clear s.models")
	assert.Empty(t, s.models.neg, "RefreshAll must clear s.models.neg")
	assert.Empty(t, s.dryRunNeg, "RefreshAll must clear s.dryRunNeg")
	s.mu.RUnlock()

	// Refetch fresh model, then expire it and return HTTP 404 -> must evict from s.models.
	meta, ok = s.WaitForModel(t.Context(), ref, 5*time.Second)
	require.True(t, ok)
	assert.Equal(t, 3, meta.Components)

	clock.Advance(2 * time.Minute)
	mu.Lock()
	status = http.StatusNotFound
	response = `{"error":{"code":404,"message":"Not found: Model"}}`
	mu.Unlock()

	_, ok = s.WaitForModel(t.Context(), ref, 5*time.Second)
	assert.False(t, ok)

	s.mu.RLock()
	assert.NotContains(t, s.models.entries, "my-proj.analytics.emb", "HTTP 404 must evict deleted model from s.models")
	assert.Contains(t, s.models.neg, "my-proj.analytics.emb", "HTTP 404 records negative backoff")
	s.mu.RUnlock()

	// ClearNegativeCache must clear s.models.neg.
	s.ClearNegativeCache()
	s.mu.RLock()
	assert.Empty(t, s.models.neg, "ClearNegativeCache must clear s.models.neg")
	s.mu.RUnlock()

	// PruneExpired must evict expired s.models and s.models.neg.
	oldRef := TableRef{Project: "my-proj", Dataset: "analytics", Table: "old"}
	s.mu.Lock()
	s.models.putLocked(s, "my-proj.analytics.old", oldRef, &ModelMeta{Ref: oldRef}, clock.Now(), false)
	recordNegBackoff(s.models.neg, "my-proj.analytics.oldneg", clock.Now())
	s.mu.Unlock()

	clock.Advance(10 * time.Minute)
	s.PruneExpired()

	s.mu.RLock()
	assert.Empty(t, s.models.entries, "PruneExpired must prune expired s.models")
	assert.Empty(t, s.models.neg, "PruneExpired must prune expired s.models.neg")
	s.mu.RUnlock()
}

func TestModelFetchQueueOverflowLogsWarning(t *testing.T) {
	t.Parallel()

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(kmeansModelJSON))
	}))
	t.Cleanup(srv.Close)

	var logs safeLogBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = true
	opts.DefaultProject = "my-proj"
	opts.DefaultDataset = "analytics"

	s, err := NewStore(opts,
		WithLogger(logger),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		close(release)
		_ = s.Close()
	})

	// Occupy the single model worker first.
	_, _ = s.GetModel(TableRef{Table: "blocker"})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("model worker did not start request")
	}

	// Control: fill exactly modelQueueSize queued entries -> no warning.
	for i := range modelQueueSize {
		_, _ = s.GetModel(TableRef{Table: fmt.Sprintf("m_%d", i)})
	}
	assert.Empty(t, logs.String(), "queue at exact cap must not warn")

	// Over bound: one more lookup drops and logs queue_size.
	_, _ = s.GetModel(TableRef{Table: "overflow_1"})
	_, _ = s.GetModel(TableRef{Table: "overflow_2"})

	got := logs.String()
	assert.Contains(t, got, "bigquery model fetch queue is full")
	assert.Contains(t, got, "queue_size="+strconv.Itoa(modelQueueSize))
	assert.Equal(t, 1, strings.Count(got, "bigquery model fetch queue is full"), "warn once per overflow episode")
}

// --- CB18: diskMissMemo compaction, MatchWildcardTable guards, empty list cache delete ---

func TestDiskMissMemoCompactsStaleAndForgottenSlots(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	var m diskMissMemo

	added, firstRefusal := m.add("p.d.pinned", t0)
	require.True(t, added)
	require.False(t, firstRefusal)

	for range maxDiskMisses + 100 {
		added, firstRefusal = m.add("p.d.churn", t0)
		require.True(t, added)
		require.False(t, firstRefusal)
		m.forget("p.d.churn")
	}

	assert.False(t, m.full, "forgotten slots must not mark memo full")
	assert.Len(t, m.at, 1)

	added, firstRefusal = m.add("p.d.second", t0)
	assert.True(t, added, "2nd distinct missing table must be memoized")
	assert.False(t, firstRefusal)
	assert.True(t, m.fresh("p.d.pinned", t0))
	assert.True(t, m.fresh("p.d.second", t0))
	assert.Len(t, m.at, 2)
}

func TestMatchWildcardTableGuardsStaleAndDeletedDiskRows(t *testing.T) {
	t.Parallel()

	seedRef := TableRef{Project: "proj", Dataset: "ds", Table: "events_20260101"}
	seedMeta := &TableMeta{
		Ref:    seedRef,
		Type:   TableTypeTable,
		Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
	}

	t.Run("control fresh disk row is returned and cached", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
		s := newDiskOnlyStore(t, dir, clock.Now)
		s.disk.putTable(seedMeta, clock.Now())

		meta, ok := s.MatchWildcardTable("proj", "ds", "events_")
		require.True(t, ok)
		assert.Equal(t, seedRef.FullName(), meta.Ref.FullName())

		_, inMem := s.getEntryFromMemory(seedRef)
		assert.True(t, inMem)
	})

	t.Run("refuses to resurrect pre-RefreshAll stale disk row", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}

		writer := newDiskOnlyStore(t, dir, clock.Now)
		writer.disk.putTable(seedMeta, clock.Now())

		// Store with API enabled; RefreshAll sets refreshAt after the disk row's fetchedAt.
		clock.Advance(10 * time.Second)
		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = dir
		opts.CacheTTLSeconds = 3600
		opts.BigQueryAPIEnabled = true

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		s, err := NewStore(opts,
			WithClock(clock.Now),
			WithRestClient(NewRestClient(
				WithBaseURL(srv.URL),
				WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
			)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		s.RefreshAll()

		meta, ok := s.MatchWildcardTable("proj", "ds", "events_")
		assert.False(t, ok)
		assert.Nil(t, meta)

		_, inMem := s.getEntryFromMemory(seedRef)
		assert.False(t, inMem, "stale pre-RefreshAll disk row must not enter memory")
	})

	t.Run("refuses to resurrect table in negative backoff", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
		s := newDiskOnlyStore(t, dir, clock.Now)
		s.disk.putTable(seedMeta, clock.Now())

		s.mu.Lock()
		s.recordNegativeLocked(seedRef.FullName())
		s.mu.Unlock()

		meta, ok := s.MatchWildcardTable("proj", "ds", "events_")
		assert.False(t, ok)
		assert.Nil(t, meta)

		_, inMem := s.getEntryFromMemory(seedRef)
		assert.False(t, inMem)
	})

	t.Run("refuses to resurrect row deleted concurrently during disk read", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
		s := newDiskOnlyStore(t, dir, clock.Now)
		s.disk.putTable(seedMeta, clock.Now())
		s.afterDiskRead = func(ref TableRef) {
			s.forgetMissingTable(ref)
		}

		meta, ok := s.MatchWildcardTable("proj", "ds", "events_")
		assert.False(t, ok)
		assert.Nil(t, meta)

		_, inMem := s.getEntryFromMemory(seedRef)
		assert.False(t, inMem)
	})
}

func TestEmptyListFetchDeletesDiskListCache(t *testing.T) {
	t.Parallel()

	var empty atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/datasets") {
			if empty.Load() {
				_, _ = w.Write([]byte(`{}`))
				return
			}
			_, _ = w.Write([]byte(`{"datasets":[{"datasetReference":{"projectId":"proj","datasetId":"ds"}}]}`))
			return
		}
		if empty.Load() {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		_, _ = w.Write([]byte(`{"tables":[{"tableReference":{"projectId":"proj","datasetId":"ds","tableId":"old_tbl"},"type":"TABLE"}]}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	newStore := func(apiEnabled bool) *Store {
		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = dir
		opts.CacheTTLSeconds = 3600
		opts.BigQueryAPIEnabled = apiEnabled

		s, err := NewStore(opts,
			WithClock(clock.Now),
			WithRestClient(NewRestClient(
				WithBaseURL(srv.URL),
				WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
			)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })

		return s
	}

	s := newStore(true)

	ds, inc := s.DiscoverDatasets(t.Context(), "proj", 5*time.Second)
	require.False(t, inc)
	assert.Equal(t, []string{"ds"}, ds)

	tbls, inc := s.DiscoverTables(t.Context(), "proj", "ds", 5*time.Second)
	require.False(t, inc)
	require.Len(t, tbls, 1)
	assert.Equal(t, "old_tbl", tbls[0].Ref.Table)

	// Drop everything in BigQuery, refresh, and rediscover.
	empty.Store(true)
	clock.Advance(10 * time.Second)
	s.RefreshAll()

	ds, inc = s.DiscoverDatasets(t.Context(), "proj", 5*time.Second)
	require.False(t, inc)
	assert.Empty(t, ds)

	tbls, inc = s.DiscoverTables(t.Context(), "proj", "ds", 5*time.Second)
	require.False(t, inc)
	assert.Empty(t, tbls)

	// A second disk-only Store reading the same SQLite cache.db must not resurrect dropped lists.
	reader := newStore(false)
	ds2, _ := reader.DiscoverDatasets(t.Context(), "proj", 0)
	assert.Empty(t, ds2, "empty dataset fetch must delete SQLite dataset_list_cache row")

	tbls2, _ := reader.DiscoverTables(t.Context(), "proj", "ds", 0)
	assert.Empty(t, tbls2, "empty table fetch must delete SQLite table_list_cache row")
}

// --- CB19: Mixed backticked 2-segment path & case-insensitive loop variable ---

func TestNormalizePathPartsMixedBacktickedTwoSegment(t *testing.T) {
	t.Parallel()

	assert.Equal(t,
		TableRef{Project: "my-proj", Dataset: "my-ds", Table: "my_table"},
		TableRefFromPath([]string{"my-proj.my-ds", "my_table"}, "def_proj", "def_ds"),
	)
	assert.Equal(t,
		TableRef{Project: "example.com:my-proj", Dataset: "my-ds", Table: "my_table"},
		TableRefFromPath([]string{"example.com:my-proj.my-ds", "my_table"}, "def_proj", "def_ds"),
	)
	// Controls: 3-part domain-scoped project and plain 2-part dataset.table stay intact.
	assert.Equal(t,
		TableRef{Project: "example.com:my-proj", Dataset: "my-ds", Table: "my_table"},
		TableRefFromPath([]string{"example.com:my-proj", "my-ds", "my_table"}, "def_proj", "def_ds"),
	)
	assert.Equal(t,
		TableRef{Project: "def_proj", Dataset: "my_ds", Table: "my_table"},
		TableRefFromPath([]string{"my_ds", "my_table"}, "def_proj", "def_ds"),
	)
}

func TestIsUntypedLoopVariableErrorCaseInsensitive(t *testing.T) {
	t.Parallel()

	assert.True(t, IsUntypedLoopVariableError(errors.New("Unrecognized name: rec [at 2:10]"), []string{"REC"}))
	assert.True(t, IsUntypedLoopVariableError(errors.New("Unrecognized name: REC"), []string{"rec"}))
	assert.True(t, IsUntypedLoopVariableError(errors.New("Unrecognized name: Rec; Did you mean x?"), []string{"rEc"}))
	// Controls: identifier prefix must not match longer identifier; non-matching error returns false.
	assert.False(t, IsUntypedLoopVariableError(errors.New("Unrecognized name: record [at 2:10]"), []string{"REC"}))
	assert.False(t, IsUntypedLoopVariableError(errors.New("Table not found: rec"), []string{"rec"}))
}

// --- QB5 / QA4: dryRunOrder orphan fix, memory/negative bounds, periodic pruning, disk cache caps ---

func TestDryRunOrderNoOrphanLeakOnErrorAndPrune(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false

	s, err := NewStore(opts, WithClock(clock.Now))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	s.mu.Lock()
	for i := range maxDryRunCacheEntries {
		s.putDryRunLocked(dryRunDigest("p", "d", fmt.Sprintf("k%d", i)), &DryRunResult{TotalBytesProcessed: int64(i)}, clock.Now())
	}
	assert.Len(t, s.dryRuns, maxDryRunCacheEntries)
	assert.Len(t, s.dryRunOrder, maxDryRunCacheEntries)

	// Delete half (as happens on dry-run failure) and re-insert them: no orphans or duplicates.
	for i := range maxDryRunCacheEntries / 2 {
		s.deleteDryRunLocked(dryRunDigest("p", "d", fmt.Sprintf("k%d", i)))
	}
	assert.Len(t, s.dryRuns, maxDryRunCacheEntries/2)
	assert.Len(t, s.dryRunOrder, maxDryRunCacheEntries/2)

	for i := range maxDryRunCacheEntries / 2 {
		s.putDryRunLocked(dryRunDigest("p", "d", fmt.Sprintf("k%d", i)), &DryRunResult{TotalBytesProcessed: int64(i + 1000)}, clock.Now())
	}
	assert.Len(t, s.dryRuns, maxDryRunCacheEntries)
	assert.Len(t, s.dryRunOrder, maxDryRunCacheEntries)

	// One past cap evicts oldest live entry (k128) and keeps order synchronized.
	overflowKey := dryRunDigest("p", "d", "overflow")
	s.putDryRunLocked(overflowKey, &DryRunResult{TotalBytesProcessed: 999}, clock.Now())
	assert.Len(t, s.dryRuns, maxDryRunCacheEntries)
	assert.Len(t, s.dryRunOrder, maxDryRunCacheEntries)
	assert.NotContains(t, s.dryRuns, dryRunDigest("p", "d", fmt.Sprintf("k%d", maxDryRunCacheEntries/2)))
	assert.Contains(t, s.dryRuns, overflowKey)
	s.mu.Unlock()

	// Advancing past TTL and calling PruneExpired clears both maps and dryRunOrder.
	clock.Advance(dryRunCacheTTL + time.Second)
	s.PruneExpired()

	s.mu.RLock()
	assert.Empty(t, s.dryRuns)
	assert.Empty(t, s.dryRunOrder)
	s.mu.RUnlock()
}

func TestStoreMemoryAndNegativeCacheBounds(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.CacheTTLSeconds = 60

	s, err := NewStore(opts, WithClock(clock.Now))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	// Bound s.mem with a small test cap while verifying static entries are never evicted.
	const testMemCap = 16
	s.mu.Lock()
	s.maxMemTables = testMemCap
	s.mu.Unlock()

	staticMeta := &TableMeta{Ref: TableRef{Project: "p", Dataset: "d", Table: "static_tbl"}, Type: TableTypeTable}
	s.PutTable(staticMeta)

	s.mu.Lock()
	// Control: filling exactly testMemCap dynamic tables retains all of them + static table.
	for i := range testMemCap {
		m := &TableMeta{Ref: TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("dyn_%d", i)}, Type: TableTypeTable}
		s.putLocked(m, clock.Now(), false)
	}
	assert.Equal(t, testMemCap, s.memDynamic)
	assert.Len(t, s.mem, testMemCap+1)

	// Over bound: one more dynamic table evicts dyn_0, keeps static_tbl.
	s.putLocked(&TableMeta{Ref: TableRef{Project: "p", Dataset: "d", Table: "dyn_over"}, Type: TableTypeTable}, clock.Now(), false)
	assert.Equal(t, testMemCap, s.memDynamic)
	assert.NotContains(t, s.mem, "p.d.dyn_0")
	assert.Contains(t, s.mem, "p.d.dyn_over")
	assert.Contains(t, s.mem, "p.d.static_tbl", "static table must never be evicted")

	// Negative/backoff maps cap at maxNegCacheEntries.
	for i := range maxNegCacheEntries + 5 {
		k := fmt.Sprintf("k_%05d", i)
		recordNegBackoff(s.negCache, k, clock.Now())
		recordNegBackoff(s.models.neg, k, clock.Now())
		recordNegBackoff(s.viewProbeNeg, k, clock.Now())
		s.recordDryRunNegativeLocked(dryRunDigest("p", "d", k), clock.Now(), errors.New("fail"))
	}
	assert.Len(t, s.negCache, maxNegCacheEntries)
	assert.Len(t, s.models.neg, maxNegCacheEntries)
	assert.Len(t, s.viewProbeNeg, maxNegCacheEntries)
	assert.Len(t, s.dryRunNeg, maxNegCacheEntries)

	// List caches cap at maxListCacheEntries.
	for i := range maxListCacheEntries + 5 {
		k := fmt.Sprintf("proj_%05d", i)
		s.putDatasetListLocked(k, []string{"ds"}, nil, clock.Now(), false)
		s.putTableListLocked(k+".ds", []TableSummary{{Ref: TableRef{Project: k, Dataset: "ds", Table: "t"}}}, clock.Now(), false)
	}
	assert.Len(t, s.datasetLists, maxListCacheEntries)
	assert.Len(t, s.tableLists, maxListCacheEntries)
	s.mu.Unlock()

	// liveRecheckAt caps at maxNegCacheEntries.
	for i := range maxNegCacheEntries + 5 {
		assert.True(t, s.allowLiveListRecheck(fmt.Sprintf("recheck_%05d", i)))
	}
	s.mu.RLock()
	assert.Len(t, s.liveRecheckAt, maxNegCacheEntries)
	s.mu.RUnlock()
}

func TestStorePeriodicPrunerRunsAndClosesCleanly(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.CacheTTLSeconds = 60

	s, err := NewStore(opts, WithClock(clock.Now), withPruneInterval(10*time.Millisecond))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	t0 := clock.Now()
	mRef := TableRef{Project: "p", Dataset: "d", Table: "m"}
	s.mu.Lock()
	s.putLocked(&TableMeta{Ref: TableRef{Project: "p", Dataset: "d", Table: "t"}, Type: TableTypeTable}, t0, false)
	s.models.putLocked(s, "p.d.m", mRef, &ModelMeta{Ref: mRef}, t0, false)
	recordNegBackoff(s.negCache, "p.d.neg", t0)
	recordNegBackoff(s.models.neg, "p.d.mneg", t0)
	s.putDryRunLocked(dryRunDigest("p", "d", "dr1"), &DryRunResult{TotalBytesProcessed: 42}, t0)
	s.recordDryRunNegativeLocked(dryRunDigest("p", "d", "drneg"), t0, errors.New("err"))
	s.mu.Unlock()

	clock.Advance(10 * time.Minute)

	require.Eventually(t, func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()

		return len(s.mem) == 0 &&
			len(s.models.entries) == 0 &&
			len(s.negCache) == 0 &&
			len(s.models.neg) == 0 &&
			len(s.dryRuns) == 0 &&
			len(s.dryRunOrder) == 0 &&
			len(s.dryRunNeg) == 0
	}, 5*time.Second, 10*time.Millisecond, "periodic pruner must evict all expired entries")

	require.NoError(t, s.Close())
}

func TestDiskCacheRowAndByteCaps(t *testing.T) {
	t.Parallel()

	t.Run("row cap under and over bound", func(t *testing.T) {
		t.Parallel()

		clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
		opts := bqconfig.DefaultLSPOptions()
		opts.CacheTTLSeconds = 3600

		dc := newDiskCache(t.TempDir(), buildCacheTTLPolicy(opts), nil, clock.Now)
		dc.maxTables = 5
		dc.pruneWriteInterval = 1
		t.Cleanup(func() { _ = dc.Close() })

		// Control: 5 tables fit exactly under the row cap.
		for i := range 5 {
			clock.Advance(time.Second)
			dc.putTable(&TableMeta{
				Ref:    TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("t%d", i)},
				Type:   TableTypeTable,
				Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
			}, clock.Now())
		}
		for i := range 5 {
			_, _, ok := dc.getTable(TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("t%d", i)}, clock.Now())
			assert.True(t, ok, "t%d should fit at exact cap", i)
		}

		// Over bound: 6th table evicts oldest (t0) and keeps t1..t5.
		clock.Advance(time.Second)
		dc.putTable(&TableMeta{
			Ref:    TableRef{Project: "p", Dataset: "d", Table: "t5"},
			Type:   TableTypeTable,
			Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
		}, clock.Now())

		_, _, ok := dc.getTable(TableRef{Project: "p", Dataset: "d", Table: "t0"}, clock.Now())
		assert.False(t, ok, "oldest table t0 must be evicted when row cap is exceeded")
		for i := 1; i <= 5; i++ {
			_, _, ok := dc.getTable(TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("t%d", i)}, clock.Now())
			assert.True(t, ok, "newer table t%d must remain", i)
		}
	})

	t.Run("byte cap evicts oldest rows when used bytes exceed limit", func(t *testing.T) {
		t.Parallel()

		clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
		opts := bqconfig.DefaultLSPOptions()
		opts.CacheTTLSeconds = 3600

		dc := newDiskCache(t.TempDir(), buildCacheTTLPolicy(opts), nil, clock.Now)
		dc.maxBytes = 288 * 1024 // schemas v8 and v9 add eight empty tables and indexes (32 KiB) to the baseline
		dc.pruneWriteInterval = 1
		t.Cleanup(func() { _ = dc.Close() })

		// Build per-table schemas so gzipped rows span multiple SQLite pages
		// above the v6 empty-schema baseline.
		const totalTables = 90
		for i := range totalTables {
			clock.Advance(time.Second)
			cols := make([]ColumnMeta, 120)
			for j := range cols {
				cols[j] = ColumnMeta{
					Name:        fmt.Sprintf("col_%d_%d", i, j),
					Type:        "STRING",
					Description: fmt.Sprintf("desc_%d_%d_%s", i, j, strconv.FormatInt(int64(i*997+j*131+j*j), 36)),
				}
			}
			dc.putTable(&TableMeta{
				Ref:    TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("big_%d", i)},
				Type:   TableTypeTable,
				Schema: cols,
			}, clock.Now())
		}

		// Oldest entry must have been evicted to stay within byte cap, while newest remains.
		_, _, oldestOK := dc.getTable(TableRef{Project: "p", Dataset: "d", Table: "big_0"}, clock.Now())
		assert.False(t, oldestOK, "oldest big table should be evicted under byte cap")

		_, _, newestOK := dc.getTable(TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("big_%d", totalTables-1)}, clock.Now())
		assert.True(t, newestOK, "newest big table should remain cached")

		db, release, err := dc.acquireDB(false)
		require.NoError(t, err)
		used, usedErr := queryDiskCacheUsedBytes(t.Context(), db)
		release()
		require.NoError(t, usedErr)
		assert.LessOrEqual(t, used, dc.maxBytes, "SQLite used bytes must stay within maxBytes cap")
	})
}

// --- QB6 / QB12: Bounded local config reads, list page truncation warnings, response size limit ---

func TestLocalGCPConfigReadsAreBounded(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("CLOUDSDK_CONFIG", cfgDir)
	t.Setenv("CLOUDSDK_ACTIVE_CONFIG_NAME", "")

	// Control: normal-sized gcloud config and ADC files are read.
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "active_config"), []byte("default\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(cfgDir, "configurations"), 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(cfgDir, "configurations", "config_default"),
		[]byte("[core]\nproject = normal-proj\n"),
		0o600,
	))
	assert.Equal(t, "normal-proj", readGcloudConfigProject())

	adcPath := filepath.Join(cfgDir, "adc.json")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adcPath)
	require.NoError(t, os.WriteFile(adcPath, []byte(`{"quota_project_id":"adc-proj"}`), 0o600))
	assert.Equal(t, "adc-proj", readADCProject())

	// Over bound: files exceeding maxLocalConfigBytes are rejected cleanly.
	oversized := bytes.Repeat([]byte(" "), maxLocalConfigBytes+1)
	require.NoError(t, os.WriteFile(
		filepath.Join(cfgDir, "configurations", "config_default"),
		append([]byte("[core]\nproject = big-proj\n"), oversized...),
		0o600,
	))
	assert.Empty(t, readGcloudConfigProject(), "oversized gcloud config must be rejected")

	require.NoError(t, os.WriteFile(
		adcPath,
		append(oversized, []byte(`{"quota_project_id":"big-adc"}`)...),
		0o600,
	))
	assert.Empty(t, readADCProject(), "oversized ADC file must be rejected")
}

func TestRestClientListPageTruncationWarns(t *testing.T) {
	t.Parallel()

	var totalPages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := 1
		if tok := r.URL.Query().Get("pageToken"); tok != "" {
			page, _ = strconv.Atoi(tok)
		}

		next := ""
		if int32(page) < totalPages.Load() {
			next = strconv.Itoa(page + 1)
		}

		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/datasets") {
			_, _ = fmt.Fprintf(w, `{"datasets":[{"datasetReference":{"projectId":"p","datasetId":"ds_%d"}}],"nextPageToken":%q}`, page, next)
			return
		}
		_, _ = fmt.Fprintf(w, `{"tables":[{"tableReference":{"projectId":"p","datasetId":"ds","tableId":"t_%d"}}],"nextPageToken":%q}`, page, next)
	}))
	defer srv.Close()

	var logs safeLogBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))

	c := NewRestClient(
		WithBaseURL(srv.URL),
		WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
		withRestLogger(logger),
	)
	c.maxListPages = 3

	// Control: exactly maxListPages pages (no nextPageToken on last page) -> no warning.
	totalPages.Store(3)
	ds, err := c.ListDatasets(t.Context(), "p")
	require.NoError(t, err)
	assert.Len(t, ds, 3)
	tbls, err := c.ListTables(t.Context(), "p", "ds")
	require.NoError(t, err)
	assert.Len(t, tbls, 3)
	assert.Empty(t, logs.String(), "listing within maxListPages must not warn")

	// Over bound: more than maxListPages pages -> warning logged for both datasets and tables.
	totalPages.Store(4)
	ds, err = c.ListDatasets(t.Context(), "p")
	require.NoError(t, err)
	assert.Len(t, ds, 3)
	assert.Contains(t, logs.String(), "bigquery datasets.list truncated at page limit")
	assert.Contains(t, logs.String(), "max_pages=3")

	tbls, err = c.ListTables(t.Context(), "p", "ds")
	require.NoError(t, err)
	assert.Len(t, tbls, 3)
	assert.Contains(t, logs.String(), "bigquery tables.list truncated at page limit")
}

func TestRestClientResponseSizeLimit(t *testing.T) {
	t.Parallel()

	const limit = 256

	// Construct valid JSON responses at exact limit and limit+1 bytes.
	padTo := func(prefix, suffix string, target int) []byte {
		padLen := target - len(prefix) - len(suffix)
		require.GreaterOrEqual(t, padLen, 0)

		return []byte(prefix + strings.Repeat(" ", padLen) + suffix)
	}

	tableExact := padTo(`{"type":"TABLE","schema":{"fields":[{"name":"id","type":"INT64"}]}}`, "", limit)
	tableOver := padTo(`{"type":"TABLE","schema":{"fields":[{"name":"id","type":"INT64"}]}}`, "", limit+1)
	dryRunExact := padTo(`{"statistics":{"totalBytesProcessed":"1024"}}`, "", limit)
	dryRunOver := padTo(`{"statistics":{"totalBytesProcessed":"1024"}}`, "", limit+1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/tables/exact"):
			_, _ = w.Write(tableExact)
		case strings.HasSuffix(r.URL.Path, "/tables/over"):
			_, _ = w.Write(tableOver)
		case strings.Contains(r.URL.Path, "/projects/exact/jobs"):
			_, _ = w.Write(dryRunExact)
		case strings.Contains(r.URL.Path, "/projects/over/jobs"):
			_, _ = w.Write(dryRunOver)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewRestClient(
		WithBaseURL(srv.URL),
		WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
	)
	c.maxResponseSize = limit

	// Controls: exact limit succeeds for GET and POST.
	meta, err := c.FetchTable(t.Context(), TableRef{Project: "p", Dataset: "d", Table: "exact"})
	require.NoError(t, err)
	require.NotNil(t, meta)

	dr, err := c.DryRunQuery(t.Context(), "exact", "", "SELECT 1")
	require.NoError(t, err)
	assert.Equal(t, int64(1024), dr.TotalBytesProcessed)

	// Over bound: limit+1 returns explicit error naming the byte limit (not JSON decode error).
	_, err = c.FetchTable(t.Context(), TableRef{Project: "p", Dataset: "d", Table: "over"})
	require.ErrorIs(t, err, ErrAPIError)
	assert.Contains(t, err.Error(), "256")
	assert.Contains(t, err.Error(), "exceeds limit")

	_, err = c.DryRunQuery(t.Context(), "over", "", "SELECT 1")
	require.ErrorIs(t, err, ErrAPIError)
	assert.Contains(t, err.Error(), "256")
	assert.Contains(t, err.Error(), "exceeds limit")
}
