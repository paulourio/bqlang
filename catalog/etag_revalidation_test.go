package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestRestClientListWithETag304AndMultiPageSuppression(t *testing.T) {
	t.Parallel()

	var (
		seenIfNoneMatch []string
		hdrMu           sync.Mutex
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inm := r.Header.Get("If-None-Match")
		hdrMu.Lock()
		seenIfNoneMatch = append(seenIfNoneMatch, r.URL.Path+":"+inm)
		hdrMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects":
			if inm == `"proj-etag-1"` {
				w.WriteHeader(http.StatusNotModified)

				return
			}
			_, _ = w.Write([]byte(`{"etag":"\"proj-etag-1\"","projects":[{"id":"p1"}]}`))

		case "/projects/p1/datasets":
			if inm == `"ds-etag-1"` {
				w.WriteHeader(http.StatusNotModified)

				return
			}
			_, _ = w.Write([]byte(`{"etag":"\"ds-etag-1\"","datasets":[{"datasetReference":{"projectId":"p1","datasetId":"ds1"},"location":"US"}]}`))

		case "/projects/p-unreach/datasets":
			_, _ = w.Write([]byte(`{"etag":"\"ds-partial-etag\"","unreachable":["eu"],"datasets":[{"datasetReference":{"projectId":"p-unreach","datasetId":"ds1"},"location":"US"}]}`))

		case "/projects/p1/datasets/ds1/tables":
			if inm == `"tbl-etag-1"` {
				w.WriteHeader(http.StatusNotModified)

				return
			}
			_, _ = w.Write([]byte(`{"etag":"\"tbl-etag-1\"","tables":[{"tableReference":{"projectId":"p1","datasetId":"ds1","tableId":"orders"},"type":"TABLE"}]}`))

		case "/projects/p1/datasets/ds_multi/tables":
			if r.URL.Query().Get("pageToken") == "" {
				_, _ = w.Write([]byte(`{"etag":"\"multi-etag\"","nextPageToken":"p2","tables":[{"tableReference":{"projectId":"p1","datasetId":"ds_multi","tableId":"t1"},"type":"TABLE"}]}`))

				return
			}
			_, _ = w.Write([]byte(`{"tables":[{"tableReference":{"projectId":"p1","datasetId":"ds_multi","tableId":"t2"},"type":"TABLE"}]}`))

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	rest := NewRestClient(
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
	)

	// 1. projects.list: initial 200 returns ETag; conditional repeat returns 304 Not Modified.
	pPage, nm, err := rest.ListProjectsWithETag(context.Background(), "")
	require.NoError(t, err)
	assert.False(t, nm)
	assert.Equal(t, `"proj-etag-1"`, pPage.ETag)
	require.Len(t, pPage.Projects, 1)

	_, nm, err = rest.ListProjectsWithETag(context.Background(), pPage.ETag)
	require.NoError(t, err)
	assert.True(t, nm, "projects.list with matching If-None-Match must return notModified=true")

	// 2. datasets.list: single-page returns ETag and 304; unreachable suppresses ETag.
	dPage, nm, err := rest.ListDatasetSummariesWithETag(context.Background(), "p1", "")
	require.NoError(t, err)
	assert.False(t, nm)
	assert.Equal(t, `"ds-etag-1"`, dPage.ETag)

	_, nm, err = rest.ListDatasetSummariesWithETag(context.Background(), "p1", dPage.ETag)
	require.NoError(t, err)
	assert.True(t, nm, "datasets.list with matching If-None-Match must return notModified=true")

	unreachPage, nm, err := rest.ListDatasetSummariesWithETag(context.Background(), "p-unreach", "")
	require.NoError(t, err)
	assert.False(t, nm)
	assert.Empty(t, unreachPage.ETag, "datasets.list with Unreachable regions must suppress ETag")

	// 3. tables.list: single-page returns ETag and 304; multi-page suppresses ETag.
	tPage, nm, err := rest.ListTablesWithETag(context.Background(), "p1", "ds1", "")
	require.NoError(t, err)
	assert.False(t, nm)
	assert.Equal(t, `"tbl-etag-1"`, tPage.ETag)

	_, nm, err = rest.ListTablesWithETag(context.Background(), "p1", "ds1", tPage.ETag)
	require.NoError(t, err)
	assert.True(t, nm, "tables.list with matching If-None-Match must return notModified=true")

	multiPage, nm, err := rest.ListTablesWithETag(context.Background(), "p1", "ds_multi", "")
	require.NoError(t, err)
	assert.False(t, nm)
	assert.Empty(t, multiPage.ETag, "multi-page tables.list must suppress ETag")
	assert.Len(t, multiPage.Tables, 2)
}

func TestIndexerETag304TouchesFetchedAtAndForceSkips304(t *testing.T) {
	t.Parallel()

	var (
		proj304  atomic.Int32
		ds304    atomic.Int32
		tbl304   atomic.Int32
		tbl200   atomic.Int32
		tableVer atomic.Int32
		clockMu  sync.Mutex
		now      = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	)
	getClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()

		return now
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inm := r.Header.Get("If-None-Match")
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/projects":
			if inm == `"p-e1"` {
				proj304.Add(1)
				w.WriteHeader(http.StatusNotModified)

				return
			}
			_, _ = w.Write([]byte(`{"etag":"\"p-e1\"","projects":[{"id":"p-etag"}]}`))

		case "/projects/p-etag/datasets":
			if inm == `"d-e1"` {
				ds304.Add(1)
				w.WriteHeader(http.StatusNotModified)

				return
			}
			_, _ = w.Write([]byte(`{"etag":"\"d-e1\"","datasets":[{"datasetReference":{"projectId":"p-etag","datasetId":"ds1"},"location":"US"}]}`))

		case "/projects/p-etag/datasets/ds1/tables":
			if tableVer.Load() == 0 && inm == `"t-e1"` {
				tbl304.Add(1)
				w.WriteHeader(http.StatusNotModified)

				return
			}
			tbl200.Add(1)
			if tableVer.Load() == 0 {
				_, _ = w.Write([]byte(`{"etag":"\"t-e1\"","tables":[{"tableReference":{"projectId":"p-etag","datasetId":"ds1","tableId":"orders"},"type":"TABLE"}]}`))

				return
			}
			_, _ = w.Write([]byte(`{"etag":"\"t-e2\"","tables":[{"tableReference":{"projectId":"p-etag","datasetId":"ds1","tableId":"orders"},"type":"TABLE"},{"tableReference":{"projectId":"p-etag","datasetId":"ds1","tableId":"invoices"},"type":"TABLE"}]}`))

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
		WithClock(getClock),
		WithIndexConfig(IndexConfig{
			Enabled:              true,
			WarmRefreshTTL:       24 * time.Hour,
			ColdRefreshTTL:       24 * time.Hour,
			MaxRequestsPerSecond: 1000,
			MaxConcurrency:       1,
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
		return !store.CatalogIndexStatus().LastFullIndexAt.IsZero() && store.CatalogIndexStatus().Stage == "idle"
	}, "initial index pass must populate ETags")

	tMeta1, ok := store.disk.getIndexMeta("dataset", "", "p-etag", "ds1")
	require.True(t, ok)
	assert.Equal(t, `"t-e1"`, tMeta1.ETag)
	assert.Equal(t, 0, tMeta1.UnchangedStreak)
	assert.Equal(t, int32(1), tbl200.Load())

	// Advance past 24h expiry -> next cycle sends If-None-Match and hits 304 Not Modified on all 3 stages!
	clockMu.Lock()
	now = now.Add(25 * time.Hour)
	tAfter25h := now
	clockMu.Unlock()
	store.indexer.wake()

	waitForCondition(t, func() bool {
		return proj304.Load() == 1 && ds304.Load() == 1 && tbl304.Load() == 1 && store.CatalogIndexStatus().Stage == "idle"
	}, "expired single-page scopes must revalidate with If-None-Match and accept 304 Not Modified")

	// Verify 304 touched fetched_at in disk cache, kept data intact, incremented unchanged_streak,
	// and extended adaptive ExpiresAt (streak 1 -> 2x WarmRefreshTTL = 48h).
	tMeta2, ok := store.disk.getIndexMeta("dataset", "", "p-etag", "ds1")
	require.True(t, ok)
	assert.Equal(t, 1, tMeta2.UnchangedStreak, "304 Not Modified must increment unchanged_streak")
	assert.Equal(t, tAfter25h.UnixNano(), tMeta2.FetchedAt)
	assert.Equal(t, tAfter25h.Add(48*time.Hour).UnixNano(), tMeta2.ExpiresAt)
	assert.Equal(t, int32(1), tbl200.Load(), "304 must not trigger a 200 replacement")

	tables, fetchedAt, loaded := store.disk.getTableList("p-etag", "ds1", tAfter25h)
	require.True(t, loaded)
	require.Len(t, tables, 1)
	assert.Equal(t, "orders", tables[0].Ref.Table)
	assert.Equal(t, tAfter25h.UnixNano(), fetchedAt.UnixNano(), "touchTableListFetchedAt must advance fetched_at on 304")

	// Verify force == true skips the 304 shortcut (sends no If-None-Match) even when ETag matches,
	// and 200 OK replaces cached data cleanly.
	tableVer.Store(1)
	store.Prefetch(IndexScope{Project: "p-etag", Dataset: "ds1", Force: true})
	waitForCondition(t, func() bool {
		return tbl200.Load() >= 2 && store.CatalogIndexStatus().Stage == "idle"
	}, "Force=true must bypass If-None-Match 304 shortcut and replace cached data")

	tMeta3, ok := store.disk.getIndexMeta("dataset", "", "p-etag", "ds1")
	require.True(t, ok)
	assert.Equal(t, `"t-e2"`, tMeta3.ETag)
	assert.Equal(t, 0, tMeta3.UnchangedStreak, "changed content must reset unchanged_streak to 0")

	invRes := store.SearchCached(SearchRequest{Query: "invoices"})
	require.Len(t, invRes.Hits, 1)
}

func TestIndexerETag304EvictedRowRecoversWithUnconditional200(t *testing.T) {
	t.Parallel()

	var (
		tbl304  atomic.Int32
		tbl200  atomic.Int32
		ds304   atomic.Int32
		clockMu sync.Mutex
		now     = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	)
	getClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()

		return now
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inm := r.Header.Get("If-None-Match")
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/projects":
			if inm == `"p-e1"` {
				w.WriteHeader(http.StatusNotModified)

				return
			}
			_, _ = w.Write([]byte(`{"etag":"\"p-e1\"","projects":[{"id":"p-evict"}]}`))

		case "/projects/p-evict/datasets":
			if inm == `"d-e1"` {
				ds304.Add(1)
				// Return a refreshed ETag response header on 304 (RFC 9110 §15.4.5).
				w.Header().Set("ETag", `"d-e1-refreshed"`)
				w.WriteHeader(http.StatusNotModified)

				return
			}
			_, _ = w.Write([]byte(`{"etag":"\"d-e1\"","datasets":[{"datasetReference":{"projectId":"p-evict","datasetId":"ds1"},"location":"US"}]}`))

		case "/projects/p-evict/datasets/ds1/tables":
			if inm == `"t-e1"` {
				tbl304.Add(1)
				w.WriteHeader(http.StatusNotModified)

				return
			}
			tbl200.Add(1)
			_, _ = w.Write([]byte(`{"etag":"\"t-e1\"","tables":[{"tableReference":{"projectId":"p-evict","datasetId":"ds1","tableId":"recovered_orders"},"type":"TABLE"}]}`))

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
		WithClock(getClock),
		WithIndexConfig(IndexConfig{
			Enabled:              true,
			WarmRefreshTTL:       24 * time.Hour,
			ColdRefreshTTL:       24 * time.Hour,
			MaxRequestsPerSecond: 1000,
			MaxConcurrency:       1,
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
		return tbl200.Load() == 1 && store.CatalogIndexStatus().Stage == "idle"
	}, "initial pass must populate table_list_cache and index_meta")

	// Simulate tier-2 eviction deleting table_list_cache + table_list_entry_cache
	// while tier-3 index_meta still holds ETag="t-e1" (Status="ok").
	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	_, err = db.ExecContext(context.Background(), `DELETE FROM table_list_cache WHERE project_lower = 'p-evict' AND dataset_lower = 'ds1'`)
	require.NoError(t, err)
	_, err = db.ExecContext(context.Background(), `DELETE FROM table_list_entry_cache WHERE project_lower = 'p-evict' AND dataset_lower = 'ds1'`)
	require.NoError(t, err)
	release()

	store.mu.Lock()
	delete(store.tableLists, "p-evict.ds1")
	store.mu.Unlock()

	// Advance past 24h expiry -> conditional request gets 304, touchTableListFetchedAt
	// affects 0 rows, and indexer must immediately issue an unconditional 200 OK
	// recovery fetch instead of blackholing ds1.
	clockMu.Lock()
	now = now.Add(25 * time.Hour)
	tAfter25h := now
	clockMu.Unlock()
	store.indexer.wake()

	waitForCondition(t, func() bool {
		return tbl304.Load() == 1 && tbl200.Load() == 2 && ds304.Load() == 1 && store.CatalogIndexStatus().Stage == "idle"
	}, "304 on evicted table_list_cache row must recover with an unconditional 200 OK fetch")

	tables, _, loaded := store.disk.getTableList("p-evict", "ds1", tAfter25h)
	require.True(t, loaded, "evicted table_list_cache row must be repopulated after unconditional 200 recovery")
	require.Len(t, tables, 1)
	assert.Equal(t, "recovered_orders", tables[0].Ref.Table)

	// Verify refreshed ETag response header on datasets.list 304 was persisted to index_meta.
	dsMeta, ok := store.disk.getIndexMeta("project", "", "p-evict", "")
	require.True(t, ok)
	assert.Equal(t, `"d-e1-refreshed"`, dsMeta.ETag, "refreshed ETag header from 304 Not Modified must be persisted")
}
