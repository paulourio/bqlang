package analysis_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

// TestInlineUniquePrefixAndUnreferencedCTE checks ghost text for the one
// completion item a typed word can only become, and for the one CTE the
// final query has not read yet, each with the controls that rule it out.
func TestInlineUniquePrefixAndUnreferencedCTE(t *testing.T) {
	eng := newBoilerplateEngine(t)

	for _, tc := range []struct {
		name, doc string
		want      []string
	}{
		{"unique column", "SELECT id FROM orders WHERE custo|", []string{"mer_id"}},
		{"unique function", "SELECT APPROX_COUNT_DI|", []string{"STINCT"}},
		{"lower-case typing follows its case", "SELECT approx_count_di|", []string{"stinct"}},
		{"mixed-case typing cannot be completed by inserting", "SELECT Approx_Count_Di|", nil},
		{"several candidates", "SELECT APPROX_|", nil},
		{"one letter", "SELECT id FROM orders WHERE c|", nil},
		{"already the whole word", "SELECT id FROM orders WHERE amount|", nil},
		{"table paths are not listed inline", "SELECT * FROM staging_ord|", nil},

		{"the one unreferenced CTE", "WITH a AS (SELECT 1 AS x), b AS (SELECT x FROM a)\nSELECT * FROM |", []string{"b"}},
		{"two unreferenced CTEs", "WITH a AS (SELECT 1 AS x), b AS (SELECT 2 AS y)\nSELECT * FROM |", nil},
		{"every CTE referenced", "WITH a AS (SELECT 1 AS x)\nSELECT (SELECT x FROM a) AS v FROM |", nil},
	} {
		got := inlineAt(t, eng, nil, tc.doc)
		if tc.want == nil {
			assert.Empty(t, got, tc.name)

			continue
		}

		assert.Equal(t, tc.want, got, tc.name)
	}
}

// TestInlineUniqueTableNameFromCachedListing checks that ghost text
// completes a table name only once the cache lists every table of its
// dataset, and that the inline request itself never lists anything.
func TestInlineUniqueTableNameFromCachedListing(t *testing.T) {
	var listCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/bigquery-public-data/datasets/samples/tables":
			listCalls.Add(1)
			_, _ = w.Write([]byte(`{"tables": [
				{"tableReference": {"projectId": "bigquery-public-data", "datasetId": "samples", "tableId": "shakespeare"}, "type": "TABLE"},
				{"tableReference": {"projectId": "bigquery-public-data", "datasetId": "samples", "tableId": "natality"}, "type": "TABLE"},
				{"tableReference": {"projectId": "bigquery-public-data", "datasetId": "samples", "tableId": "natural_events"}, "type": "TABLE"}
			]}`))
		case "/projects/bigquery-public-data/datasets":
			listCalls.Add(1)
			_, _ = w.Write([]byte(`{"datasets": [{"datasetReference": {"projectId": "bigquery-public-data", "datasetId": "samples"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "my-proj"
	opts.DefaultDataset = "analytics"
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()

	store, err := catalog.NewStore(opts, catalog.WithRestClient(catalog.NewRestClient(
		catalog.WithBaseURL(srv.URL),
		catalog.WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
	)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	const doc = "SELECT 1 FROM `bigquery-public-data`.samples.sha|"

	before := listCalls.Load()
	assert.Empty(t, inlineAt(t, eng, nil, doc), "no listing cached yet")
	assert.Equal(t, before, listCalls.Load(), "inline completion lists nothing")

	// A regular completion lists the dataset's tables and caches them.
	sql := strings.Replace(doc, "|", "", 1)
	eng.OpenDocument("file:///listing.sql", sql, 1, nil)
	_, err = eng.Complete(t.Context(), "file:///listing.sql", utf16PosAfter(t, sql, ".sha"))
	require.NoError(t, err)
	require.True(t, store.TableListCached("bigquery-public-data", "samples"))

	before = listCalls.Load()
	assert.Equal(t, []string{"kespeare"}, inlineAt(t, eng, nil, doc))
	assert.Empty(t, inlineAt(t, eng, nil, "SELECT 1 FROM `bigquery-public-data`.samples.nat|"), "two tables start with nat")
	assert.Equal(t, before, listCalls.Load(), "inline completion lists nothing")
}
