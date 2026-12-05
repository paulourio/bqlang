package catalog

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestUsageKeystrokeCoalescingAndStaticExclusion(t *testing.T) {
	t.Parallel()

	var clockMu sync.Mutex
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	getClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()

		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 86400
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts, WithClock(getClock))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// 1. Static PutTable (schema_dirs) entries must NEVER record usage hits (M2).
	staticRef := TableRef{Project: "p-static", Dataset: "fixture_ds", Table: "users"}
	store.PutTable(&TableMeta{Ref: staticRef, Type: TableTypeTable})
	for range 100 {
		_, ok := store.GetTable(staticRef)
		require.True(t, ok)
	}
	_, _ = store.DiscoverTables(context.Background(), "p-static", "fixture_ds", 0)
	store.usage.flush()

	snap := store.disk.cachedScheduleSnapshot(getClock())
	_, hasStaticUsage := snap.usage[datasetUsageKey{projectLower: "p-static", datasetLower: "fixture_ds"}]
	assert.False(t, hasStaticUsage, "static PutTable / schema_dirs entries must never pollute dataset_usage")

	// 2. Non-static table in cache.db: 100 rapid GetTable calls within 10m coalesce to 1 hit.
	liveRef := TableRef{Project: "p-live", Dataset: "analytics", Table: "orders"}
	store.writeDiskCache(&TableMeta{Ref: liveRef, Type: TableTypeTable}, getClock())
	for range 100 {
		_, ok := store.GetTable(liveRef)
		require.True(t, ok)
	}
	// DiscoverTables within the same 10m window also coalesces.
	_, _ = store.DiscoverTables(context.Background(), "p-live", "analytics", 0)
	store.usage.flush()

	snap = store.disk.cachedScheduleSnapshot(getClock())
	row, ok := snap.usage[datasetUsageKey{projectLower: "p-live", datasetLower: "analytics"}]
	require.True(t, ok)
	assert.Equal(t, 1, row.hitCount, "100 GetTable + DiscoverTables calls within 10m must coalesce to 1 hit")
	assert.InDelta(t, 1.0, row.hitScore, 1e-6)

	// 3. Advancing past the 10-minute window allows one more coalesced hit.
	advance(usageCoalesceWindow + time.Second)
	for range 50 {
		_, ok := store.GetTable(liveRef)
		require.True(t, ok)
	}
	store.usage.flush()

	snap = store.disk.cachedScheduleSnapshot(getClock())
	row = snap.usage[datasetUsageKey{projectLower: "p-live", datasetLower: "analytics"}]
	assert.Equal(t, 2, row.hitCount)

	// 4. Explicit PutTableList and RecordDatasetHit bypass the 10-minute coalesce window.
	store.PutTableList("p-live", "analytics", []TableSummary{{Ref: liveRef, Type: TableTypeTable}})
	store.RecordDatasetHit("p-live", "analytics")
	// Temp (_-prefixed) dataset must be ignored.
	store.RecordDatasetHit("p-live", "_temp_ds")
	store.usage.flush()

	snap = store.disk.cachedScheduleSnapshot(getClock())
	row = snap.usage[datasetUsageKey{projectLower: "p-live", datasetLower: "analytics"}]
	assert.Equal(t, 4, row.hitCount, "PutTableList + RecordDatasetHit must record immediately without coalescing")
	_, hasTemp := snap.usage[datasetUsageKey{projectLower: "p-live", datasetLower: "_temp_ds"}]
	assert.False(t, hasTemp, "temporary _-prefixed datasets must never record usage")
}

