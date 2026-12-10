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

func TestBuildInfoSchemaTablesSQL(t *testing.T) {
	t.Parallel()

	sqlText, err := buildInfoSchemaTablesSQL("example.com:corp-proj", "US", 10_000, 50_000)
	require.NoError(t, err)
	assert.Contains(t, sqlText, "FROM `example.com:corp-proj`.`region-us`.INFORMATION_SCHEMA.TABLES")
	assert.Contains(t, sqlText, "WHERE NOT STARTS_WITH(table_schema, '_')")
	assert.Contains(t, sqlText, "UNIX_MICROS(creation_time) AS created_us")
	assert.Contains(t, sqlText, ") <= 10000")
	assert.Contains(t, sqlText, "LIMIT 50000")
	assert.NotContains(t, sqlText, "@", "SQL must inline validated integer literals without @ query parameters")

	sqlRegion, err := buildInfoSchemaTablesSQL("my-proj", "region-US-CENTRAL1", 500, 2000)
	require.NoError(t, err)
	assert.Contains(t, sqlRegion, "FROM `my-proj`.`region-us-central1`.INFORMATION_SCHEMA.TABLES")

	// Reject malformed identifiers including backslash escapes.
	_, err = buildInfoSchemaTablesSQL("bad`proj", "US", 100, 100)
	require.ErrorIs(t, err, ErrInvalidTableRef)
	_, err = buildInfoSchemaTablesSQL(`bad\proj`, "US", 100, 100)
	require.ErrorIs(t, err, ErrInvalidTableRef)
	_, err = buildInfoSchemaTablesSQL("my-proj", "US; DROP TABLE x", 100, 100)
	require.ErrorIs(t, err, ErrInvalidTableRef)
}

func TestQueryInfoSchemaTablesWirePaginationAndBounds(t *testing.T) {
	t.Parallel()

	runCase := func(t *testing.T, totalPages int) (infoSchemaTablesResult, int32, bqInfoSchemaQueryRequest) {
		t.Helper()

		var (
			capturedReq bqInfoSchemaQueryRequest
			reqMu       sync.Mutex
			pollCount   atomic.Int32
			pageGets    atomic.Int32
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case isInfoSchemaColumnsRequest(r):
				writeEmptyColumnsResponse(w)

			case r.Method == http.MethodPost && r.URL.Path == "/projects/bill-proj/queries":
				var body bqInfoSchemaQueryRequest
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				reqMu.Lock()
				capturedReq = body
				reqMu.Unlock()

				// Return jobComplete: false on initial POST to exercise polling.
				_, _ = w.Write([]byte(`{"jobComplete":false,"jobReference":{"projectId":"bill-proj","jobId":"job-is-1","location":"US"}}`))

			case r.Method == http.MethodGet && r.URL.Path == "/projects/bill-proj/queries/job-is-1":
				q := r.URL.Query()
				assert.Equal(t, strconv.Itoa(infoSchemaPageSize), q.Get("maxResults"))
				assert.Equal(t, "US", q.Get("location"))

				pt := q.Get("pageToken")
				if pt == "" {
					// Initial poll returns page 1.
					pollCount.Add(1)
					nextTok := ""
					if totalPages > 1 {
						nextTok = "tok-2"
					}
					_, _ = fmt.Fprintf(w,
						`{"jobComplete":true,"jobReference":{"projectId":"bill-proj","jobId":"job-is-1","location":"US"},"pageToken":%q,"rows":[{"f":[{"v":"ds1"},{"v":"t_01"},{"v":"BASE TABLE"},{"v":"1780311600000000"}]}]}`,
						nextTok,
					)

					return
				}

				pageGets.Add(1)
				pageNum, parseErr := strconv.Atoi(strings.TrimPrefix(pt, "tok-"))
				assert.NoError(t, parseErr)
				nextTok := ""
				if pageNum < totalPages {
					nextTok = fmt.Sprintf("tok-%d", pageNum+1)
				}
				_, _ = fmt.Fprintf(w,
					`{"jobComplete":true,"jobReference":{"projectId":"bill-proj","jobId":"job-is-1","location":"US"},"pageToken":%q,"rows":[{"f":[{"v":"ds1"},{"v":"t_%02d"},{"v":"VIEW"},{"v":"1780311600000000"}]}]}`,
					nextTok, pageNum,
				)

			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		rest := NewRestClient(
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithTimeout(40*time.Millisecond),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)

		res, err := rest.queryInfoSchemaTables(context.Background(), infoSchemaTablesRequest{
			BillingProject: "bill-proj",
			TargetProject:  "target-proj",
			Location:       "US",
			MaxPerDataset:  10_000,
			MaxTotalRows:   50_000,
			MaxBytesBilled: 100 << 20,
			Labels:         map[string]string{"app": "bqlang"},
		})
		require.NoError(t, err)
		assert.Equal(t, int32(1), pollCount.Load())

		reqMu.Lock()
		reqCopy := capturedReq
		reqMu.Unlock()

		return res, pageGets.Load(), reqCopy
	}

	// Control at bound: exactly maxInfoSchemaQueryPages (20) pages -> Truncated == false.
	ctrlRes, ctrlGets, reqBody := runCase(t, maxInfoSchemaQueryPages)
	assert.False(t, reqBody.UseLegacySQL)
	assert.Equal(t, "JOB_CREATION_REQUIRED", reqBody.JobCreationMode)
	assert.Equal(t, int64(infoSchemaPageSize), reqBody.MaxResults)
	assert.Equal(t, int64(infoSchemaQueryTimeoutMs), reqBody.TimeoutMs)
	assert.Equal(t, "US", reqBody.Location)
	assert.Equal(t, strconv.FormatInt(100<<20, 10), reqBody.MaximumBytesBilled)
	assert.Equal(t, map[string]string{"app": "bqlang"}, reqBody.Labels)

	assert.False(t, ctrlRes.Truncated, "control at maxInfoSchemaQueryPages must not be truncated")
	assert.Equal(t, maxInfoSchemaQueryPages, ctrlRes.PagesRead)
	assert.Equal(t, int32(maxInfoSchemaQueryPages-1), ctrlGets)
	assert.Len(t, ctrlRes.Rows, maxInfoSchemaQueryPages)

	// Over bound: maxInfoSchemaQueryPages + 1 (21) pages -> stops at page 20 and marks Truncated == true.
	overRes, overGets, _ := runCase(t, maxInfoSchemaQueryPages+1)
	assert.True(t, overRes.Truncated, "exceeding maxInfoSchemaQueryPages must stop and set Truncated=true")
	assert.Equal(t, maxInfoSchemaQueryPages, overRes.PagesRead)
	assert.Equal(t, int32(maxInfoSchemaQueryPages-1), overGets, "must never fetch page beyond maxInfoSchemaQueryPages")
	assert.Len(t, overRes.Rows, maxInfoSchemaQueryPages)
}

func TestQueryInfoSchemaTablesHTTP200InBodyErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		reason    string
		message   string
		onPageTwo bool
		wantErr   error
	}{
		{
			name:    "bytesBilledLimitExceeded on HTTP 200",
			reason:  "bytesBilledLimitExceeded",
			message: "Query exceeded limit for bytes billed: 104857600",
			wantErr: errQueryLimitExceeded,
		},
		{
			name:    "resourcesExceeded on HTTP 200",
			reason:  "resourcesExceeded",
			message: "Resources exceeded during query execution",
			wantErr: errQueryLimitExceeded,
		},
		{
			name:    "vpcServiceControls on HTTP 200",
			reason:  "vpcServiceControls",
			message: "Request is prohibited by organization's policy",
			wantErr: ErrVPCServiceControls,
		},
		{
			name:    "accessDenied on HTTP 200",
			reason:  "accessDenied",
			message: "Access Denied: User does not have permission",
			wantErr: ErrUnauthorized,
		},
		{
			name:    "rateLimitExceeded on HTTP 200",
			reason:  "rateLimitExceeded",
			message: "Exceeded rate limits",
			wantErr: ErrRateLimited,
		},
		{
			name:      "in-body error on page 2 GET",
			reason:    "resourcesExceeded",
			message:   "page 2 failure",
			onPageTwo: true,
			wantErr:   errQueryLimitExceeded,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				if tc.onPageTwo && r.Method == http.MethodPost {
					_, _ = w.Write([]byte(`{"jobComplete":true,"jobReference":{"projectId":"bill","jobId":"j2","location":"US"},"pageToken":"p2","rows":[{"f":[{"v":"ds1"},{"v":"t1"},{"v":"BASE TABLE"},{"v":"1780311600000000"}]}]}`))

					return
				}
				_, _ = fmt.Fprintf(w,
					`{"jobComplete":true,"errors":[{"reason":%q,"message":%q}],"rows":[]}`,
					tc.reason, tc.message,
				)
			}))
			t.Cleanup(srv.Close)

			rest := NewRestClient(
				WithBaseURL(srv.URL),
				WithHTTPClient(srv.Client()),
				WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
			)

			_, err := rest.queryInfoSchemaTables(context.Background(), infoSchemaTablesRequest{
				BillingProject: "bill",
				TargetProject:  "target",
				Location:       "US",
			})
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

