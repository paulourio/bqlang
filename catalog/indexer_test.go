package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func waitForCondition(t *testing.T, pred func() bool, msg string) {
	t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}

	require.True(t, pred(), msg)
}

func TestIndexerLeaseCoordinationHeartbeatExpiryAndCloseRelease(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	clock := &testClock{now: time.Date(2030, 7, 1, 12, 0, 0, 0, time.UTC)}

	var listCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects":
			listCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"projects": []map[string]any{
					{"projectReference": map[string]string{"projectId": "p1"}, "friendlyName": "Proj 1"},
				},
			})
		case "/projects/p1/datasets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"datasets": []map[string]any{
					{"datasetReference": map[string]string{"projectId": "p1", "datasetId": "d1"}, "location": "US", "type": "DEFAULT"},
				},
			})
		case "/projects/p1/datasets/d1/tables":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tables": []map[string]any{
					{"tableReference": map[string]string{"projectId": "p1", "datasetId": "d1", "tableId": "t1"}, "type": "TABLE"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	makeStore := func(enabled bool) *Store {
		opts := bqconfig.DefaultLSPOptions()
		opts.BigQueryAPIEnabled = true
		opts.CacheDir = cacheDir
		opts.CacheTTLSeconds = 3600

		s, err := NewStore(
			opts,
			WithClock(clock.Now),
			WithIndexConfig(IndexConfig{
				Enabled:              enabled,
				MaxRequestsPerSecond: 1000,
			}),
			WithRestClient(NewRestClient(
				WithBaseURL(srv.URL),
				WithHTTPClient(srv.Client()),
				WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
			)),
		)
		require.NoError(t, err)
		s.indexer.idlePoll = 10 * time.Millisecond
		s.indexer.leaseHeartbeat = 15 * time.Second
		s.indexer.leaseTTL = 60 * time.Second

		return s
	}

	// Passive default store (Enabled: false) never acquires lease or crawls.
	passive := makeStore(false)
	t.Cleanup(func() { _ = passive.Close() })
	passive.StartBackgroundIndex()
	assert.False(t, passive.CatalogIndexStatus().Enabled)
	assert.False(t, passive.CatalogIndexStatus().LeaseHeld)
	assert.Zero(t, listCalls.Load())

	// Store 1 acquires the SQLite lease and completes a full pass.
	s1 := makeStore(true)
	s1.StartBackgroundIndex()
	waitForCondition(t, func() bool {
		st := s1.CatalogIndexStatus()
		return st.LeaseHeld && !st.LastFullIndexAt.IsZero()
	}, "s1 must acquire lease and finish initial pass")
	assert.Equal(t, int32(1), listCalls.Load())

	// From here the test drives s1's lease by hand. Stop s1's background
	// loop as a crash would, without releasing the lease: left running, it
	// renews on its own whenever it wakes while the fake clock jumps ahead,
	// and s2 then finds the lease still held at +80s under load.
	s1.cancel()
	s1.wg.Wait()

	// Store 2 on the same cache.db cannot steal the active lease and stays passive.
	s2 := makeStore(true)
	t.Cleanup(func() { _ = s2.Close() })
	assert.False(t, s2.indexer.ensureLease(clock.Now(), true), "s2 must fail atomic lease claim while s1 holds active lease")
	assert.False(t, s2.CatalogIndexStatus().LeaseHeld)

	// Heartbeat renewal at +15s keeps s1 as sole owner past original +60s window.
	clock.Advance(15 * time.Second)
	assert.True(t, s1.indexer.ensureLease(clock.Now(), false), "s1 must renew lease at 15s heartbeat")
	clock.Advance(50 * time.Second) // t = +65s (past initial 60s, within renewed 15+60=75s)
	assert.False(t, s2.indexer.ensureLease(clock.Now(), true), "renewed lease must block s2 past original 60s window")

	// Crash simulation: stop renewing s1 and advance past 60s expiry -> s2 acquires cleanly.
	clock.Advance(15 * time.Second) // t = +80s > 75s expiry
	assert.True(t, s2.indexer.ensureLease(clock.Now(), true), "s2 must acquire expired lease cleanly")
	assert.True(t, s2.CatalogIndexStatus().LeaseHeld)

	// Explicit Close() releases s2's lease immediately without waiting 60s.
	require.NoError(t, s2.Close())
	assert.True(t, s1.indexer.ensureLease(clock.Now(), true), "s1 must acquire immediately after s2.Close() releases lease")
	require.NoError(t, s1.Close())
}