func TestUsageBoundsControlAndOverBound(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 86400

	store, err := NewStore(opts, WithClock(func() time.Time { return t0 }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// 1. maxPendingUsageFlushes (2048) control-at-bound vs over-bound.
	u := newUsageTracker(store)
	store.usageMu.Lock()
	for i := range maxPendingUsageFlushes {
		key := datasetUsageKey{projectLower: "p", datasetLower: fmt.Sprintf("ds_%05d", i)}
		u.bufferPendingLocked(key, t0.Add(time.Duration(i)*time.Millisecond).UnixNano())
	}
	assert.Len(t, u.pending, maxPendingUsageFlushes)
	_, hasFirst := u.pending[datasetUsageKey{projectLower: "p", datasetLower: "ds_00000"}]
	assert.True(t, hasFirst, "control at bound keeps all maxPendingUsageFlushes entries")

	// Over-bound: insert 5 more entries with newer timestamps -> cap holds, oldest 5 evicted.
	for i := range 5 {
		key := datasetUsageKey{projectLower: "p", datasetLower: fmt.Sprintf("ds_over_%d", i)}
		u.bufferPendingLocked(key, t0.Add(time.Hour+time.Duration(i)*time.Millisecond).UnixNano())
	}
	assert.Len(t, u.pending, maxPendingUsageFlushes)
	_, hasFirstAfter := u.pending[datasetUsageKey{projectLower: "p", datasetLower: "ds_00000"}]
	assert.False(t, hasFirstAfter, "oldest pending hit must be evicted when over maxPendingUsageFlushes")
	_, hasNewest := u.pending[datasetUsageKey{projectLower: "p", datasetLower: "ds_over_4"}]
	assert.True(t, hasNewest)
	store.usageMu.Unlock()

	// 2. maxUsageCoalesceEntries (4096) control-at-bound vs over-bound.
	store.usageMu.Lock()
	for i := range maxUsageCoalesceEntries {
		key := datasetUsageKey{projectLower: "p", datasetLower: fmt.Sprintf("c_%05d", i)}
		require.True(t, u.allowCoalescedLocked(key, t0.Add(time.Duration(i)*time.Microsecond)))
	}
	assert.Len(t, u.coalesceAt, maxUsageCoalesceEntries)
	// Same key inside window is rejected.
	assert.False(t, u.allowCoalescedLocked(datasetUsageKey{projectLower: "p", datasetLower: "c_00001"}, t0.Add(time.Minute)))
	// Over-bound key evicts earliest entry and preserves bound.
	assert.True(t, u.allowCoalescedLocked(datasetUsageKey{projectLower: "p", datasetLower: "c_over"}, t0.Add(time.Minute)))
	assert.Len(t, u.coalesceAt, maxUsageCoalesceEntries)
	_, oldestCoalescePresent := u.coalesceAt[datasetUsageKey{projectLower: "p", datasetLower: "c_00000"}]
	assert.False(t, oldestCoalescePresent, "oldest coalesce entry must be evicted when over maxUsageCoalesceEntries")
	store.usageMu.Unlock()
}

func TestUsageAtomicSQLiteDecayAcrossConcurrentStores(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	var clockMu sync.Mutex
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	getClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()

		return now
	}

	makeStore := func() *Store {
		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = cacheDir
		opts.CacheTTLSeconds = 86400
		s, err := NewStore(opts, WithClock(getClock))
		require.NoError(t, err)

		return s
	}

	storeA := makeStore()
	storeB := makeStore()

	// Concurrent hits from two independent Store instances sharing cache.db.
	var wg sync.WaitGroup
	wg.Go(func() {
		storeA.RecordDatasetHit("corp-prod", "sales")
		storeA.RecordDatasetHit("corp-prod", "sales")
		storeA.usage.flush()
	})
	wg.Go(func() {
		storeB.RecordDatasetHit("corp-prod", "sales")
		storeB.RecordDatasetHit("corp-prod", "sales")
		storeB.usage.flush()
	})
	wg.Wait()

	storeA.disk.markScheduleDirty()
	snap := storeA.disk.cachedScheduleSnapshot(getClock())
	key := datasetUsageKey{projectLower: "corp-prod", datasetLower: "sales"}
	row := snap.usage[key]
	assert.Equal(t, 4, row.hitCount, "atomic SQLite UPSERT must preserve all concurrent hits without lost updates")
	assert.InDelta(t, 4.0, row.hitScore, 1e-6)

	// Advance by exactly 1 half-life (7 days): 4.0 decays to 2.0, plus 1.0 new hit -> 3.0.
	clockMu.Lock()
	now = now.Add(usageHalfLife)
	clockMu.Unlock()

	storeA.RecordDatasetHit("corp-prod", "sales")
	// Verify Store.Close flushes pending hits synchronously before closing SQLite.
	require.NoError(t, storeA.Close())

	storeB.disk.markScheduleDirty()
	snap = storeB.disk.cachedScheduleSnapshot(getClock())
	row = snap.usage[key]
	assert.Equal(t, 5, row.hitCount)
	assert.InDelta(t, 3.0, row.hitScore, 1e-6, "SQLite POWER(0.5, elapsed/halfLife) must halve prior score after 7d")

	// 7 more days later without writes: read-time decay evaluates 3.0 -> 1.5.
	future := getClock().Add(usageHalfLife)
	projScores := storeB.projectUsageScoresAt(future)
	assert.InDelta(t, 1.5, projScores["corp-prod"], 1e-6)
	dsScores := storeB.datasetUsageScoresAt(future)
	assert.InDelta(t, 1.5, dsScores["corp-prod.sales"], 1e-6)

	require.NoError(t, storeB.Close())
}

func TestTimestampUnitParityMsUsNs(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 6, 1, 10, 30, 0, 0, time.UTC)
	now := ts.Add(2 * time.Hour)
	ms := ts.UnixMilli()
	us := ts.UnixMicro()
	expectedNS := ts.UnixNano()

	// Source 1: tables.get TableMeta (ms FlexInt64) -> writeDiskCache -> index_meta.newest_table_ns.
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 86400

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.writeDiskCache(&TableMeta{
		Ref:              TableRef{Project: "p-unit", Dataset: "ds_get", Table: "t1"},
		Type:             TableTypeTable,
		CreationTime:     FlexInt64(ms),
		LastModifiedTime: FlexInt64(ms),
	}, now)

	metaGet, ok := store.disk.getIndexMeta("dataset", "", "p-unit", "ds_get")
	require.True(t, ok)
	assert.Equal(t, expectedNS, metaGet.NewestTableNS, "tables.get ms timestamp must persist as canonical UnixNano (C4)")

	// Source 2: tables.list JSON creationTime (ms) -> RestClient.listTablesPage -> persistDatasetTablesPage.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"tables":[{"tableReference":{"projectId":"p-unit","datasetId":"ds_list","tableId":"t1"},"type":"TABLE","creationTime":"%d"}]}`, ms)
	}))
	t.Cleanup(srv.Close)

	rest := NewRestClient(
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
	)
	page, err := rest.listTablesPage(context.Background(), "p-unit", "ds_list")
	require.NoError(t, err)
	require.Len(t, page.Tables, 1)

	store.indexer.persistDatasetTablesPage(store.currentIndexConfig(), "p-unit", "ds_list", page, indexMetaRow{}, false, now, true, "")
	metaList, ok := store.disk.getIndexMeta("dataset", "", "p-unit", "ds_list")
	require.True(t, ok)
	assert.Equal(t, expectedNS, metaList.NewestTableNS, "tables.list ms timestamp must match canonical UnixNano (C4)")

	// Source 3: INFORMATION_SCHEMA.TABLES UNIX_MICROS(creation_time) (µs).
	assert.Equal(t, expectedNS, unixMicrosToNS(us), "INFORMATION_SCHEMA UNIX_MICROS must match canonical UnixNano (C4)")
	assert.True(t, unixMicrosToTableTime(us).Equal(ts))

	// All three sources agree identically and are recognized as Dynamic (2h <= 24h -> 1x TTL, NOT >30d static).
	assert.Equal(t, metaGet.NewestTableNS, metaList.NewestTableNS)
	assert.Equal(t, metaList.NewestTableNS, unixMicrosToNS(us))

	cfg := DefaultIndexConfig()
	assert.Equal(t, time.Hour, applyVolatilityMultiplier(time.Hour, cfg, metaList.NewestTableNS, 4, now))
}

