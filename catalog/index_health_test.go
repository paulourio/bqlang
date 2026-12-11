package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

type healthLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *healthLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.Write(p)
}

func (l *healthLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.String()
}

// healthStore serves tables.list for project p: each dataset name picks
// the reply (see the switch), and tokenErr makes the token provider fail.
func healthStore(t *testing.T) (*Store, *healthLog, *atomic.Bool) {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/projects/p/datasets/denied/tables":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Access Denied: Dataset p:denied: Permission bigquery.tables.list denied","errors":[{"reason":"accessDenied"}]}}`))
		case "/projects/p/datasets/vpc/tables":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Request is prohibited by organization's policy","errors":[{"reason":"vpcServiceControls"}]}}`))
		case "/projects/p/datasets/gone/tables":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Not found: Dataset p:gone"}}`))
		case "/projects/p/datasets/unlinked/tables":
			// BigQuery's reply for bigquery-public-data.gretel_synthetic_text_to_sql
			// (recorded 2026-12-11), renamed into project p.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Linked dataset p:unlinked is unlinked.","errors":[{"message":"Linked dataset p:unlinked is unlinked.","domain":"global","reason":"invalid"}],"status":"INVALID_ARGUMENT"}}`))
		case "/projects/p/datasets/badreq/tables":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Bad request","errors":[{"reason":"badRequest"}],"status":"INVALID_ARGUMENT"}}`))
		case "/projects/p/datasets/broken/tables":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":500,"message":"Backend error"}}`))
		case "/projects/p/datasets/unauth/tables":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"Request had invalid authentication credentials"}}`))
		case "/projects/p/datasets/limited/tables":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Too many requests"}}`))
		case "/projects/p/datasets/good/tables":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tables": []map[string]any{
					{"tableReference": map[string]string{"projectId": "p", "datasetId": "good", "tableId": "t1"}, "type": "TABLE"},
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

	log := &healthLog{}
	tokenErr := &atomic.Bool{}
	clock := &testClock{now: time.Date(2030, 7, 1, 12, 0, 0, 0, time.UTC)}

	store, err := NewStore(
		opts,
		WithClock(clock.Now),
		WithLogger(slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))),
		WithIndexConfig(IndexConfig{Enabled: true, MaxRequestsPerSecond: 1000}),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) {
				if tokenErr.Load() {
					return "", errors.New("no credentials")
				}

				return "", nil
			}),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	return store, log, tokenErr
}

// A refused scope (403, VPC-SC, a dataset gone, an unlinked linked
// dataset) is logged and skipped,
// and leaves the index healthy; another failure is the status's error
// until a later request succeeds.
func TestIndexHealthScopeRefusalsStayHealthy(t *testing.T) {
	t.Parallel()

	store, log, _ := healthStore(t)
	cfg := store.currentIndexConfig()

	refresh := func(ds string) {
		t.Helper()
		store.indexer.refreshDatasetTables(t.Context(), cfg, "p", ds, true)
	}

	for _, ds := range []string{"denied", "vpc", "gone", "unlinked"} {
		refresh(ds)
		st := store.CatalogIndexStatus()
		assert.Empty(t, st.LastError, "a refusal of %s must not degrade the index", ds)
		assert.Contains(t, log.String(), "tables of p."+ds, "the refusal of %s must be logged", ds)
	}

	assert.Contains(t, log.String(), "catalog index: skipped")
	assert.NotContains(t, log.String(), "level=WARN", "refusals log at INFO")

	// The access denial still tombstones the dataset, as before.
	row, ok := store.disk.getIndexMeta("dataset", "", "p", "denied")
	require.True(t, ok)
	assert.Equal(t, "forbidden", row.Status)

	// So does an unlinked dataset: its state lasts, so it is not retried
	// on every pass.
	row, ok = store.disk.getIndexMeta("dataset", "", "p", "unlinked")
	require.True(t, ok)
	assert.Equal(t, "forbidden", row.Status)
	assert.Contains(t, row.Reason, "is unlinked")

	// Control: an HTTP 400 for another reason is still an error.
	refresh("badreq")
	assert.Contains(t, store.CatalogIndexStatus().LastError, "Bad request")
	refresh("good")
	require.Empty(t, store.CatalogIndexStatus().LastError)

	// Control: a server error is a real problem, named with its scope.
	refresh("broken")
	st := store.CatalogIndexStatus()
	assert.Contains(t, st.LastError, "Backend error")
	assert.Equal(t, "tables of p.broken", st.LastErrorScope)
	assert.False(t, st.LastErrorAt.IsZero())
	assert.Contains(t, log.String(), "level=WARN msg=\"catalog index: request failed\"")

	// A refusal after it does not hide it.
	refresh("denied")
	assert.NotEmpty(t, store.CatalogIndexStatus().LastError)

	// A request that works clears it.
	refresh("good")
	st = store.CatalogIndexStatus()
	assert.Empty(t, st.LastError)
	assert.Empty(t, st.LastErrorScope)
	assert.True(t, st.LastErrorAt.IsZero())
}