func TestGetTableInterleavesDuring10KChunkedWrite(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 7, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Seed a hot table in SQLite table_cache only (cold memory).
	targetRef := TableRef{Project: "p-hot", Dataset: "ds_hot", Table: "hot_lookup"}
	store.disk.putTable(&TableMeta{
		Ref:    targetRef,
		Type:   TableTypeTable,
		Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
	}, now)

	// Verify SetMaxOpenConns(1) is preserved (C3).
	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	assert.Equal(t, 1, db.Stats().MaxOpenConnections, "SetMaxOpenConns(1) must remain intact (C3)")
	release()

	// Build 10,000 table summaries (20 chunks of 500 rows).
	const bulkRows = 10_000
	bulk := make([]TableSummary, bulkRows)
	for i := range bulkRows {
		bulk[i] = TableSummary{
			Ref:  TableRef{Project: "p-bulk", Dataset: "ds_bulk", Table: fmt.Sprintf("tbl_%05d", i)},
			Type: TableTypeTable,
		}
	}

	var (
		writeDone     atomic.Bool
		readsDuring   atomic.Int32
		maxReadMillis atomic.Int64
		wg            sync.WaitGroup
	)

	wg.Go(func() {
		defer writeDone.Store(true)
		store.disk.putTableList("p-bulk", "ds_bulk", bulk, now)
	})

	// Run repeated disk-backed GetTable lookups while the 10k write is in flight.
	for range 25 {
		start := time.Now()
		meta, _, ok := store.disk.getTable(targetRef, now)
		elapsedMs := time.Since(start).Milliseconds()
		for {
			prev := maxReadMillis.Load()
			if elapsedMs <= prev || maxReadMillis.CompareAndSwap(prev, elapsedMs) {
				break
			}
		}
		require.True(t, ok)
		require.NotNil(t, meta)
		if !writeDone.Load() {
			readsDuring.Add(1)
		}
	}
	wg.Wait()

	db, release, err = store.disk.acquireDB(false)
	require.NoError(t, err)
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM table_list_entry_cache WHERE project_lower = 'p-bulk' AND dataset_lower = 'ds_bulk'`).Scan(&count))
	release()
	assert.Equal(t, bulkRows, count, "all 10,000 chunked rows must be persisted")
	assert.Less(t, maxReadMillis.Load(), int64(2000), "chunked writes must let GetTable reads interleave promptly")
}

func TestIndexerVPCBlockedAbortsProjectAndResetIndexStateRecovers(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 7, 1, 12, 0, 0, 0, time.UTC)}
	var (
		vpcTableCalls atomic.Int32
		goodCalls     atomic.Int32
		vpcEnabled    atomic.Bool
	)
	vpcEnabled.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/projects":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"projects": []map[string]any{
					{"projectReference": map[string]string{"projectId": "vpc-proj"}},
					{"projectReference": map[string]string{"projectId": "good-proj"}},
				},
			})
		case r.URL.Path == "/projects/vpc-proj/datasets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"datasets": []map[string]any{
					{"datasetReference": map[string]string{"projectId": "vpc-proj", "datasetId": "ds1"}},
					{"datasetReference": map[string]string{"projectId": "vpc-proj", "datasetId": "ds2"}},
					{"datasetReference": map[string]string{"projectId": "vpc-proj", "datasetId": "ds3"}},
					{"datasetReference": map[string]string{"projectId": "vpc-proj", "datasetId": "ds4"}},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/projects/vpc-proj/datasets/") && strings.HasSuffix(r.URL.Path, "/tables"):
			vpcTableCalls.Add(1)
			if vpcEnabled.Load() {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Request is prohibited by organization's policy","errors":[{"reason":"vpcServiceControls"}]}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tables": []map[string]any{
					{"tableReference": map[string]string{"projectId": "vpc-proj", "datasetId": "ds1", "tableId": "recovered_tbl"}, "type": "TABLE"},
				},
			})
		case r.URL.Path == "/projects/good-proj/datasets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"datasets": []map[string]any{
					{"datasetReference": map[string]string{"projectId": "good-proj", "datasetId": "core"}},
				},
			})
		case r.URL.Path == "/projects/good-proj/datasets/core/tables":
			goodCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tables": []map[string]any{
					{"tableReference": map[string]string{"projectId": "good-proj", "datasetId": "core", "tableId": "ok_tbl"}, "type": "TABLE"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(
		opts,
		WithClock(clock.Now),
		WithIndexConfig(IndexConfig{
			Enabled:              true,
			MaxConcurrency:       1, // deterministic sequential dataset order for exact 1-call abort assertion
			MaxRequestsPerSecond: 1000,
		}),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.indexer.idlePoll = 10 * time.Millisecond

	store.StartBackgroundIndex()
	waitForCondition(t, func() bool {
		return !store.CatalogIndexStatus().LastFullIndexAt.IsZero()
	}, "indexer must complete pass while isolating vpc-proj")

	assert.Equal(t, int32(1), vpcTableCalls.Load(), "VPC-SC error on ds1 must abort remaining 3 datasets in vpc-proj")
	assert.Equal(t, int32(1), goodCalls.Load(), "healthy good-proj must still be indexed")
	assert.True(t, store.disk.isVPCBlocked("vpc-proj", clock.Now()))
	assert.GreaterOrEqual(t, store.CatalogIndexStatus().Coverage.BlockedProjects, 1)

	// ClearNegativeCache clears transient backoffs ONLY — must leave persistent vpc_blocked tombstone intact.
	store.ClearNegativeCache()
	assert.True(t, store.disk.isVPCBlocked("vpc-proj", clock.Now()), "ClearNegativeCache must not clear persistent index_meta tombstones")

	// ResetIndexState clears both negCache and index_meta tombstones so vpc-proj recovers.
	vpcEnabled.Store(false)
	store.ResetIndexState("vpc-proj")
	assert.False(t, store.disk.isVPCBlocked("vpc-proj", clock.Now()), "ResetIndexState must clear persistent vpc_blocked tombstones")

	store.Prefetch(IndexScope{Project: "vpc-proj", Dataset: "ds1", Force: true})
	waitForCondition(t, func() bool {
		hits := store.SearchCached(SearchRequest{Query: "recovered_tbl"}).Hits
		return len(hits) == 1
	}, "vpc-proj ds1 must index after ResetIndexState")
}

func TestIndexerMaxIndexedProjectsGlobsAndUnlimitedOptIn(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 7, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "corp-prod-def"
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutProjects([]ProjectSummary{
		{ID: "corp-prod-a"},
		{ID: "corp-prod-b"},
		{ID: "corp-prod-c"},
		{ID: "corp-prod-def"},
		{ID: "corp-prod-prio"},
		{ID: "corp-dev-skip"},
		{ID: "other-org-skip"},
	})

	// Control at bound (MaxIndexedProjects: 5 matches all 5 corp-prod-* projects).
	cfgCtrl := normalizeIndexConfig(IndexConfig{
		IncludeProjects:    []string{"corp-*"},
		ExcludeProjects:    []string{"*-dev-*"},
		PriorityProjects:   []string{"corp-prod-prio"},
		MaxIndexedProjects: 5,
	})
	activeCtrl, excludedCtrl := store.indexer.selectActiveProjects(cfgCtrl)
	assert.ElementsMatch(t, []string{"corp-dev-skip", "other-org-skip"}, excludedCtrl, "corp-dev-skip and other-org-skip must be counted as excluded")
	assert.Equal(t, []string{
		"corp-prod-prio",
		"corp-prod-def",
		"corp-prod-a",
		"corp-prod-b",
		"corp-prod-c",
	}, activeCtrl, "control at bound keeps all 5 projects in priority -> default -> alpha order")

	// Over bound (MaxIndexedProjects: 3 caps to top 3 ordered projects).
	cfgOver := normalizeIndexConfig(IndexConfig{
		IncludeProjects:    []string{"corp-*"},
		ExcludeProjects:    []string{"*-dev-*"},
		PriorityProjects:   []string{"corp-prod-prio"},
		MaxIndexedProjects: 3,
	})
	activeOver, _ := store.indexer.selectActiveProjects(cfgOver)
	assert.Equal(t, []string{"corp-prod-prio", "corp-prod-def", "corp-prod-a"}, activeOver, "over-bound must cap at MaxIndexedProjects")

	// UnlimitedProjects: true disables MaxIndexedProjects cap even when MaxIndexedProjects == 0.
	cfgUnlimited := normalizeIndexConfig(IndexConfig{
		IncludeProjects:   []string{"corp-*"},
		ExcludeProjects:   []string{"*-dev-*"},
		PriorityProjects:  []string{"corp-prod-prio"},
		UnlimitedProjects: true,
	})
	activeUnlimited, _ := store.indexer.selectActiveProjects(cfgUnlimited)
	assert.Len(t, activeUnlimited, 5, "UnlimitedProjects: true must not cap projects")
}

func TestIndexerPrefetchPriority0AndQueueBounds(t *testing.T) {
	t.Parallel()

	t.Run("prefetch queue bounds control vs over-bound and force deduplication", func(t *testing.T) {
		t.Parallel()

		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = ""
		store, err := NewStore(opts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		// Control: 64 unique hints all enqueue cleanly.
		for i := range maxPrefetchHints {
			ok := store.indexer.enqueuePrefetch(IndexScope{Project: fmt.Sprintf("p%03d", i)})
			assert.True(t, ok, "hint %d under maxPrefetchHints must enqueue", i)
		}

		// Duplicate hint updates Force without exceeding cap.
		assert.True(t, store.indexer.enqueuePrefetch(IndexScope{Project: "p000", Force: true}))
		store.indexer.mu.Lock()
		assert.Len(t, store.indexer.prefetchQueue, maxPrefetchHints)
		assert.True(t, store.indexer.prefetchQueue[0].Force, "duplicate prefetch must upgrade Force")
		store.indexer.mu.Unlock()

		// Over bound: 65th unique hint is dropped without blocking.
		assert.False(t, store.indexer.enqueuePrefetch(IndexScope{Project: "p_overflow"}))
		store.indexer.mu.Lock()
		assert.Len(t, store.indexer.prefetchQueue, maxPrefetchHints)
		store.indexer.mu.Unlock()
	})

	t.Run("Priority-0 prefetch executes before Stage 1 projects.list", func(t *testing.T) {
		t.Parallel()

		var (
			mu    sync.Mutex
			order []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			order = append(order, r.URL.Path)
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/projects/p-urgent/datasets/ds-urgent/tables":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"tables": []map[string]any{
						{"tableReference": map[string]string{"projectId": "p-urgent", "datasetId": "ds-urgent", "tableId": "urgent_tbl"}, "type": "TABLE"},
					},
				})
			case "/projects":
				_ = json.NewEncoder(w).Encode(map[string]any{"projects": []any{}})
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		opts := bqconfig.DefaultLSPOptions()
		opts.BigQueryAPIEnabled = true
		opts.CacheDir = t.TempDir()
		opts.CacheTTLSeconds = 3600

		store, err := NewStore(
			opts,
			WithIndexConfig(IndexConfig{
				Enabled:              true,
				MaxRequestsPerSecond: 1000,
			}),
			WithRestClient(NewRestClient(
				WithBaseURL(srv.URL),
				WithHTTPClient(srv.Client()),
				WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
			)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		store.indexer.idlePoll = 10 * time.Millisecond

		store.Prefetch(IndexScope{Project: "p-urgent", Dataset: "ds-urgent", Force: true})
		store.StartBackgroundIndex()

		waitForCondition(t, func() bool {
			return !store.CatalogIndexStatus().LastFullIndexAt.IsZero()
		}, "indexer must drain Priority-0 prefetch and complete pass")

		mu.Lock()
		gotOrder := append([]string(nil), order...)
		mu.Unlock()
		require.GreaterOrEqual(t, len(gotOrder), 2)
		assert.Equal(t, "/projects/p-urgent/datasets/ds-urgent/tables", gotOrder[0], "Priority-0 prefetch must execute ahead of Stage 1 /projects")
		assert.Equal(t, "/projects", gotOrder[1])
	})
}

func TestIndexerRateLimitBackoffNeverWritesForbiddenTombstone(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 7, 1, 12, 0, 0, 0, time.UTC)}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/projects/rl-proj/datasets" {
			hits.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Exceeded rate limits","errors":[{"reason":"rateLimitExceeded"}]}}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(
		opts,
		WithClock(clock.Now),
		WithIndexConfig(IndexConfig{
			Enabled:              true,
			MaxRequestsPerSecond: 1000,
		}),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	cfg := store.currentIndexConfig()

	// Verify exponential backoff progression 30s -> 60s -> 120s -> 240s -> 300s (5m cap)
	// and confirm zero forbidden tombstones written in index_meta.
	expectedBackoffs := []time.Duration{
		30 * time.Second,
		60 * time.Second,
		120 * time.Second,
		240 * time.Second,
		5 * time.Minute,
		5 * time.Minute,
	}

	for i, want := range expectedBackoffs {
		ok := store.indexer.refreshProjectDatasets(t.Context(), cfg, "rl-proj", true)
		assert.False(t, ok, "attempt %d must abort pass on ErrRateLimited", i)

		rem, limited := store.indexer.isRateLimited(clock.Now())
		assert.True(t, limited)
		assert.Equal(t, want, rem, "attempt %d backoff mismatch", i)
		assert.True(t, store.CatalogIndexStatus().RateLimited)

		_, hasMeta := store.disk.getIndexMeta("project", "", "rl-proj", "")
		assert.False(t, hasMeta, "ErrRateLimited must NEVER write a forbidden tombstone in index_meta")

		clock.Advance(want + time.Second)
	}
}

func TestIndexerContentHashUnchangedStreakNewestTableNSAndZeroTTLOptOut(t *testing.T) {
	t.Parallel()

	const createdMs int64 = 1764921600456 // 2025-12-05T08:00:00.456Z

	now := time.Date(2030, 7, 1, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"projects": []map[string]any{
					{"projectReference": map[string]string{"projectId": "p-hash"}},
				},
			})
		case "/projects/p-hash/datasets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"datasets": []map[string]any{
					{"datasetReference": map[string]string{"projectId": "p-hash", "datasetId": "ds1"}, "location": "US", "type": "DEFAULT"},
				},
			})
		case "/projects/p-hash/datasets/ds1/tables":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tables": []map[string]any{
					{
						"tableReference": map[string]string{"projectId": "p-hash", "datasetId": "ds1", "tableId": "orders"},
						"type":           "TABLE",
						"creationTime":   strconv.FormatInt(createdMs, 10),
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	// 1. CacheTTLSeconds <= 0 disables background indexing completely.
	zeroOpts := bqconfig.DefaultLSPOptions()
	zeroOpts.BigQueryAPIEnabled = true
	zeroOpts.CacheDir = t.TempDir()
	zeroOpts.CacheTTLSeconds = 0
	zeroStore, err := NewStore(
		zeroOpts,
		WithIndexConfig(IndexConfig{Enabled: true, MaxRequestsPerSecond: 1000}),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	zeroStore.StartBackgroundIndex()
	assert.False(t, zeroStore.CatalogIndexStatus().Enabled)
	require.NoError(t, zeroStore.Close())

	// 2. Active coordinator store populates content_hash, newest_table_ns (UnixNano),
	// increments unchanged_streak on unchanged force refresh, and fires SubscribeIndexStatus.
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(
		opts,
		WithClock(func() time.Time { return now }),
		WithIndexConfig(IndexConfig{Enabled: true, MaxRequestsPerSecond: 1000}),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.indexer.idlePoll = 10 * time.Millisecond

	var statusNotifs atomic.Int32
	unsub := store.SubscribeIndexStatus(func() { statusNotifs.Add(1) })
	t.Cleanup(unsub)

	store.StartBackgroundIndex()
	waitForCondition(t, func() bool {
		return !store.CatalogIndexStatus().LastFullIndexAt.IsZero()
	}, "initial background index pass must complete")

	assert.Positive(t, statusNotifs.Load(), "SubscribeIndexStatus must notify on indexer state transitions")

	meta1, ok := store.disk.getIndexMeta("dataset", "", "p-hash", "ds1")
	require.True(t, ok)
	assert.Equal(t, "ok", meta1.Status)
	assert.NotEmpty(t, meta1.ContentHash)
	assert.Equal(t, 0, meta1.UnchangedStreak)
	assert.Equal(t, time.UnixMilli(createdMs).UnixNano(), meta1.NewestTableNS, "tables.list ms creationTime must persist as UnixNano (C4)")

	// Force a second pass with unchanged tables -> unchanged_streak increments to 1.
	store.Prefetch(IndexScope{Project: "p-hash", Dataset: "ds1", Force: true})
	waitForCondition(t, func() bool {
		m, ok := store.disk.getIndexMeta("dataset", "", "p-hash", "ds1")
		return ok && m.UnchangedStreak == 1
	}, "unchanged content_hash must increment unchanged_streak")

	// SetIndexConfig(Enabled: false) releases lease and stops indexing.
	store.SetIndexConfig(IndexConfig{Enabled: false})
	assert.False(t, store.CatalogIndexStatus().Enabled)
	assert.False(t, store.CatalogIndexStatus().LeaseHeld)
}

func TestIndexerForceFullPrefetchMidCycleNotDropped(t *testing.T) {
	t.Parallel()

	var (
		projCalls atomic.Int32
		blockOnce sync.Once
	)
	inFlight := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects":
			projCalls.Add(1)
			_, _ = w.Write([]byte(`{"projects":[{"id":"p-mid"}]}`))
		case "/projects/p-mid/datasets":
			blockOnce.Do(func() {
				close(inFlight)
				<-release
			})
			_, _ = w.Write([]byte(`{"datasets":[{"datasetReference":{"projectId":"p-mid","datasetId":"ds1"},"location":"US"}]}`))
		case "/projects/p-mid/datasets/ds1/tables":
			_, _ = w.Write([]byte(`{"tables":[{"tableReference":{"projectId":"p-mid","datasetId":"ds1","tableId":"t1"},"type":"TABLE"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(
		opts,
		WithClock(func() time.Time { return now }),
		WithIndexConfig(IndexConfig{Enabled: true, MaxRequestsPerSecond: 1000, MaxConcurrency: 2}),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.indexer.idlePoll = time.Hour

	store.StartBackgroundIndex()

	// Wait until Stage 2 is mid-flight, then request a forced full refresh.
	<-inFlight
	store.Prefetch(IndexScope{Force: true})
	close(release)

	// Because forceFullPending was preserved across the running cycle, a second
	// forced full cycle must run immediately without waiting for idlePoll (1h).
	waitForCondition(t, func() bool {
		return projCalls.Load() >= 2
	}, "mid-cycle Prefetch(IndexScope{Force: true}) must trigger a forced full pass")
}

func TestIndexerSiblingPrefetchCooldownAndTransientErrorBackoff(t *testing.T) {
	t.Parallel()

	var ds500Calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects":
			_, _ = w.Write([]byte(`{"projects":[{"id":"p-sib"}]}`))
		case "/projects/p-sib/datasets":
			_, _ = w.Write([]byte(`{"datasets":[{"datasetReference":{"projectId":"p-sib","datasetId":"ds_err"},"location":"US"}]}`))
		case "/projects/p-sib/datasets/ds_err/tables":
			ds500Calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":500,"message":"transient backend failure"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(
		opts,
		WithClock(func() time.Time { return now }),
		WithIndexConfig(IndexConfig{Enabled: true, MaxRequestsPerSecond: 1000, MaxConcurrency: 1}),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.indexer.idlePoll = 10 * time.Millisecond

	store.StartBackgroundIndex()
	waitForCondition(t, func() bool {
		return ds500Calls.Load() == 1 && !store.CatalogIndexStatus().LastFullIndexAt.IsZero()
	}, "initial pass must attempt ds_err once and back off via negCache")

	// Simulate 25 rapid keystrokes hitting GetTable on ds_err; cooldown + negCache
	// must prevent any additional tables.list calls.
	for range 25 {
		store.GetTable(TableRef{Project: "p-sib", Dataset: "ds_err", Table: "orders"})
	}
	time.Sleep(40 * time.Millisecond)
	assert.Equal(t, int32(1), ds500Calls.Load(), "transient 500 + sibling prefetch cooldown must prevent keystroke spin")

	// Control-vs-over-bound test for siblingPrefetchAt bounded map (maxNegCacheEntries).
	idx := newCatalogIndexer(store)
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for i := range maxNegCacheEntries {
		allowed := idx.allowSiblingPrefetch(fmt.Sprintf("p.ds_%05d", i), t0.Add(time.Duration(i)*time.Millisecond))
		require.True(t, allowed)
	}
	assert.Len(t, idx.siblingPrefetchAt, maxNegCacheEntries)
	// Same key within cooldown window is rejected.
	assert.False(t, idx.allowSiblingPrefetch("p.ds_00001", t0.Add(time.Minute)))
	// Over-bound insertion evicts the earliest entry and preserves maxNegCacheEntries cap.
	assert.True(t, idx.allowSiblingPrefetch("p.ds_over", t0.Add(time.Minute)))
	assert.Len(t, idx.siblingPrefetchAt, maxNegCacheEntries)
	_, oldestStillPresent := idx.siblingPrefetchAt["p.ds_00000"]
	assert.False(t, oldestStillPresent, "earliest sibling prefetch entry must be evicted when over bound")
}

func TestIndexerBlockedProjectsExcludesDatasetAndInfoSchemaAndDedupsGlobs(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(
		opts,
		WithClock(func() time.Time { return now }),
		WithIndexConfig(IndexConfig{
			Enabled:         true,
			ExcludeProjects: []string{"p-vpc", "p-excl"},
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutProjects([]ProjectSummary{
		{ID: "p-ok"},
		{ID: "p-vpc"},
		{ID: "p-forb"},
		{ID: "p-excl"},
	})

	// Project-level blocks: p-vpc (vpc_blocked) and p-forb (project forbidden).
	store.disk.markVPCBlocked("p-vpc", "vpc-sc", now)
	store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:    "project",
		ProjectLower: "p-forb",
		Status:       "forbidden",
		FetchedAt:    now.UnixNano(),
		ExpiresAt:    now.Add(24 * time.Hour).UnixNano(),
	}, now)

	// Non-project blocks on accessible p-ok: dataset forbidden + info_schema forbidden.
	store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:    "dataset",
		ProjectLower: "p-ok",
		DatasetLower: "secret_ds",
		Status:       "forbidden",
		FetchedAt:    now.UnixNano(),
		ExpiresAt:    now.Add(24 * time.Hour).UnixNano(),
	}, now)
	store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:    "info_schema",
		BillingLower: "p-ok",
		ProjectLower: "p-ok",
		Status:       "forbidden",
		FetchedAt:    now.UnixNano(),
		ExpiresAt:    now.Add(24 * time.Hour).UnixNano(),
	}, now)

	// Trigger selectActiveProjects to record excludedProjects (p-vpc and p-excl).
	active, excluded := store.indexer.selectActiveProjects(store.currentIndexConfig())
	store.indexer.mu.Lock()
	store.indexer.excludedProjects = excluded
	store.indexer.mu.Unlock()
	assert.ElementsMatch(t, []string{"p-ok", "p-forb"}, active)

	// BlockedProjects must equal 3: p-vpc (deduped), p-forb, p-excl — NOT p-ok.
	st := store.CatalogIndexStatus()
	assert.Equal(t, 3, st.Coverage.BlockedProjects)
}

func TestIndexerIdleHeartbeatDoesNotThrashAndDeferredEnableStarts(t *testing.T) {
	t.Parallel()

	var projCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects":
			projCalls.Add(1)
			_, _ = w.Write([]byte(`{"projects":[{"id":"p-idle"}]}`))
		case "/projects/p-idle/datasets":
			_, _ = w.Write([]byte(`{"datasets":[{"datasetReference":{"projectId":"p-idle","datasetId":"ds1"},"location":"US"}]}`))
		case "/projects/p-idle/datasets/ds1/tables":
			_, _ = w.Write([]byte(`{"tables":[{"tableReference":{"projectId":"p-idle","datasetId":"ds1","tableId":"t1"},"type":"TABLE"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	var clockMu sync.Mutex
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	getClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()

		return now
	}

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	// Start with Enabled: false, call StartBackgroundIndex(), then enable via SetIndexConfig.
	store, err := NewStore(
		opts,
		WithClock(getClock),
		WithIndexConfig(IndexConfig{Enabled: false, MaxRequestsPerSecond: 1000}),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.indexer.idlePoll = 10 * time.Millisecond

	store.StartBackgroundIndex()
	assert.Equal(t, int32(0), projCalls.Load(), "disabled indexer must not run before SetIndexConfig(Enabled: true)")

	store.SetIndexConfig(IndexConfig{Enabled: true, MaxRequestsPerSecond: 1000})
	waitForCondition(t, func() bool {
		return !store.CatalogIndexStatus().LastFullIndexAt.IsZero() && store.CatalogIndexStatus().Stage == "idle"
	}, "SetIndexConfig(Enabled: true) after StartBackgroundIndex must start runLoop")

	firstFullAt := store.CatalogIndexStatus().LastFullIndexAt
	require.Equal(t, now, firstFullAt)

	// Advance clock by 20s (still well inside TTL) and verify idle heartbeats do not
	// advance LastFullIndexAt or emit subscriber callbacks.
	clockMu.Lock()
	now = now.Add(20 * time.Second)
	clockMu.Unlock()

	var idleNotifs atomic.Int32
	unsub := store.SubscribeIndexStatus(func() { idleNotifs.Add(1) })
	t.Cleanup(unsub)

	time.Sleep(50 * time.Millisecond)

	st := store.CatalogIndexStatus()
	assert.Equal(t, "idle", st.Stage)
	assert.Equal(t, firstFullAt, st.LastFullIndexAt, "idle heartbeat with 0 due items must not advance LastFullIndexAt")
	assert.Equal(t, int32(0), idleNotifs.Load(), "idle heartbeat must not thrash Stage or fire SubscribeIndexStatus")
	assert.Equal(t, int32(1), projCalls.Load())
}

func TestIndexRateLimiterWaitAndCancel(t *testing.T) {
	t.Parallel()

	// Control: rps < 1000 exercises the refill/timer wait path (burst = 4, 6 waits -> 2 refill waits).
	lim := newIndexRateLimiter(200)
	for range 6 {
		require.NoError(t, lim.wait(context.Background()))
	}

	// Context cancellation unblocks waiting caller promptly.
	slow := newIndexRateLimiter(1)
	require.NoError(t, slow.wait(context.Background())) // consumes the single burst token

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	err := slow.wait(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestRunBoundedItemsConcurrencyControlAndOverBound(t *testing.T) {
	t.Parallel()

	measurePeak := func(maxConc, total int) int32 {
		var (
			active atomic.Int32
			peak   atomic.Int32
		)
		idx := &catalogIndexer{}
		ok := idx.runBoundedItems(context.Background(), maxConc, total, func(_ int) bool {
			cur := active.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			time.Sleep(8 * time.Millisecond)
			active.Add(-1)

			return true
		})
		require.True(t, ok)

		return peak.Load()
	}

	// Control: MaxConcurrency = 2 stays strictly within 2 concurrent workers.
	controlPeak := measurePeak(2, 10)
	assert.LessOrEqual(t, controlPeak, int32(2))
	assert.Equal(t, int32(2), controlPeak)

	// Over-bound: MaxConcurrency > maxIndexerWorkers (8) is clamped to maxIndexerWorkers.
	overPeak := measurePeak(maxIndexerWorkers+12, 32)
	assert.LessOrEqual(t, overPeak, int32(maxIndexerWorkers), "worker pool must clamp concurrency at maxIndexerWorkers")
	assert.Greater(t, overPeak, int32(2), "worker pool must still execute concurrently up to maxIndexerWorkers")
}
