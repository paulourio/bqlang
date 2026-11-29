package analysis_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

// TestPredictTypesAFetchedModel checks ML.PREDICT on a model the script does
// not train: until models.get answers, its predicted_* columns keep their
// approximation, so a misspelling after one stays hidden; once the store has
// the model and the engine hears of it, the output is exact and the
// misspelling is reported. The model response is one BigQuery returned for
// a LOGISTIC_REG model on a STRING label.
func TestPredictTypesAFetchedModel(t *testing.T) {
	// The server holds the model until released, so the first analysis
	// runs before the fetch completes.
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/projects/my-proj/datasets/analytics/models/churn" {
			<-release
			_, _ = w.Write([]byte(`{"modelReference": {"projectId": "my-proj", "datasetId": "analytics", "modelId": "churn"}, "modelType": "LOGISTIC_REGRESSION", "labelColumns": [{"name": "predicted_str_label", "type": {"typeKind": "STRING"}}]}`))

			return
		}

		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error": {"code": 404, "message": "Not found"}}`))
	}))
	t.Cleanup(srv.Close)

	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject, opts.DefaultDataset = "my-proj", "analytics"
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()

	store, err := catalog.NewStore(opts, catalog.WithRestClient(catalog.NewRestClient(
		catalog.WithBaseURL(srv.URL),
		catalog.WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
	)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "users"},
		Type:   catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{{Name: "user_id", Type: "INT64"}, {Name: "country", Type: "STRING"}},
	})

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	fetched := make(chan catalog.TableRef, 4)
	t.Cleanup(store.Subscribe(func(ref catalog.TableRef) {
		eng.InvalidateCatalog(ref)
		fetched <- ref
	}))

	semantic := func(uri, sql string) []string {
		eng.OpenDocument(uri, sql, 1, nil)
		diags, err := eng.Diagnostics(t.Context(), uri)
		require.NoError(t, err)

		var out []string
		for _, d := range diags {
			if d.Code == "semantic" {
				out = append(out, d.Message)
			}
		}

		return out
	}

	const typo = "file:///typo.sql"
	const valid = "file:///valid.sql"
	typoSQL := "SELECT predicted_str_label, contry FROM ML.PREDICT(MODEL analytics.churn, TABLE users)"
	validSQL := "SELECT predicted_str_label, predicted_str_label_probs[OFFSET(0)].prob, country FROM ML.PREDICT(MODEL analytics.churn, TABLE users)"

	assert.Empty(t, semantic(typo, typoSQL), "before the fetch the approximation hides the misspelling")
	releaseOnce.Do(func() { close(release) })

	select {
	case ref := <-fetched:
		assert.Equal(t, "my-proj.analytics.churn", ref.FullName())
	case <-time.After(10 * time.Second):
		t.Fatal("the model was not fetched")
	}

	got := semantic(typo, typoSQL)
	require.Len(t, got, 1)
	assert.Contains(t, got[0], "Unrecognized name: contry")
	assert.Empty(t, semantic(valid, validSQL), "the fetched model's columns resolve with their types")

	// A backticked path is one identifier with dots in it, as users often
	// write a model's full name.
	quoted := "SELECT predicted_str_label, contry FROM ML.PREDICT(MODEL `my-proj.analytics.churn`, TABLE users)"
	got = semantic("file:///quoted.sql", quoted)
	require.Len(t, got, 1, "the backticked model is the fetched one")
	assert.Contains(t, got[0], "Unrecognized name: contry")
}