func TestAdaptiveVolatilitySchedulingHeatAndProjectFloor(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 86400 // 24h global default must NOT floor Hot 1h datasets
	opts.ProjectCacheTTLSeconds = map[string]int{
		"corp-slow": 14 * 86400, // 14d explicit project override MUST act as a floor
	}

	cfg := DefaultIndexConfig()
	cfg.PriorityDatasets = []DatasetRef{{Project: "p-prio", Dataset: "starred"}}

	store, err := NewStore(
		opts,
		WithClock(func() time.Time { return now }),
		WithIndexConfig(cfg),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// 1. Hot dynamic team dataset (score >= 3 within 24h, newest_table_ns 2h ago):
	// stays 1h even when unchanged_streak > 0 and CacheTTLSeconds == 24h.
	for range 3 {
		store.RecordDatasetHit("team-dyn", "events")
	}
	store.usage.flush()
	recentNS := now.Add(-2 * time.Hour).UnixNano()
	store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:       "dataset",
		ProjectLower:    "team-dyn",
		DatasetLower:    "events",
		NewestTableNS:   recentNS,
		UnchangedStreak: 5,
		Status:          "ok",
		FetchedAt:       now.UnixNano(),
		ExpiresAt:       now.Add(time.Hour).UnixNano(),
	}, now)

	assert.Equal(t, time.Hour, store.effectiveDatasetTTL("team-dyn", "events", now), "Hot dynamic dataset must stay at 1h (not floored by default 24h CacheTTLSeconds)")

	// Parent datasets.list(team-dyn) rolls up max(hit_score) and max(newest_table_ns) -> stays 1h!
	projTTL, rolledNS := store.effectiveProjectTTLWithMeta(cfg, "team-dyn", 5, now)
	assert.Equal(t, time.Hour, projTTL, "parent datasets.list for dynamic team project must roll up Hot + Dynamic -> 1h")
	assert.Equal(t, recentNS, rolledNS)

	// 2. Priority dataset (0 hits) -> Hot 1h base TTL.
	assert.Equal(t, time.Hour, store.effectiveDatasetTTL("p-prio", "starred", now))

	// 3. Distribution project of authorized views (Hot usage, newest_table_ns 60d ago > 30d):
	// jumps immediately 4x on streak=1, 8x on streak=2, and caps at StaticRefreshTTL (7d).
	for range 4 {
		store.RecordDatasetHit("dist-views", "public_views")
	}
	store.usage.flush()
	oldNS := now.Add(-60 * 24 * time.Hour).UnixNano()
	store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:       "dataset",
		ProjectLower:    "dist-views",
		DatasetLower:    "public_views",
		NewestTableNS:   oldNS,
		UnchangedStreak: 1,
		Status:          "ok",
		FetchedAt:       now.UnixNano(),
		ExpiresAt:       now.Add(4 * time.Hour).UnixNano(),
	}, now)

	assert.Equal(t, 4*time.Hour, store.effectiveDatasetTTLWithMeta(cfg, "dist-views", "public_views", oldNS, 1, now), "distribution dataset (>30d old) must jump immediately 4x on streak 1")
	assert.Equal(t, 8*time.Hour, store.effectiveDatasetTTLWithMeta(cfg, "dist-views", "public_views", oldNS, 2, now))
	assert.Equal(t, 7*24*time.Hour, store.effectiveDatasetTTLWithMeta(cfg, "dist-views", "public_views", oldNS, 10, now), "backoff must cap at StaticRefreshTTL (7d)")

	// Parent datasets.list(dist-views) rolls up oldNS -> backs off immediately 4x on streak 1.
	distProjTTL, distRolledNS := store.effectiveProjectTTLWithMeta(cfg, "dist-views", 1, now)
	assert.Equal(t, 4*time.Hour, distProjTTL, "parent datasets.list for distribution project must roll up >30d newest_table_ns and apply 4x backoff")
	assert.Equal(t, oldNS, distRolledNS)

	// 4. Warm quiet dataset (score=1.0, newest_table_ns 10d ago -> 24h base):
	// streak 1 -> 48h, streak 2 -> 96h, streak 3 -> capped at 7d.
	store.RecordDatasetHit("p-warm", "ds_warm")
	store.usage.flush()
	midAgeNS := now.Add(-10 * 24 * time.Hour).UnixNano()
	assert.Equal(t, 24*time.Hour, store.effectiveDatasetTTLWithMeta(cfg, "p-warm", "ds_warm", midAgeNS, 0, now))
	assert.Equal(t, 48*time.Hour, store.effectiveDatasetTTLWithMeta(cfg, "p-warm", "ds_warm", midAgeNS, 1, now))
	assert.Equal(t, 96*time.Hour, store.effectiveDatasetTTLWithMeta(cfg, "p-warm", "ds_warm", midAgeNS, 2, now))
	assert.Equal(t, 7*24*time.Hour, store.effectiveDatasetTTLWithMeta(cfg, "p-warm", "ds_warm", midAgeNS, 3, now))

	// 5. Cold dataset (0 hits) -> ColdRefreshTTL (7d).
	assert.Equal(t, 7*24*time.Hour, store.effectiveDatasetTTL("p-cold", "ds_cold", now))

	// 6. Explicit ProjectCacheTTLSeconds override acts as a floor on both dataset & parent project.
	for range 4 {
		store.RecordDatasetHit("corp-slow", "hot_ds")
	}
	store.usage.flush()
	assert.Equal(t, 14*24*time.Hour, store.effectiveDatasetTTLWithMeta(cfg, "corp-slow", "hot_ds", recentNS, 0, now), "ProjectCacheTTLSeconds override must floor effective dataset TTL")
	slowProjTTL, _ := store.effectiveProjectTTLWithMeta(cfg, "corp-slow", 0, now)
	assert.Equal(t, 14*24*time.Hour, slowProjTTL, "ProjectCacheTTLSeconds override must floor effective project TTL")
}