func TestInfoSchemaEndToEndLiveFilteringTypesEmptyLinkedAndPartial(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 6, 1, 10, 30, 0, 0, time.UTC)
	tsMicros := ts.UnixMicro()
	now := ts.Add(2 * time.Hour)

	var (
		isQueries      atomic.Int32
		activeIS       atomic.Int32
		peakIS         atomic.Int32
		tablesListMu   sync.Mutex
		tablesListHits = make(map[string]int)
		tablesListSeq  []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects":
			_, _ = w.Write([]byte(`{"projects":[{"id":"corp-prod"}]}`))

		case r.Method == http.MethodGet && r.URL.Path == "/projects/corp-prod/datasets":
			_, _ = w.Write([]byte(`{"datasets":[
				{"datasetReference":{"projectId":"corp-prod","datasetId":"ds_partial"},"location":"US","type":"DEFAULT"},
				{"datasetReference":{"projectId":"corp-prod","datasetId":"ds_types"},"location":"US","type":"DEFAULT"},
				{"datasetReference":{"projectId":"corp-prod","datasetId":"ds_empty_native"},"location":"US","type":"DEFAULT"},
				{"datasetReference":{"projectId":"corp-prod","datasetId":"ds_linked"},"location":"US","type":"LINKED"},
				{"datasetReference":{"projectId":"corp-prod","datasetId":"ds_external"},"location":"US","type":"EXTERNAL"},
				{"datasetReference":{"projectId":"corp-prod","datasetId":"eu_ds1"},"location":"EU","type":"DEFAULT"},
				{"datasetReference":{"projectId":"corp-prod","datasetId":"eu_ds2"},"location":"EU","type":"DEFAULT"},
				{"datasetReference":{"projectId":"corp-prod","datasetId":"eu_ds3"},"location":"EU","type":"DEFAULT"},
				{"datasetReference":{"projectId":"corp-prod","datasetId":"eu_ds4"},"location":"EU","type":"DEFAULT"}
			]}`))

		case isInfoSchemaColumnsRequest(r):
			writeEmptyColumnsResponse(w)

		case r.Method == http.MethodPost && r.URL.Path == "/projects/bill-proj/queries":
			cur := activeIS.Add(1)
			for {
				p := peakIS.Load()
				if cur <= p || peakIS.CompareAndSwap(p, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			activeIS.Add(-1)
			isQueries.Add(1)

			var reqBody bqInfoSchemaQueryRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&reqBody))

			if strings.EqualFold(reqBody.Location, "US") {
				// Return:
				// - 2 rows for ds_partial (hits InfoSchemaMaxPerDataset=2 -> is_partial=1)
				// - 1 CLONE + 1 MATERIALIZED VIEW row for ds_types (actually keep <=1 to stay non-partial: 1 CLONE row!)
				// - 1 row for deleted_ghost_ds (time-travel ghost NOT in datasets.list -> must be filtered out!)
				// - 0 rows for ds_empty_native (native -> is_empty=1, no tables.list!)
				// - 0 rows for ds_linked & ds_external (non-native -> fallback to tables.list!)
				_, _ = fmt.Fprintf(w, `{"jobComplete":true,"jobReference":{"projectId":"bill-proj","jobId":"j-us","location":"US"},"rows":[
					{"f":[{"v":"ds_partial"},{"v":"p_t1"},{"v":"BASE TABLE"},{"v":"%d"}]},
					{"f":[{"v":"ds_partial"},{"v":"p_t2"},{"v":"MATERIALIZED VIEW"},{"v":"%d"}]},
					{"f":[{"v":"ds_types"},{"v":"orders_clone"},{"v":"CLONE"},{"v":"%d"}]},
					{"f":[{"v":"deleted_ghost_ds"},{"v":"ghost_tbl"},{"v":"BASE TABLE"},{"v":"%d"}]}
				]}`, tsMicros, tsMicros, tsMicros, tsMicros)

				return
			}

			// EU region returns 1 row for eu_ds1; eu_ds2..eu_ds4 are native empty.
			_, _ = fmt.Fprintf(w, `{"jobComplete":true,"jobReference":{"projectId":"bill-proj","jobId":"j-eu","location":"EU"},"rows":[
				{"f":[{"v":"eu_ds1"},{"v":"eu_orders"},{"v":"SNAPSHOT"},{"v":"%d"}]}
			]}`, tsMicros)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/corp-prod/datasets/") && strings.HasSuffix(r.URL.Path, "/tables"):
			ds := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/projects/corp-prod/datasets/"), "/tables")
			tablesListMu.Lock()
			tablesListHits[ds]++
			tablesListSeq = append(tablesListSeq, ds)
			tablesListMu.Unlock()

			if ds == "ds_partial" {
				_, _ = w.Write([]byte(`{"tables":[
					{"tableReference":{"projectId":"corp-prod","datasetId":"ds_partial","tableId":"p_t1"},"type":"TABLE"},
					{"tableReference":{"projectId":"corp-prod","datasetId":"ds_partial","tableId":"p_t2"},"type":"MATERIALIZED_VIEW"},
					{"tableReference":{"projectId":"corp-prod","datasetId":"ds_partial","tableId":"p_t3"},"type":"TABLE"}
				]}`))

				return
			}

			_, _ = fmt.Fprintf(w, `{"tables":[{"tableReference":{"projectId":"corp-prod","datasetId":%q,"tableId":"linked_tbl"},"type":"TABLE"}]}`, ds)

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 86400

	store, err := NewStore(
		opts,
		WithClock(func() time.Time { return now }),
		WithIndexConfig(IndexConfig{
			Enabled:                 true,
			BillingProject:          "bill-proj",
			UseInformationSchema:    true,
			BulkRefreshThreshold:    4,
			InfoSchemaMaxPerDataset: 2,
			InfoSchemaMaxTotalRows:  50_000,
			MaxConcurrency:          4,
			MaxRequestsPerSecond:    1000,
		}),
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
	waitForCondition(t, func() bool {
		return !store.CatalogIndexStatus().LastFullIndexAt.IsZero() && store.CatalogIndexStatus().Stage == "idle"
	}, "INFORMATION_SCHEMA bulk index pass must complete")

	// Strictly sequential IS execution across US and EU regions (concurrency = 1).
	assert.Equal(t, int32(2), isQueries.Load(), "must run one regional IS query for US and one for EU")
	assert.Equal(t, int32(1), peakIS.Load(), "INFORMATION_SCHEMA queries must execute strictly sequentially (concurrency = 1)")

	// Verify live-dataset filtering removed deleted_ghost_ds completely.
	ghostRes := store.SearchCached(SearchRequest{Query: "ghost_tbl"})
	assert.Empty(t, ghostRes.Hits, "deleted dataset time-travel ghosts must be filtered out")

	// Verify CLONE mapping + UNIX_MICROS -> UnixNano parity (C4).
	cloneRes := store.SearchCached(SearchRequest{Query: "orders_clone"})
	require.Len(t, cloneRes.Hits, 1)
	assert.Equal(t, TableTypeClone, cloneRes.Hits[0].TableType)

	typesMeta, ok := store.disk.getIndexMeta("dataset", "", "corp-prod", "ds_types")
	require.True(t, ok)
	assert.Equal(t, "ok", typesMeta.Status)
	assert.Equal(t, ts.UnixNano(), typesMeta.NewestTableNS, "UNIX_MICROS must persist as canonical UnixNano (C4)")

	// Verify ds_partial (hit InfoSchemaMaxPerDataset=2) followed up via tables.list
	// at the tail and upgraded to status="ok" with all 3 tables (M3).
	partialMeta, ok := store.disk.getIndexMeta("dataset", "", "corp-prod", "ds_partial")
	require.True(t, ok)
	assert.Equal(t, "ok", partialMeta.Status)
	partialHits := store.SearchCached(SearchRequest{Query: "p_t2"})
	require.Len(t, partialHits.Hits, 1)
	assert.Equal(t, TableTypeMaterializedView, partialHits.Hits[0].TableType)
	fullHits := store.SearchCached(SearchRequest{Query: "p_t3"})
	require.Len(t, fullHits.Hits, 1)

	// Verify native 0-row ds_empty_native was marked is_empty=1 with ZERO tables.list calls (M3).
	emptyMeta, ok := store.disk.getIndexMeta("dataset", "", "corp-prod", "ds_empty_native")
	require.True(t, ok)
	assert.Equal(t, "empty", emptyMeta.Status)
	emptyList, _, emptyLoaded := store.disk.getTableList("corp-prod", "ds_empty_native", now)
	assert.True(t, emptyLoaded, "native 0-row dataset from non-truncated IS must be cached as is_empty=1")
	assert.Empty(t, emptyList)

	// Verify LINKED & EXTERNAL 0-row datasets and ds_partial fell back to throttled
	// tables.list, while native empty datasets did NOT trigger tables.list.
	tablesListMu.Lock()
	assert.Equal(t, 0, tablesListHits["ds_empty_native"], "native empty dataset must not call tables.list")
	assert.Equal(t, 0, tablesListHits["eu_ds2"], "native empty EU dataset must not call tables.list")
	assert.Equal(t, 1, tablesListHits["ds_linked"], "LINKED dataset must fall back to tables.list")
	assert.Equal(t, 1, tablesListHits["ds_external"], "EXTERNAL dataset must fall back to tables.list")
	assert.Equal(t, 1, tablesListHits["ds_partial"], "is_partial dataset must follow up via tables.list")
	assert.Len(t, tablesListSeq, 3)
	tablesListMu.Unlock()
}

func TestInfoSchemaTruncatedDoesNotMarkEmptyAndFallsBack(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var (
		listMu   sync.Mutex
		listHits = make(map[string]int)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects":
			_, _ = w.Write([]byte(`{"projects":[{"id":"p-trunc"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/p-trunc/datasets":
			_, _ = w.Write([]byte(`{"datasets":[
				{"datasetReference":{"projectId":"p-trunc","datasetId":"ds1"},"location":"US","type":"DEFAULT"},
				{"datasetReference":{"projectId":"p-trunc","datasetId":"ds2"},"location":"US","type":"DEFAULT"},
				{"datasetReference":{"projectId":"p-trunc","datasetId":"ds3"},"location":"US","type":"DEFAULT"}
			]}`))
		case isInfoSchemaColumnsRequest(r):
			writeEmptyColumnsResponse(w)

		case r.Method == http.MethodPost && r.URL.Path == "/projects/bill-proj/queries":
			// Return 2 rows == InfoSchemaMaxTotalRows (2) -> Truncated == true!
			// ds2 and ds3 have 0 rows in the truncated result -> must NOT be marked empty, must call tables.list!
			_, _ = w.Write([]byte(`{"jobComplete":true,"jobReference":{"projectId":"bill-proj","jobId":"j-trunc","location":"US"},"rows":[
				{"f":[{"v":"ds1"},{"v":"t1"},{"v":"BASE TABLE"},{"v":"1780311600000000"}]},
				{"f":[{"v":"ds1"},{"v":"t2"},{"v":"BASE TABLE"},{"v":"1780311600000000"}]}
			]}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/p-trunc/datasets/") && strings.HasSuffix(r.URL.Path, "/tables"):
			ds := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/projects/p-trunc/datasets/"), "/tables")
			listMu.Lock()
			listHits[ds]++
			listMu.Unlock()
			_, _ = fmt.Fprintf(w, `{"tables":[{"tableReference":{"projectId":"p-trunc","datasetId":%q,"tableId":"recovered_tbl"},"type":"TABLE"}]}`, ds)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 86400

	store, err := NewStore(
		opts,
		WithClock(func() time.Time { return now }),
		WithIndexConfig(IndexConfig{
			Enabled:                 true,
			BillingProject:          "bill-proj",
			UseInformationSchema:    true,
			BulkRefreshThreshold:    3,
			InfoSchemaMaxPerDataset: 100,
			InfoSchemaMaxTotalRows:  2,
			MaxRequestsPerSecond:    1000,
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
	}, "truncated IS pass and .list fallback must complete")

	// Let multiple idle heartbeats run and verify NO infinite 15s re-crawl occurs.
	time.Sleep(50 * time.Millisecond)

	// ds1 followed up via tables.list at the tail and upgraded to "ok".
	m1, ok := store.disk.getIndexMeta("dataset", "", "p-trunc", "ds1")
	require.True(t, ok)
	assert.Equal(t, "ok", m1.Status)

	// Unreturned ds2 and ds3 plus partial ds1 each ran tables.list exactly once (no re-crawl loop).
	listMu.Lock()
	assert.Equal(t, 1, listHits["ds1"], "truncated is_partial dataset must follow up via tables.list once")
	assert.Equal(t, 1, listHits["ds2"], "unreturned dataset under Truncated=true must fall back to tables.list once")
	assert.Equal(t, 1, listHits["ds3"], "unreturned dataset under Truncated=true must fall back to tables.list once")
	listMu.Unlock()
}

func TestInfoSchemaBillingProjectTombstoneAndSwitch(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var (
		billACalls atomic.Int32
		billBCalls atomic.Int32
		listCalls  atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects":
			_, _ = w.Write([]byte(`{"projects":[{"id":"target-p"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/target-p/datasets":
			_, _ = w.Write([]byte(`{"datasets":[
				{"datasetReference":{"projectId":"target-p","datasetId":"ds1"},"location":"US","type":"DEFAULT"},
				{"datasetReference":{"projectId":"target-p","datasetId":"ds2"},"location":"US","type":"DEFAULT"},
				{"datasetReference":{"projectId":"target-p","datasetId":"ds3"},"location":"US","type":"DEFAULT"}
			]}`))
		case isInfoSchemaColumnsRequest(r):
			writeEmptyColumnsResponse(w)

		case r.Method == http.MethodPost && r.URL.Path == "/projects/billing-a/queries":
			billACalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"VPC Service Controls violation","errors":[{"reason":"vpcServiceControls","message":"VPC Service Controls"}]}}`))

		case r.Method == http.MethodPost && r.URL.Path == "/projects/billing-b/queries":
			billBCalls.Add(1)
			_, _ = w.Write([]byte(`{"jobComplete":true,"jobReference":{"projectId":"billing-b","jobId":"jb-1","location":"US"},"rows":[
				{"f":[{"v":"ds1"},{"v":"ok_tbl"},{"v":"BASE TABLE"},{"v":"1780311600000000"}]}
			]}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/target-p/datasets/") && strings.HasSuffix(r.URL.Path, "/tables"):
			listCalls.Add(1)
			ds := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/projects/target-p/datasets/"), "/tables")
			_, _ = fmt.Fprintf(w, `{"tables":[{"tableReference":{"projectId":"target-p","datasetId":%q,"tableId":"list_tbl"},"type":"TABLE"}]}`, ds)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 86400

	store, err := NewStore(
		opts,
		WithClock(func() time.Time { return now }),
		WithIndexConfig(IndexConfig{
			Enabled:              true,
			BillingProject:       "billing-a",
			UseInformationSchema: true,
			BulkRefreshThreshold: 3,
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
	store.indexer.idlePoll = time.Hour

	store.StartBackgroundIndex()
	waitForCondition(t, func() bool {
		return !store.CatalogIndexStatus().LastFullIndexAt.IsZero() && store.CatalogIndexStatus().Stage == "idle"
	}, "billing-a IS failure and .list fallback must complete")

	assert.Equal(t, int32(1), billACalls.Load())
	assert.Equal(t, int32(3), listCalls.Load(), "IS failure must fall back to tables.list")
	assert.False(t, store.disk.isVPCBlocked("target-p", now), "IS VPC-SC error must NOT write a .list vpc_blocked tombstone (M1)")
	assert.Equal(t, 0, store.CatalogIndexStatus().Coverage.BlockedProjects, "info_schema tombstone must not inflate BlockedProjects")

	tomb, ok := store.disk.getIndexMeta("info_schema", "billing-a", "target-p", "")
	require.True(t, ok)
	assert.Equal(t, "forbidden", tomb.Status)
	assert.Equal(t, now.Add(infoSchemaTombstoneTTL).UnixNano(), tomb.ExpiresAt)

	// Force another pass still under billing-a: tombstone suppresses IS query.
	store.Prefetch(IndexScope{Force: true})
	waitForCondition(t, func() bool {
		return listCalls.Load() >= 6 && store.CatalogIndexStatus().Stage == "idle"
	}, "second forced pass under billing-a must skip tombstoned IS and use tables.list")
	assert.Equal(t, int32(1), billACalls.Load(), "billing-a tombstone must prevent repeat IS calls for 24h")

	// Switch BillingProject to billing-b: immediately bypasses billing-a tombstone!
	store.SetIndexConfig(IndexConfig{
		Enabled:              true,
		BillingProject:       "billing-b",
		UseInformationSchema: true,
		BulkRefreshThreshold: 3,
		MaxRequestsPerSecond: 1000,
	})
	store.Prefetch(IndexScope{Force: true})
	waitForCondition(t, func() bool {
		return billBCalls.Load() == 1 && store.CatalogIndexStatus().Stage == "idle"
	}, "switching BillingProject must bypass prior billing project's info_schema tombstone")
}

func TestInfoSchemaMissingLocationPreRefresh(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var (
		dsListCalls atomic.Int32
		isCalls     atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects":
			_, _ = w.Write([]byte(`{"projects":[{"id":"p-backfill"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/p-backfill/datasets":
			dsListCalls.Add(1)
			_, _ = w.Write([]byte(`{"datasets":[
				{"datasetReference":{"projectId":"p-backfill","datasetId":"ds1"},"location":"US","type":"DEFAULT"},
				{"datasetReference":{"projectId":"p-backfill","datasetId":"ds2"},"location":"US","type":"DEFAULT"},
				{"datasetReference":{"projectId":"p-backfill","datasetId":"ds3"},"location":"US","type":"DEFAULT"}
			]}`))
		case isInfoSchemaColumnsRequest(r):
			writeEmptyColumnsResponse(w)

		case r.Method == http.MethodPost && r.URL.Path == "/projects/bill-proj/queries":
			isCalls.Add(1)
			_, _ = w.Write([]byte(`{"jobComplete":true,"jobReference":{"projectId":"bill-proj","jobId":"j-bf","location":"US"},"rows":[
				{"f":[{"v":"ds1"},{"v":"t1"},{"v":"BASE TABLE"},{"v":"1780311600000000"}]}
			]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 86400

	store, err := NewStore(
		opts,
		WithClock(func() time.Time { return now }),
		WithIndexConfig(IndexConfig{
			Enabled:              true,
			BillingProject:       "bill-proj",
			UseInformationSchema: true,
			BulkRefreshThreshold: 3,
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
	store.indexer.idlePoll = time.Hour

	// Simulate v2-backfilled dataset rows with empty Location and fresh project/projects meta
	// so Stage 1 & Stage 2 skip, forcing Stage 3's pre-IS missing-location refresh to run.
	store.PutProjects([]ProjectSummary{{ID: "p-backfill"}})
	store.disk.putIndexMeta(indexMetaRow{
		ScopeKind: "projects",
		Status:    "ok",
		FetchedAt: now.UnixNano(),
		ExpiresAt: now.Add(24 * time.Hour).UnixNano(),
	}, now)
	store.disk.putDatasetListSummaries("p-backfill", []DatasetSummary{
		{Ref: DatasetRef{Project: "p-backfill", Dataset: "ds1"}, Location: ""},
		{Ref: DatasetRef{Project: "p-backfill", Dataset: "ds2"}, Location: ""},
		{Ref: DatasetRef{Project: "p-backfill", Dataset: "ds3"}, Location: ""},
	}, false, now)
	store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:    "project",
		ProjectLower: "p-backfill",
		Status:       "ok",
		FetchedAt:    now.UnixNano(),
		ExpiresAt:    now.Add(24 * time.Hour).UnixNano(),
	}, now)

	store.StartBackgroundIndex()
	waitForCondition(t, func() bool {
		return isCalls.Load() == 1 && store.CatalogIndexStatus().Stage == "idle"
	}, "v2-backfilled location=='' datasets must trigger one datasets.list refresh then run regional IS")

	assert.Equal(t, int32(1), dsListCalls.Load(), "must run exactly one pre-IS datasets.list refresh to populate locations")
	assert.Equal(t, int32(1), isCalls.Load())
}

func TestInfoSchemaThresholdGateAndHTTP400LimitExceeded(t *testing.T) {
	t.Parallel()

	// 1. HTTP 400 bytesBilledLimitExceeded wraps both ErrDryRunRejected and errQueryLimitExceeded.
	srv400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Query exceeded limit for bytes billed","errors":[{"reason":"bytesBilledLimitExceeded","message":"Query exceeded limit for bytes billed"}]}}`))
	}))
	t.Cleanup(srv400.Close)

	rest := NewRestClient(
		WithBaseURL(srv400.URL),
		WithHTTPClient(srv400.Client()),
		WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
	)
	_, err := rest.queryInfoSchemaTables(context.Background(), infoSchemaTablesRequest{
		BillingProject: "bill",
		TargetProject:  "target",
		Location:       "US",
	})
	require.ErrorIs(t, err, errQueryLimitExceeded)
	require.ErrorIs(t, err, ErrDryRunRejected)

	// 2. Threshold gate: under BulkRefreshThreshold (3 < 4) uses .list only; at threshold (4 == 4) qualifies for IS.
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 86400
	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	underDue := []DatasetSummary{
		{Ref: DatasetRef{Project: "p", Dataset: "d1"}, Location: "US"},
		{Ref: DatasetRef{Project: "p", Dataset: "d2"}, Location: "US"},
		{Ref: DatasetRef{Project: "p", Dataset: "d3"}, Location: "US"},
	}
	qualUnder, fbUnder := store.indexer.partitionInfoSchemaGroups("bill", underDue, 4, now)
	assert.Empty(t, qualUnder, "under BulkRefreshThreshold must not qualify for IS")
	assert.Len(t, fbUnder, 3)

	atDue := append([]DatasetSummary(nil), underDue...)
	atDue = append(atDue, DatasetSummary{Ref: DatasetRef{Project: "p", Dataset: "d4"}, Location: "US"})
	qualAt, fbAt := store.indexer.partitionInfoSchemaGroups("bill", atDue, 4, now)
	require.Len(t, qualAt, 1, "at BulkRefreshThreshold must qualify for IS")
	assert.Len(t, qualAt[0].due, 4)
	assert.Empty(t, fbAt)
}

func TestInfoSchemaPartialStateRoutingAndNoIdleRecrawl(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 86400

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// 1. Persisting an is_partial dataset writes table_list_cache is_partial=1 + index_meta status="is_partial".
	store.disk.putDatasetListSummaries("p-part", []DatasetSummary{
		{Ref: DatasetRef{Project: "p-part", Dataset: "ds1"}, Location: "US", Type: "DEFAULT"},
		{Ref: DatasetRef{Project: "p-part", Dataset: "ds2"}, Location: "US", Type: "DEFAULT"},
		{Ref: DatasetRef{Project: "p-part", Dataset: "ds3"}, Location: "US", Type: "DEFAULT"},
	}, false, now)

	cfg := DefaultIndexConfig()
	cfg.InfoSchemaMaxPerDataset = 1
	fb, partialTail := store.indexer.persistInfoSchemaRegion(
		cfg,
		infoSchemaRegionGroup{
			project:  "p-part",
			location: "US",
			due: []DatasetSummary{
				{Ref: DatasetRef{Project: "p-part", Dataset: "ds1"}, Location: "US", Type: "DEFAULT"},
				{Ref: DatasetRef{Project: "p-part", Dataset: "ds2"}, Location: "US", Type: "LINKED"},
			},
		},
		infoSchemaTablesResult{
			Rows: []TableSummary{
				{Ref: TableRef{Project: "p-part", Dataset: "ds1", Table: "t1"}, Type: TableTypeTable},
			},
			Truncated: false,
		},
		now,
	)
	require.Len(t, fb, 1)
	assert.Equal(t, "ds2", fb[0].Ref.Dataset, "LINKED 0-row dataset goes in primary fallback")
	require.Len(t, partialTail, 1)
	assert.Equal(t, "ds1", partialTail[0].Ref.Dataset, "is_partial dataset goes at tail of fallback")

	m1, ok := store.disk.getIndexMeta("dataset", "", "p-part", "ds1")
	require.True(t, ok)
	assert.Equal(t, "is_partial", m1.Status)
	_, _, diskLoaded := store.disk.getTableList("p-part", "ds1", now)
	assert.False(t, diskLoaded, "getTableList must skip is_partial=1 rows")
	res := store.SearchCached(SearchRequest{Query: "t1"})
	require.Len(t, res.Hits, 1, "SearchCached must still serve is_partial rows")

	// 2. If a pass was interrupted while ds1 is "is_partial", partitionInfoSchemaGroups
	// routes ds1 straight to .list fallback instead of re-counting it for billed IS.
	qual, routedFB := store.indexer.partitionInfoSchemaGroups("bill", []DatasetSummary{
		{Ref: DatasetRef{Project: "p-part", Dataset: "ds1"}, Location: "US"},
		{Ref: DatasetRef{Project: "p-part", Dataset: "ds2"}, Location: "US"},
		{Ref: DatasetRef{Project: "p-part", Dataset: "ds3"}, Location: "US"},
	}, 3, now)
	assert.Empty(t, qual, "is_partial dataset must not be re-counted toward BulkRefreshThreshold")
	assert.Len(t, routedFB, 3)

	// 3. A .list page-cap "partial" dataset honors ExpiresAt > now (no infinite 15s re-crawl),
	// whereas "unindexed" placeholder still triggers Stage 3.
	store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:    "dataset",
		ProjectLower: "p-part",
		DatasetLower: "ds_list_partial",
		Status:       "partial",
		FetchedAt:    now.UnixNano(),
		ExpiresAt:    now.Add(24 * time.Hour).UnixNano(),
	}, now)
	_, _, skipListPartial := store.indexer.checkMetaFresh("dataset", "p-part", "ds_list_partial", false, now.Add(time.Minute))
	assert.True(t, skipListPartial, ".list partial dataset must honor ExpiresAt and not re-crawl every 15s")

	store.disk.updateDatasetNewestTableNS("p-part", "ds_unindexed", now.UnixNano(), now)
	_, _, skipUnindexed := store.indexer.checkMetaFresh("dataset", "p-part", "ds_unindexed", false, now.Add(time.Minute))
	assert.False(t, skipUnindexed, "unindexed newest_table_ns placeholder must remain due for Stage 3")

	// 4. datasets.list Unreachable project caps ExpiresAt at 5m (partialProjectRetryTTL).
	store.indexer.persistProjectDatasetPage(cfg, "p-unreach", DatasetListPage{
		Unreachable: []string{"eu"},
	}, indexMetaRow{}, false, now)
	pm, ok := store.disk.getIndexMeta("project", "", "p-unreach", "")
	require.True(t, ok)
	assert.Equal(t, "partial", pm.Status)
	assert.Equal(t, now.Add(partialProjectRetryTTL).UnixNano(), pm.ExpiresAt)
}

func TestInfoSchemaPOSTTimeoutPollBoundsAndLatestPartitionErrors(t *testing.T) {
	t.Parallel()

	// 1. POST /queries uses doPOSTWithTimeout (>= 20s) so a 300ms server response succeeds
	// even when RestClient.timeout is 100ms, and polling sends &timeoutMs=... to jobReference.projectId.
	var (
		seenPollProj    string
		seenPollTimeout string
		pollMu          sync.Mutex
	)
	srvDelay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			time.Sleep(300 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"jobComplete":false,"jobReference":{"projectId":"routed-job-proj","jobId":"j-slow","location":"US"}}`))

			return
		}
		pollMu.Lock()
		seenPollProj = r.URL.Path
		seenPollTimeout = r.URL.Query().Get("timeoutMs")
		pollMu.Unlock()
		_, _ = w.Write([]byte(`{"jobComplete":true,"jobReference":{"projectId":"routed-job-proj","jobId":"j-slow","location":"US"},"rows":[{"f":[{"v":"ds1"},{"v":"t1"},{"v":"BASE TABLE"},{"v":"1780311600000000"}]}]}`))
	}))
	t.Cleanup(srvDelay.Close)

	restDelay := NewRestClient(
		WithBaseURL(srvDelay.URL),
		WithHTTPClient(srvDelay.Client()),
		WithTimeout(100*time.Millisecond), // the poll GET gets 100ms: 20ms missed under load
		WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
	)
	res, err := restDelay.queryInfoSchemaTables(context.Background(), infoSchemaTablesRequest{
		BillingProject: "bill-req",
		TargetProject:  "target-p",
		Location:       "US",
	})
	require.NoError(t, err, "POST /queries must use extended IS HTTP timeout instead of short default c.timeout")
	require.Len(t, res.Rows, 1)

	pollMu.Lock()
	assert.Equal(t, "/projects/routed-job-proj/queries/j-slow", seenPollProj, "polling must prefer jobReference.projectId")
	assert.NotEmpty(t, seenPollTimeout, "polling URL must include bounded timeoutMs query parameter")
	pollMu.Unlock()

	// 2. Paired control-at-bound vs over-bound test for maxInfoSchemaPollAttempts (20).
	runPollCase := func(t *testing.T, incompletePolls int) error {
		t.Helper()
		var polls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				_, _ = w.Write([]byte(`{"jobComplete":false,"jobReference":{"projectId":"bill","jobId":"j-poll","location":"US"}}`))

				return
			}
			n := int(polls.Add(1))
			if n < incompletePolls {
				_, _ = w.Write([]byte(`{"jobComplete":false,"jobReference":{"projectId":"bill","jobId":"j-poll","location":"US"}}`))

				return
			}
			_, _ = w.Write([]byte(`{"jobComplete":true,"jobReference":{"projectId":"bill","jobId":"j-poll","location":"US"},"rows":[]}`))
		}))
		t.Cleanup(srv.Close)

		c := NewRestClient(
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithTimeout(200*time.Millisecond), // 50ms poll delay; a 20ms request deadline missed under -race and load
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)
		_, qErr := c.queryInfoSchemaTables(context.Background(), infoSchemaTablesRequest{
			BillingProject: "bill",
			TargetProject:  "target",
			Location:       "US",
		})

		return qErr
	}

	require.NoError(t, runPollCase(t, maxInfoSchemaPollAttempts), "control at maxInfoSchemaPollAttempts polls must succeed")
	require.ErrorIs(t, runPollCase(t, maxInfoSchemaPollAttempts+1), ErrAPIError, "over-bound polls exceeding maxInfoSchemaPollAttempts must fail")

	// 3. QuerySingleCell (latest_partition.go) must detect HTTP 200 in-body resp.Errors (C1).
	srvLP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"jobComplete":true,"errors":[{"reason":"bytesBilledLimitExceeded","message":"exceeded bytes billed"}]}`))
	}))
	t.Cleanup(srvLP.Close)

	restLP := NewRestClient(
		WithBaseURL(srvLP.URL),
		WithHTTPClient(srvLP.Client()),
		WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
	)
	_, err = restLP.QuerySingleCell(context.Background(), QueryJobRequest{
		Project: "bill",
		SQL:     "SELECT 1",
	})
	require.ErrorIs(t, err, errQueryLimitExceeded, "QuerySingleCell must classify HTTP 200 in-body errors")
}

func TestInfoSchemaTypedCellDecodeAndMultiRowInsertBatches(t *testing.T) {
	t.Parallel()

	// 1. Verify bqCellValue decoding across unescaped, escaped, null, numeric-string,
	//    unquoted integer, scientific notation, and short (<3 cell) rows.
	raw := []byte(`{
		"jobComplete": true,
		"rows": [
			{"f":[{"v":"ds_escaped"},{"v":"caf\u00e9_\"q\""},{"v":"BASE TABLE"},{"v":"1780311600000000"}]},
			{"f":[{"v":"ds_num"},{"v":"2026"},{"v":"VIEW"},{"v":1780311600000000}]},
			{"f":[{"v":"ds_null_ts"},{"v":"t_null"},{"v":"EXTERNAL"},{"v":null}]},
			{"f":[{"v":"ds_sci"},{"v":"t_sci"},{"v":"MATERIALIZED VIEW"},{"v":"1.7803116e15"}]},
			{"f":[{"v":"ds_short"},{"v":"ignored_short"}]},
			{"f":[{"v":null},{"v":"ignored_null_ds"},{"v":"BASE TABLE"},{"v":"1"}]}
		]
	}`)

	resp, err := decodeAndCheckInfoSchemaResponse(raw)
	require.NoError(t, err)

	got := appendInfoSchemaRows(nil, "p-decode", resp.Rows)
	require.Len(t, got, 4)

	assert.Equal(t, "ds_escaped", got[0].Ref.Dataset)
	assert.Equal(t, `café_"q"`, got[0].Ref.Table)
	assert.Equal(t, TableTypeTable, got[0].Type)
	assert.Equal(t, int64(1780311600000000), got[0].CreationTime.UnixMicro())

	assert.Equal(t, "2026", got[1].Ref.Table, "numeric string table name must decode back to string")
	assert.Equal(t, TableTypeView, got[1].Type)
	assert.Equal(t, int64(1780311600000000), got[1].CreationTime.UnixMicro())

	assert.Equal(t, "t_null", got[2].Ref.Table)
	assert.Equal(t, TableTypeExternal, got[2].Type)
	assert.True(t, got[2].CreationTime.IsZero(), "null created_us must leave CreationTime zero")

	assert.Equal(t, "t_sci", got[3].Ref.Table)
	assert.Equal(t, TableTypeMaterializedView, got[3].Type)
	assert.Equal(t, int64(1780311600000000), got[3].CreationTime.UnixMicro())

	// 2. Verify 64-row multi-value INSERT batching across boundary counts (0, 1, 63, 64, 65, 128, 129, 501).
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	for _, count := range []int{0, 1, 63, 64, 65, 128, 129, 501} {
		dsName := fmt.Sprintf("ds_batch_%d", count)
		tables := make([]TableSummary, count)
		for i := range count {
			tables[i] = TableSummary{
				Ref:  TableRef{Project: "p-batch", Dataset: dsName, Table: fmt.Sprintf("tbl_%04d", i)},
				Type: TableTypeTable,
			}
		}
		store.disk.putTableList("p-batch", dsName, tables, now)

		db, release, acqErr := store.disk.acquireDB(false)
		require.NoError(t, acqErr)
		var rowCnt, entryCnt int
		require.NoError(t, db.QueryRowContext(
			t.Context(),
			`SELECT COUNT(*) FROM table_list_entry_cache WHERE project_lower = 'p-batch' AND dataset_lower = ?`,
			dsName,
		).Scan(&rowCnt))
		require.NoError(t, db.QueryRowContext(
			t.Context(),
			`SELECT entry_count FROM table_list_cache WHERE project_lower = 'p-batch' AND dataset_lower = ?`,
			dsName,
		).Scan(&entryCnt))
		release()

		assert.Equal(t, count, rowCnt, "table_list_entry_cache row count mismatch for batch size %d", count)
		assert.Equal(t, count, entryCnt, "table_list_cache.entry_count mismatch for batch size %d", count)
	}

	// Verify dataset_list_entry_cache multi-value batching across 129 datasets (2x64 + 1 remainder).
	datasets := make([]DatasetSummary, 129)
	for i := range datasets {
		datasets[i] = DatasetSummary{
			Ref:      DatasetRef{Project: "p-ds-batch", Dataset: fmt.Sprintf("ds_%03d", i)},
			Location: "US",
			Type:     "DEFAULT",
		}
	}
	store.disk.putDatasetListSummaries("p-ds-batch", datasets, false, now)

	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	var dsRowCnt int
	require.NoError(t, db.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM dataset_list_entry_cache WHERE project_lower = 'p-ds-batch'`,
	).Scan(&dsRowCnt))
	release()
	assert.Equal(t, 129, dsRowCnt)
}
