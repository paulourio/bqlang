package catalog

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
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

	store.indexer.persistDatasetTablesPage(store.currentIndexConfig(), "p-unit", "ds_list", page, indexMetaRow{}, false, now)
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