func TestSearchCachedUnifiedStalePredicate(t *testing.T) {
	t.Parallel()

	var clockMu sync.Mutex
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	getClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()

		return now
	}

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600
	opts.BigQueryAPIEnabled = true

	store, err := NewStore(opts, WithClock(getClock))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Seed a Hot dynamic dataset (4 hits -> score stays >= 3.0 after 2h decay -> 1h TTL)
	// and a Cold dataset (disk-only -> 7d TTL).
	for range 4 {
		store.RecordDatasetHit("p-stale", "hot_ds")
	}
	store.usage.flush()
	store.disk.putTableList("p-stale", "hot_ds", []TableSummary{
		{Ref: TableRef{Project: "p-stale", Dataset: "hot_ds", Table: "hot_orders"}, Type: TableTypeTable},
	}, now)
	store.disk.putTableList("p-stale", "cold_ds", []TableSummary{
		{Ref: TableRef{Project: "p-stale", Dataset: "cold_ds", Table: "cold_archive"}, Type: TableTypeTable},
	}, now)

	// 2 hours later: hot_orders (> 1h) is Stale, cold_archive (< 7d) is fresh!
	clockMu.Lock()
	now = now.Add(2 * time.Hour)
	clockMu.Unlock()

	hotRes := store.SearchCached(SearchRequest{Query: "hot_orders"})
	require.Len(t, hotRes.Hits, 1)
	assert.True(t, hotRes.Hits[0].Stale, "Hot dataset hit past 1h effective TTL must be marked Stale")

	coldRes := store.SearchCached(SearchRequest{Query: "cold_archive"})
	require.Len(t, coldRes.Hits, 1)
	assert.False(t, coldRes.Hits[0].Stale, "Cold dataset hit within 7d effective TTL must not be marked Stale at 2h")

	// 8 days later: cold_archive (> 7d, < 30d SWR) is still served and marked Stale.
	clockMu.Lock()
	now = now.Add(8 * 24 * time.Hour)
	clockMu.Unlock()

	coldStale := store.SearchCached(SearchRequest{Query: "cold_archive"})
	require.Len(t, coldStale.Hits, 1)
	assert.True(t, coldStale.Hits[0].Stale, "Cold dataset hit past 7d effective TTL must be marked Stale while still served via SWR")

	// RefreshAll marks even brand-new pre-refresh entries Stale via s.isStaleFetch(fetchedAt).
	store.disk.putTableList("p-stale", "fresh_ds", []TableSummary{
		{Ref: TableRef{Project: "p-stale", Dataset: "fresh_ds", Table: "fresh_tbl"}, Type: TableTypeTable},
	}, getClock())
	clockMu.Lock()
	now = now.Add(time.Second)
	clockMu.Unlock()
	store.RefreshAll()
	afterRefresh := store.SearchCached(SearchRequest{Query: "fresh_tbl"})
	require.Len(t, afterRefresh.Hits, 1)
	assert.True(t, afterRefresh.Hits[0].Stale, "RefreshAll must mark pre-refresh hits Stale")
}

