package analysis_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

// pcaEngine returns an engine over a users table whose store fetches the
// PCA model analytics.emb, two components on user_id, in the shape
// models.get returned on 2026-11-29, and the k-means model analytics.seg.
func pcaEngine(t *testing.T) (*analysis.Engine, *catalog.Store) {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/projects/my-proj/datasets/analytics/models/emb":
			_, _ = w.Write([]byte(`{"modelReference": {"projectId": "my-proj", "datasetId": "analytics", "modelId": "emb"}, "modelType": "PCA", "trainingRuns": [{"trainingOptions": {"numPrincipalComponents": "2", "scaleFeatures": true, "pcaSolver": "FULL"}, "results": [{"index": 0, "principalComponentInfos": [{"principalComponentId": "0", "explainedVarianceRatio": 0.5}, {"principalComponentId": "1", "explainedVarianceRatio": 0.5}]}]}], "featureColumns": [{"name": "user_id", "type": {"typeKind": "INT64"}}]}`))
		case "/projects/my-proj/datasets/analytics/models/seg":
			_, _ = w.Write([]byte(`{"modelReference": {"projectId": "my-proj", "datasetId": "analytics", "modelId": "seg"}, "modelType": "KMEANS", "featureColumns": [{"name": "user_id", "type": {"typeKind": "INT64"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error": {"code": 404, "message": "Not found"}}`))
		}
	}))
	t.Cleanup(srv.Close)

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

	return eng, store
}

func pcaSemantic(t *testing.T, eng *analysis.Engine, uri, sql string) []string {
	t.Helper()

	eng.OpenDocument(uri, sql, 1, nil)
	diags, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)

	return semanticMessages(diags)
}

// TestPredictTypesAFetchedPCAModel checks ML.PREDICT on a PCA model that
// models.get describes: principal_component_<i> columns, one per component,
// then the input without the model's features unless the call keeps them.
func TestPredictTypesAFetchedPCAModel(t *testing.T) {
	eng, store := pcaEngine(t)

	for _, name := range []string{"emb", "seg"} {
		ref := catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: name}
		_, ok := store.WaitForModel(t.Context(), ref, 10*time.Second)
		require.True(t, ok, "the store fetches %s", name)
	}

	for _, c := range []struct{ name, sql, want string }{
		{"valid", "SELECT principal_component_1 + principal_component_2 AS s, country FROM ML.PREDICT(MODEL analytics.emb, TABLE users)", ""},
		{"misspelling after a component", "SELECT principal_component_2, contry FROM ML.PREDICT(MODEL analytics.emb, TABLE users)", "Unrecognized name: contry"},
		{"a component the model lacks", "SELECT principal_component_3 FROM ML.PREDICT(MODEL analytics.emb, TABLE users)", "Unrecognized name: principal_component_3"},
		{"a feature leaves the output", "SELECT user_id FROM ML.PREDICT(MODEL analytics.emb, TABLE users)", "Unrecognized name: user_id"},
		{"a feature kept", "SELECT principal_component_1, user_id FROM ML.PREDICT(MODEL analytics.emb, TABLE users, STRUCT(TRUE AS keep_original_columns))", ""},
		{"a feature not kept", "SELECT user_id FROM ML.PREDICT(MODEL analytics.emb, TABLE users, STRUCT(FALSE AS keep_original_columns))", "Unrecognized name: user_id"},
		// A typed k-means output has no predicted_* column; BigQuery
		// rejects the setting on this model, so the output stays
		// approximated and lets the name pass.
		{"keep_original_columns on k-means", "SELECT predicted_x FROM ML.PREDICT(MODEL analytics.seg, TABLE users, STRUCT(TRUE AS keep_original_columns))", ""},
		{"k-means control", "SELECT predicted_x FROM ML.PREDICT(MODEL analytics.seg, TABLE users)", "Unrecognized name: predicted_x"},
	} {
		got := pcaSemantic(t, eng, "file:///"+c.name+".sql", c.sql)
		if c.want == "" {
			assert.Empty(t, got, c.name)

			continue
		}

		if assert.Len(t, got, 1, c.name) {
			assert.Contains(t, got[0], c.want, c.name)
		}
	}
}

