package catalog

import (
	"context"
	"encoding/json"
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

// refreshFake is a BigQuery stand-in for RefreshInformationSchema: one
// project with a US dataset that INFORMATION_SCHEMA answers, a US dataset
// that is LINKED (not answered, so listed), and an EU native dataset.
type refreshFake struct {
	mu        sync.Mutex
	isLocs    []string       // location of each INFORMATION_SCHEMA query, in order
	listed    map[string]int // tables.list calls per dataset
	srv       *httptest.Server
	timestamp int64
}

func newRefreshFake(t *testing.T) *refreshFake {
	t.Helper()

	f := &refreshFake{listed: map[string]int{}, timestamp: time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC).UnixMicro()}

	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/bill-proj/datasets":
			// The billing project is an active project too; it has no datasets here.
			_, _ = w.Write([]byte(`{"datasets":[]}`))

		case r.Method == http.MethodGet && r.URL.Path == "/projects/corp-prod/datasets":
			_, _ = w.Write([]byte(`{"datasets":[
				{"datasetReference":{"projectId":"corp-prod","datasetId":"ds_us1"},"location":"US","type":"DEFAULT"},
				{"datasetReference":{"projectId":"corp-prod","datasetId":"ds_us2"},"location":"US","type":"LINKED"},
				{"datasetReference":{"projectId":"corp-prod","datasetId":"ds_eu1"},"location":"EU","type":"DEFAULT"}
			]}`))

		case isInfoSchemaColumnsRequest(r):
			writeEmptyColumnsResponse(w)

		case r.Method == http.MethodPost && r.URL.Path == "/projects/bill-proj/queries":
			var req bqInfoSchemaQueryRequest
			_ = json.NewDecoder(r.Body).Decode(&req)

			f.mu.Lock()
			f.isLocs = append(f.isLocs, strings.ToUpper(req.Location))
			f.mu.Unlock()

			if strings.EqualFold(req.Location, "US") {
				_, _ = fmt.Fprintf(w, `{"jobComplete":true,"jobReference":{"projectId":"bill-proj","jobId":"j-us","location":"US"},"rows":[
					{"f":[{"v":"ds_us1"},{"v":"t1"},{"v":"VIEW"},{"v":"%d"}]},
					{"f":[{"v":"ds_us1"},{"v":"t2"},{"v":"BASE TABLE"},{"v":"%d"}]}
				]}`, f.timestamp, f.timestamp)

				return
			}

			_, _ = w.Write([]byte(`{"jobComplete":true,"jobReference":{"projectId":"bill-proj","jobId":"j-eu","location":"EU"},"rows":[]}`))

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/corp-prod/datasets/") && strings.HasSuffix(r.URL.Path, "/tables"):
			ds := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/projects/corp-prod/datasets/"), "/tables")

			f.mu.Lock()
			f.listed[ds]++
			f.mu.Unlock()

			_, _ = fmt.Fprintf(w, `{"tables":[{"tableReference":{"projectId":"corp-prod","datasetId":%q,"tableId":"linked_tbl"},"type":"TABLE"}]}`, ds)

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)

	return f
}

// refreshStore is a store on the fake with the background index off: the
// refresh must work without it.
func refreshStore(t *testing.T, f *refreshFake, billing string) *Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = billing != ""
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 86400
	opts.DefaultProject = billing

	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	store, err := NewStore(
		opts,
		WithClock(func() time.Time { return now }),
		WithIndexConfig(IndexConfig{
			Enabled:                 false,
			BillingProject:          "bill-proj",
			PriorityProjects:        []string{"corp-prod"},
			InfoSchemaMaxPerDataset: 100,
			InfoSchemaMaxTotalRows:  50_000,
			MaxConcurrency:          2,
			MaxRequestsPerSecond:    1000,
		}),
		WithRestClient(NewRestClient(
			WithBaseURL(f.srv.URL),
			WithHTTPClient(f.srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	return store
}

// One location loads only that location: one query, the answered dataset
// from INFORMATION_SCHEMA, the LINKED one listed, the EU dataset untouched.
func TestRefreshInformationSchemaOneLocation(t *testing.T) {
	t.Parallel()

	f := newRefreshFake(t)
	store := refreshStore(t, f, "bill-proj")

	out, err := store.RefreshInformationSchema(context.Background(), []string{"us"})
	require.NoError(t, err)

	assert.Equal(t, InfoSchemaRefresh{Queries: 1, Datasets: 1, Listed: 1}, out)
	assert.Equal(t, []string{"US"}, f.isLocs)
	assert.Equal(t, 1, f.listed["ds_us2"])
	assert.Zero(t, f.listed["ds_us1"], "answered dataset must not be listed one by one")
	assert.Zero(t, f.listed["ds_eu1"], "a location not asked for must not be touched")

	res := store.SearchCached(SearchRequest{Query: "t1"})
	require.NotEmpty(t, res.Hits)

	var found bool
	for _, h := range res.Hits {
		if h.Name == "t1" && h.TableType == TableTypeView {
			found = true
		}
	}

	assert.True(t, found, "view t1 from INFORMATION_SCHEMA must be searchable: %+v", res.Hits)
}

// No locations means every location the datasets have: one query each.
func TestRefreshInformationSchemaEveryLocation(t *testing.T) {
	t.Parallel()

	f := newRefreshFake(t)
	store := refreshStore(t, f, "bill-proj")

	out, err := store.RefreshInformationSchema(context.Background(), nil)
	require.NoError(t, err)

	// The native empty EU dataset is answered by INFORMATION_SCHEMA (no
	// rows, not truncated), so it counts as answered; only the LINKED one is listed.
	assert.Equal(t, InfoSchemaRefresh{Queries: 2, Datasets: 2, Listed: 1}, out)
	assert.ElementsMatch(t, []string{"US", "EU"}, f.isLocs)
	assert.Equal(t, 1, f.listed["ds_us2"])
	assert.Zero(t, f.listed["ds_eu1"], "native empty dataset must not be listed")
}

// Without the BigQuery API or a billing project nothing runs.
func TestRefreshInformationSchemaOffline(t *testing.T) {
	t.Parallel()

	f := newRefreshFake(t)
	store := refreshStore(t, f, "")

	_, err := store.RefreshInformationSchema(context.Background(), nil)
	require.ErrorIs(t, err, ErrInfoSchemaRefreshOffline)
	assert.Empty(t, f.isLocs)
}