// Credentials that fail (HTTP 401, no token) are an error, not a denial:
// the status shows them and no scope is tombstoned for a day.
func TestIndexHealthFailedCredentialsAreNotTombstoned(t *testing.T) {
	t.Parallel()

	store, _, tokenErr := healthStore(t)
	cfg := store.currentIndexConfig()

	store.indexer.refreshDatasetTables(t.Context(), cfg, "p", "unauth", true)
	assert.Contains(t, store.CatalogIndexStatus().LastError, "invalid authentication credentials")

	_, tomb := store.disk.getIndexMeta("dataset", "", "p", "unauth")
	assert.False(t, tomb, "an HTTP 401 must not tombstone the dataset")

	tokenErr.Store(true)
	store.indexer.refreshDatasetTables(t.Context(), cfg, "p", "good", true)
	assert.Contains(t, store.CatalogIndexStatus().LastError, "no credentials")

	_, tomb = store.disk.getIndexMeta("dataset", "", "p", "good")
	assert.False(t, tomb, "a token failure must not tombstone the dataset")

	// ResetIndexState (Re-index) clears the error too.
	store.ResetIndexState("")
	assert.Empty(t, store.CatalogIndexStatus().LastError)
}

// A rate limit is its own state and ends by itself; it is no error.
func TestIndexHealthRateLimitIsNotAnError(t *testing.T) {
	t.Parallel()

	store, log, _ := healthStore(t)
	cfg := store.currentIndexConfig()

	store.indexer.refreshDatasetTables(t.Context(), cfg, "p", "limited", true)

	st := store.CatalogIndexStatus()
	assert.True(t, st.RateLimited)
	assert.Empty(t, st.LastError)
	assert.Contains(t, log.String(), "catalog index: rate limited")
}

func TestIsScopeRefusalClassifiesQueryErrors(t *testing.T) {
	t.Parallel()

	denied := classifyQueryResponseErrors([]bqQueryErrorProto{{Reason: "accessDenied", Message: "Access Denied: Table p:region-us.INFORMATION_SCHEMA.COLUMNS"}})
	assert.True(t, isScopeRefusal(denied))
	assert.True(t, isAccessDenied(denied))
	require.ErrorIs(t, denied, ErrUnauthorized)

	limit := classifyQueryResponseErrors([]bqQueryErrorProto{{Reason: "bytesBilledLimitExceeded", Message: "Query exceeded limit for bytes billed"}})
	assert.True(t, isScopeRefusal(limit))

	backend := classifyQueryResponseErrors([]bqQueryErrorProto{{Reason: "backendError", Message: "Backend error"}})
	assert.False(t, isScopeRefusal(backend))

	assert.False(t, isScopeRefusal(mapHTTPStatus(http.StatusUnauthorized, nil)))
	assert.False(t, isAccessDenied(mapHTTPStatus(http.StatusUnauthorized, nil)))
	assert.True(t, isScopeRefusal(mapHTTPStatus(http.StatusForbidden, nil)))

	unlinked := mapHTTPStatus(http.StatusBadRequest, []byte(`{"error":{"code":400,"message":"Linked dataset p:ds is unlinked.","errors":[{"domain":"global","reason":"invalid"}]}}`))
	assert.True(t, isScopeRefusal(unlinked))
	require.ErrorIs(t, unlinked, ErrAPIError)
	assert.Contains(t, unlinked.Error(), "Linked dataset p:ds is unlinked.")

	assert.False(t, isScopeRefusal(mapHTTPStatus(http.StatusBadRequest, []byte(`{"error":{"code":400,"message":"x","errors":[{"reason":"badRequest"}]}}`))))
	assert.False(t, isScopeRefusal(mapHTTPStatus(http.StatusBadRequest, nil)))
}

func TestCapErrorSnippetCutsAtRuneBoundary(t *testing.T) {
	t.Parallel()

	under := strings.Repeat("é", maxErrorSnippetBytes/2) // exactly the cap
	assert.Equal(t, under, capErrorSnippet(under))

	over := "x" + under // the cap falls inside the last é
	got := capErrorSnippet(over)
	assert.True(t, utf8.ValidString(got))
	assert.Len(t, got, maxErrorSnippetBytes-1)
}
