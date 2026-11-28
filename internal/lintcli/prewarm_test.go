package lintcli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/linter"
)

func TestPrewarmBatchConcurrentAndBacktickedRef(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		fetched = make(map[string]int)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)

		mu.Lock()
		fetched[r.URL.Path]++
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/p1/datasets/d1/tables/t1":
			_, _ = w.Write([]byte(`{"tableReference":{"projectId":"p1","datasetId":"d1","tableId":"t1"},"type":"TABLE","timePartitioning":{"type":"DAY","field":"dt"},"schema":{"fields":[{"name":"dt","type":"DATE","mode":"REQUIRED"}]}}`))
		case "/projects/p2/datasets/d2/tables/t2":
			_, _ = w.Write([]byte(`{"tableReference":{"projectId":"p2","datasetId":"d2","tableId":"t2"},"type":"TABLE","timePartitioning":{"type":"DAY","field":"dt"},"schema":{"fields":[{"name":"dt","type":"DATE","mode":"REQUIRED"}]}}`))
		case "/projects/p1/datasets/d1/tables/t3":
			_, _ = w.Write([]byte(`{"tableReference":{"projectId":"p1","datasetId":"d1","tableId":"t3"},"type":"TABLE","timePartitioning":{"type":"DAY","field":"dt"},"schema":{"fields":[{"name":"dt","type":"DATE","mode":"REQUIRED"}]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	rest := catalog.NewRestClient(
		catalog.WithBaseURL(srv.URL),
		catalog.WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
	)

	lspOpts := bqconfig.DefaultLSPOptions()
	lspOpts.DefaultProject = "p1"
	lspOpts.DefaultDataset = "d1"
	lspOpts.BigQueryAPIEnabled = true
	lspOpts.CacheDir = ""

	store, err := catalog.NewStore(lspOpts, catalog.WithRestClient(rest))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	rm := bqconfig.ResolveModeTrue
	l, err := linter.New(linter.WithStore(store), linter.WithResolve(rm))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	sqlA := "CREATE TEMP TABLE tmp AS WITH cte AS (SELECT 1 AS x) SELECT x FROM cte;\nSELECT * FROM t1 JOIN `p2.d2.t2` ON TRUE JOIN tmp ON TRUE;\n" //nolint:unqueryvet // test fixture
	sqlB := "SELECT * FROM t3;\n"                                                                                                                   //nolint:unqueryvet // test fixture

	pA, err := l.ParseInput(t.Context(), sqlA, linter.CheckOptions{Filename: "a.sql"})
	require.NoError(t, err)
	pB, err := l.ParseInput(t.Context(), sqlB, linter.CheckOptions{Filename: "b.sql"})
	require.NoError(t, err)

	refsA := pA.TableRefs("p1", "d1")
	// CTE and TEMP table must be excluded; backticked `p2.d2.t2` must split into 3 segments.
	assert.Equal(t, []catalog.TableRef{
		{Project: "p1", Dataset: "d1", Table: "t1"},
		{Project: "p2", Dataset: "d2", Table: "t2"},
	}, refsA)

	prewarmBatch(t.Context(), []*prewarmTarget{
		{parsed: pA, store: store, bigQueryAPI: true, defProject: "p1", defDataset: "d1"},
		{parsed: pB, store: store, bigQueryAPI: true, defProject: "p1", defDataset: "d1"},
	}, 2*time.Second)

	mu.Lock()
	assert.Equal(t, 1, fetched["/projects/p1/datasets/d1/tables/t1"])
	assert.Equal(t, 1, fetched["/projects/p2/datasets/d2/tables/t2"])
	assert.Equal(t, 1, fetched["/projects/p1/datasets/d1/tables/t3"])
	assert.Len(t, fetched, 3, "CTE and TEMP table must not trigger API fetches")
	mu.Unlock()

	prepA, err := l.AnalyzeParsed(t.Context(), pA, store)
	require.NoError(t, err)
	diagsA, err := l.CheckPrepared(t.Context(), prepA)
	require.NoError(t, err)

	var codes []string
	for _, d := range diagsA {
		codes = append(codes, d.Code)
	}
	assert.Contains(t, codes, "BQP002")
}

func TestResolveFalsePrewarmNeverCreatesStore(t *testing.T) {
	t.Parallel()

	var creates atomic.Int32
	var out, errBuf strings.Builder
	code := Execute(t.Context(), Options{
		Profile: ProfileStandalone,
		Format:  FormatJSON,
		Paths:   []string{},
		OnStoreCreate: func(_ *bqconfig.LSPOptions) {
			creates.Add(1)
		},
	}, strings.NewReader("SELECT 1\n"), &out, &errBuf)
	assert.Equal(t, 0, code, errBuf.String())
	assert.Equal(t, int32(0), creates.Load())
}