func TestUsageStaticExclusionAndTypoProbesWithAPIEnabled(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/projects/p-real/datasets/real_ds/tables/real_tbl" {
			_, _ = w.Write([]byte(`{"tableReference":{"projectId":"p-real","datasetId":"real_ds","tableId":"real_tbl"},"type":"TABLE"}`))

			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"not found"}}`))
	}))
	t.Cleanup(srv.Close)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 86400
	opts.BigQueryAPIEnabled = true

	store, err := NewStore(
		opts,
		WithClock(func() time.Time { return now }),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// 1. Static PutTable (schema_dirs) with BigQueryAPIEnabled == true must record 0 hits.
	staticRef := TableRef{Project: "p-static", Dataset: "fixture_ds", Table: "users"}
	store.PutTable(&TableMeta{Ref: staticRef, Type: TableTypeTable})
	for range 20 {
		_, ok := store.GetTable(staticRef)
		require.True(t, ok)
	}
	_, _ = store.DiscoverTables(context.Background(), "p-static", "fixture_ds", 0)

	// 2. 404 typo probes via GetTable and DiscoverTables must record 0 hits.
	store.GetTable(TableRef{Project: "p-typo", Dataset: "typo_ds", Table: "missing_tbl"})
	_, _ = store.DiscoverTables(context.Background(), "p-typo", "typo_ds", 200*time.Millisecond)

	// 3. Verified 200 OK live fetch records 1 coalesced hit.
	store.GetTable(TableRef{Project: "p-real", Dataset: "real_ds", Table: "real_tbl"})
	waitForCondition(t, func() bool {
		_, ok := store.PeekTable(TableRef{Project: "p-real", Dataset: "real_ds", Table: "real_tbl"})
		store.mu.RLock()
		pending := len(store.pending)
		store.mu.RUnlock()

		return ok && pending == 0
	}, "live table fetch and typo 404 fetch must finish")
	store.usage.flush()

	snap := store.disk.cachedScheduleSnapshot(now)
	_, hasStatic := snap.usage[datasetUsageKey{projectLower: "p-static", datasetLower: "fixture_ds"}]
	assert.False(t, hasStatic, "static PutTable dataset must record zero usage even with BigQueryAPIEnabled=true")
	_, hasTypo := snap.usage[datasetUsageKey{projectLower: "p-typo", datasetLower: "typo_ds"}]
	assert.False(t, hasTypo, "404 typo dataset probes must never pollute dataset_usage")
	realRow, hasReal := snap.usage[datasetUsageKey{projectLower: "p-real", datasetLower: "real_ds"}]
	require.True(t, hasReal, "verified 200 OK live fetch must record dataset usage")
	assert.Equal(t, 1, realRow.hitCount)
}

func TestDiskCacheDatasetUsageCapControlVsOverBound(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 86400

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	const capRows = 8
	store.disk.maxDatasetUsage = capRows
	store.disk.pruneWriteInterval = 1

	// Control at bound: flush exactly capRows datasets -> all 8 remain.
	ctrlBatch := make([]pendingUsageHit, 0, capRows)
	for i := range capRows {
		ctrlBatch = append(ctrlBatch, pendingUsageHit{
			projectLower: "p-cap",
			datasetLower: fmt.Sprintf("ds_%02d", i),
			lastHitAt:    now.Add(time.Duration(i) * time.Minute).UnixNano(),
			deltaScore:   1.0,
			deltaCount:   1,
		})
	}
	store.disk.flushUsageHits(ctrlBatch)

	snapCtrl := store.disk.cachedScheduleSnapshot(now)
	assert.Len(t, snapCtrl.usage, capRows, "control at maxDatasetUsage keeps all rows")
	_, hasOldestCtrl := snapCtrl.usage[datasetUsageKey{projectLower: "p-cap", datasetLower: "ds_00"}]
	assert.True(t, hasOldestCtrl)

	// Over bound: flush 4 newer datasets -> cap evicts oldest 4 rows.
	overBatch := make([]pendingUsageHit, 0, 4)
	for i := range 4 {
		overBatch = append(overBatch, pendingUsageHit{
			projectLower: "p-cap",
			datasetLower: fmt.Sprintf("ds_new_%02d", i),
			lastHitAt:    now.Add(time.Hour + time.Duration(i)*time.Minute).UnixNano(),
			deltaScore:   2.0,
			deltaCount:   1,
		})
	}
	store.disk.flushUsageHits(overBatch)

	snapOver := store.disk.cachedScheduleSnapshot(now)
	assert.Len(t, snapOver.usage, capRows, "over-bound dataset_usage must be capped at maxDatasetUsage")
	_, hasOldestOver := snapOver.usage[datasetUsageKey{projectLower: "p-cap", datasetLower: "ds_00"}]
	assert.False(t, hasOldestOver, "oldest dataset_usage row must be evicted when over cap")
	_, hasNewestOver := snapOver.usage[datasetUsageKey{projectLower: "p-cap", datasetLower: "ds_new_03"}]
	assert.True(t, hasNewestOver)
}

func TestUsageCacheTTLZeroOptOutAndProjectStaleTTL(t *testing.T) {
	t.Parallel()

	// 1. CacheDir != "" with CacheTTLSeconds == 0: in-memory usage still works
	// and SearchCached hits are never marked Stale by TTL.
	var clockMu sync.Mutex
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	getClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()

		return now
	}

	zeroOpts := bqconfig.DefaultLSPOptions()
	zeroOpts.CacheDir = t.TempDir()
	zeroOpts.CacheTTLSeconds = 0

	zeroStore, err := NewStore(zeroOpts, WithClock(getClock))
	require.NoError(t, err)
	t.Cleanup(func() { _ = zeroStore.Close() })

	zeroStore.RecordDatasetHit("p-zero", "ds-zero")
	zeroStore.RecordDatasetHit("p-zero", "ds-zero")
	assert.InDelta(t, 2.0, zeroStore.datasetUsageScoresAt(getClock())["p-zero.ds-zero"], 1e-6, "CacheTTLSeconds<=0 with CacheDir!=empty must still serve in-memory usage")
	assert.InDelta(t, 2.0, zeroStore.projectUsageScoresAt(getClock())["p-zero"], 1e-6)

	zeroStore.PutTableList("p-zero", "ds-zero", []TableSummary{
		{Ref: TableRef{Project: "p-zero", Dataset: "ds-zero", Table: "orders"}, Type: TableTypeTable},
	})
	clockMu.Lock()
	now = now.Add(48 * time.Hour)
	clockMu.Unlock()
	zeroRes := zeroStore.SearchCached(SearchRequest{Query: "orders"})
	require.Len(t, zeroRes.Hits, 1)
	assert.False(t, zeroRes.Hits[0].Stale, "CacheTTLSeconds<=0 must not mark hits Stale by TTL")

	// 2. SearchKindProject uses Stage 1's 24h refresh TTL rather than Hot 1h dataset TTL,
	// and putIndexMeta preserves newest_table_ns monotonically across error/zero writes.
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cur := t0
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	cfg := DefaultIndexConfig()
	cfg.PriorityProjects = []string{"p-hot-proj"}
	store, err := NewStore(opts, WithClock(func() time.Time { return cur }), WithIndexConfig(cfg))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutProjects([]ProjectSummary{{ID: "p-hot-proj", FriendlyName: "Hot Project"}})

	// At +2h (> 1h Hot dataset TTL, < 24h Stage 1 projects.list TTL): project hit must NOT be Stale.
	cur = t0.Add(2 * time.Hour)
	projFresh := store.SearchCached(SearchRequest{Query: "p-hot-proj", Kinds: []SearchObjectKind{SearchKindProject}})
	require.Len(t, projFresh.Hits, 1)
	assert.False(t, projFresh.Hits[0].Stale, "SearchKindProject hit within 24h Stage 1 refresh TTL must not be Stale at +2h")

	// At +25h (> 24h Stage 1 TTL): project hit IS Stale.
	cur = t0.Add(25 * time.Hour)
	projStale := store.SearchCached(SearchRequest{Query: "p-hot-proj", Kinds: []SearchObjectKind{SearchKindProject}})
	require.Len(t, projStale.Hits, 1)
	assert.True(t, projStale.Hits[0].Stale, "SearchKindProject hit past 24h Stage 1 refresh TTL must be Stale")

	// putIndexMeta keeps newest_table_ns monotonic even when a later error writes NewestTableNS == 0.
	ns := t0.UnixNano()
	store.disk.updateDatasetNewestTableNS("p-hot-proj", "ds1", ns, t0)
	store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:    "dataset",
		ProjectLower: "p-hot-proj",
		DatasetLower: "ds1",
		Status:       "forbidden",
		FetchedAt:    t0.Add(time.Minute).UnixNano(),
		ExpiresAt:    t0.Add(24 * time.Hour).UnixNano(),
	}, t0.Add(time.Minute))
	meta, ok := store.disk.getIndexMeta("dataset", "", "p-hot-proj", "ds1")
	require.True(t, ok)
	assert.Equal(t, ns, meta.NewestTableNS, "putIndexMeta must preserve newest_table_ns monotonically")
}

func TestScheduleSnapshotDataVersionDeferredStalenessAndExplainPlans(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cur := t0
	clock := func() time.Time { return cur }

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = cacheDir
	opts.CacheTTLSeconds = 3600
	opts.BigQueryAPIEnabled = false

	// Seed a cold SQLite cache with 200 index_meta rows + a hot usage dataset + a static dataset.
	seeder, err := NewStore(opts, WithClock(clock))
	require.NoError(t, err)
	for i := range 200 {
		streak := 3
		newestNS := t0.Add(-60 * 24 * time.Hour).UnixNano()
		if i == 1 {
			// Keep ds_001 active (streak=0, recent table) so hot usage keeps its TTL at 1h.
			streak = 0
			newestNS = t0.UnixNano()
		}
		seeder.disk.putIndexMeta(indexMetaRow{
			ScopeKind:       "dataset",
			ProjectLower:    "p-bulk",
			DatasetLower:    fmt.Sprintf("ds_%03d", i),
			NewestTableNS:   newestNS,
			UnchangedStreak: streak,
			Status:          "ok",
			FetchedAt:       t0.UnixNano(),
			ExpiresAt:       t0.Add(24 * time.Hour).UnixNano(),
		}, t0)
	}
	seeder.disk.putTableList("p-bulk", "ds_000", []TableSummary{
		{Ref: TableRef{Project: "p-bulk", Dataset: "ds_000", Table: "orders_static"}, Type: TableTypeTable},
	}, t0)
	seeder.disk.putTableList("p-bulk", "ds_001", []TableSummary{
		{Ref: TableRef{Project: "p-bulk", Dataset: "ds_001", Table: "orders_hot"}, Type: TableTypeTable},
	}, t0)
	// Make ds_001 hot via dataset_usage so its effective TTL is 1h (hot), while ds_000 has streak=3 static TTL >> 2h.
	seeder.disk.flushUsageHits([]pendingUsageHit{
		{projectLower: "p-bulk", datasetLower: "ds_001", lastHitAt: t0.UnixNano(), deltaScore: 5.0, deltaCount: 5},
	})
	require.NoError(t, seeder.Close())

	// 1. Open a brand-new cold store and run SearchCached at +2h:
	//    - ds_001 (hot, 1h TTL) must be Stale=true; ds_000 (cold/static streak=3) must be Stale=false.
	//    - SearchCached must NOT materialize the full scheduleSnap (deferred PK lookup only).
	cur = t0.Add(2 * time.Hour)
	store, err := NewStore(opts, WithClock(clock))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	upd := store.SearchCached(SearchRequest{Query: "orders_", Limit: 20})
	require.Len(t, upd.Hits, 2)
	staleByName := make(map[string]bool, len(upd.Hits))
	for _, h := range upd.Hits {
		staleByName[h.Name] = h.Stale
	}
	assert.True(t, staleByName["orders_hot"], "hot dataset hit past 1h TTL must be Stale=true via targeted PK lookup")
	assert.False(t, staleByName["orders_static"], "static dataset hit within expanded TTL must be Stale=false via targeted PK lookup")

	store.disk.scheduleMu.Lock()
	loadedAfterSearch := store.disk.scheduleLoaded
	store.disk.scheduleMu.Unlock()
	assert.False(t, loadedAfterSearch, "cold SearchCached must not load full scheduleSnapshot into memory")

	// 2. Verify EXPLAIN QUERY PLAN for schedule queries (no TEMP B-TREE, PK seeks on batch lookups).
	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	explainPlan := func(query string, args ...any) string {
		rows, qErr := db.QueryContext(t.Context(), `EXPLAIN QUERY PLAN `+query, args...)
		require.NoError(t, qErr)
		defer func() { _ = rows.Close() }()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
			lines = append(lines, detail)
		}
		require.NoError(t, rows.Err())

		return strings.Join(lines, " | ")
	}
	usagePlan := explainPlan(`SELECT project_lower, dataset_lower, hit_score, last_hit_at, hit_count FROM dataset_usage ORDER BY hit_score DESC, last_hit_at DESC LIMIT ?`, 100)
	assert.Contains(t, usagePlan, "idx_dataset_usage_score", "queryAllUsageRowsFromDB must scan idx_dataset_usage_score")
	assert.NotContains(t, usagePlan, "TEMP B-TREE", "queryAllUsageRowsFromDB must avoid TEMP B-TREE")

	volPlan := explainPlan(`SELECT scope_kind, project_lower, dataset_lower, newest_table_ns, unchanged_streak FROM index_meta WHERE scope_kind IN ('project', 'dataset') AND billing_lower = '' LIMIT ?`, 100)
	assert.NotContains(t, volPlan, "TEMP B-TREE", "queryAllVolatilityFromDB must avoid TEMP B-TREE")

	batchUsagePlan := explainPlan(`SELECT project_lower, dataset_lower, hit_score, last_hit_at, hit_count FROM dataset_usage WHERE (project_lower, dataset_lower) IN (VALUES (?,?),(?,?))`, "p-bulk", "ds_000", "p-bulk", "ds_001")
	assert.Contains(t, batchUsagePlan, "SEARCH dataset_usage USING", "queryUsageBatchFromDB must seek via primary key")

	batchMetaPlan := explainPlan(`SELECT project_lower, dataset_lower, newest_table_ns, unchanged_streak FROM index_meta WHERE (scope_kind, billing_lower, project_lower, dataset_lower) IN (VALUES ('dataset','',?,?),('dataset','',?,?))`, "p-bulk", "ds_000", "p-bulk", "ds_001")
	assert.Contains(t, batchMetaPlan, "SEARCH index_meta USING", "queryDatasetVolatilityBatchFromDB must seek via primary key")
	release()

	// 3. Load full scheduleSnapshot once, verify PRAGMA data_version skips reload when DB is unchanged
	//    after coverageRefreshInterval, incremental local putIndexMeta updates without dirtying, and
	//    cross-process writes bump data_version and reload cleanly.
	store.PruneExpired() // settle initial periodic prune before testing incremental putIndexMeta
	snap1 := store.disk.cachedScheduleSnapshot(cur)
	assert.Len(t, snap1.datasetMeta, 200)

	// Local dataset metadata update must update incrementally without dirtying scheduleSnap.
	newNS := cur.UnixNano()
	store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:       "dataset",
		ProjectLower:    "p-bulk",
		DatasetLower:    "ds_000",
		NewestTableNS:   newNS,
		UnchangedStreak: 7,
		Status:          "ok",
		FetchedAt:       newNS,
		ExpiresAt:       cur.Add(24 * time.Hour).UnixNano(),
	}, cur)
	// Non-schedule scope (vpc_blocked) must also not dirty scheduleSnap.
	store.disk.markVPCBlocked("p-blocked", "policy", cur)

	store.disk.scheduleMu.Lock()
	assert.False(t, store.disk.scheduleDirty, "incremental putIndexMeta must not mark scheduleDirty")
	store.disk.scheduleMu.Unlock()

	snapInc := store.disk.cachedScheduleSnapshot(cur)
	mv0 := snapInc.lookupDatasetMeta(datasetUsageKey{projectLower: "p-bulk", datasetLower: "ds_000"})
	assert.Equal(t, 7, mv0.unchangedStreak)
	assert.Equal(t, newNS, mv0.newestTableNS)

	// Advance past coverageRefreshInterval (5s): PRAGMA data_version is unchanged, so dsMetaDelta stays intact (no full reload).
	cur = cur.Add(coverageRefreshInterval + time.Second)
	snapUnchanged := store.disk.cachedScheduleSnapshot(cur)
	assert.NotEmpty(t, snapUnchanged.dsMetaDelta, "unchanged PRAGMA data_version must reuse snapshot instead of reloading")

	// External connection writes a new usage row -> PRAGMA data_version changes -> reload picks it up after interval.
	extStore, err := NewStore(opts, WithClock(clock))
	require.NoError(t, err)
	extStore.disk.flushUsageHits([]pendingUsageHit{
		{projectLower: "p-ext", datasetLower: "ds_ext", lastHitAt: cur.UnixNano(), deltaScore: 4.0, deltaCount: 4},
	})
	require.NoError(t, extStore.Close())

	cur = cur.Add(coverageRefreshInterval + time.Second)
	snapReloaded := store.disk.cachedScheduleSnapshot(cur)
	extRow, hasExt := snapReloaded.usage[datasetUsageKey{projectLower: "p-ext", datasetLower: "ds_ext"}]
	require.True(t, hasExt, "cross-process write must bump PRAGMA data_version and reload scheduleSnapshot")
	assert.Equal(t, 4, extRow.hitCount)
	assert.Empty(t, snapReloaded.dsMetaDelta, "full reload clears prior delta overlay")
}