// TestPredictTypesAScriptPCAModel checks ML.PREDICT on a PCA model the
// script trains: num_principal_components gives the components and the
// training query the features.
func TestPredictTypesAScriptPCAModel(t *testing.T) {
	eng, _ := pcaEngine(t)

	const train = "CREATE OR REPLACE MODEL analytics.emb3 OPTIONS (model_type = 'PCA', num_principal_components = 2) AS SELECT user_id FROM users;\n"

	for _, c := range []struct{ name, sql, want string }{
		{"valid", train + "SELECT principal_component_2, country FROM ML.PREDICT(MODEL analytics.emb3, TABLE users);", ""},
		{"misspelling after a component", train + "SELECT principal_component_1, contry FROM ML.PREDICT(MODEL analytics.emb3, TABLE users);", "Unrecognized name: contry"},
		{"a feature leaves the output", train + "SELECT principal_component_1, user_id FROM ML.PREDICT(MODEL analytics.emb3, TABLE users);", "Unrecognized name: user_id"},
		{"a feature kept", train + "SELECT user_id FROM ML.PREDICT(MODEL analytics.emb3, (SELECT user_id, country FROM users), STRUCT(TRUE AS keep_original_columns));", ""},
		// ML.PREDICT drops a TRANSFORM clause's inputs, which the resolved
		// statement does not list, and training decides the component count
		// of a variance ratio, so these stay approximated and let
		// principal_component_* names pass.
		{
			"a TRANSFORM clause",
			"CREATE OR REPLACE MODEL analytics.emb4 TRANSFORM (user_id) OPTIONS (model_type = 'PCA', num_principal_components = 2) AS SELECT user_id FROM users;\n" +
				"SELECT principal_component_1 FROM ML.PREDICT(MODEL analytics.emb4, TABLE users);", "",
		},
		{
			"a variance ratio",
			"CREATE OR REPLACE MODEL analytics.emb5 OPTIONS (model_type = 'PCA', pca_explained_variance_ratio = 0.9) AS SELECT user_id FROM users;\n" +
				"SELECT principal_component_1 FROM ML.PREDICT(MODEL analytics.emb5, TABLE users);", "",
		},
		{"control: a typed model", train + "SELECT predicted_x FROM ML.PREDICT(MODEL analytics.emb3, TABLE users);", "Unrecognized name: predicted_x"},
	} {
		got := pcaSemantic(t, eng, "file:///script_"+c.name+".sql", c.sql)
		if c.want == "" {
			assert.Empty(t, got, c.name)

			continue
		}

		if assert.Len(t, got, 1, c.name) {
			assert.Contains(t, got[0], c.want, c.name)
		}
	}
}

// TestScriptPCAModelAcrossEdits checks that changing a script model's
// component count re-types the unchanged ML.PREDICT statement after it.
func TestScriptPCAModelAcrossEdits(t *testing.T) {
	eng, _ := pcaEngine(t)

	const uri = "file:///pca_edits.sql"

	model := func(n string) string {
		return "CREATE OR REPLACE MODEL analytics.emb3 OPTIONS (model_type = 'PCA', num_principal_components = " + n + ") AS SELECT user_id FROM users;\n" +
			"SELECT principal_component_3 FROM ML.PREDICT(MODEL analytics.emb3, TABLE users);\n"
	}

	got := pcaSemantic(t, eng, uri, model("2"))
	require.Len(t, got, 1)
	assert.Contains(t, got[0], "Unrecognized name: principal_component_3")

	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: model("3")}}))
	diags, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)
	assert.Empty(t, semanticMessages(diags), "three components")
}
