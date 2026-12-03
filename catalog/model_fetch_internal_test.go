package catalog

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

// models.get responses BigQuery returned on 2026-11-29 for models trained
// on literal rows, trimmed to the fields ModelMeta reads and with the
// reference renamed.
const (
	logregModelJSON = `{"modelReference": {"projectId": "my-proj", "datasetId": "analytics", "modelId": "churn"}, "modelType": "LOGISTIC_REGRESSION", "labelColumns": [{"name": "predicted_str_label", "type": {"typeKind": "STRING"}}], "featureColumns": [{"name": "x", "type": {"typeKind": "INT64"}}, {"name": "y", "type": {"typeKind": "FLOAT64"}}]}`
	linregModelJSON = `{"modelReference": {"projectId": "my-proj", "datasetId": "analytics", "modelId": "reg"}, "modelType": "LINEAR_REGRESSION", "labelColumns": [{"name": "predicted_num_label", "type": {"typeKind": "FLOAT64"}}]}`
	kmeansModelJSON = `{"modelReference": {"projectId": "my-proj", "datasetId": "analytics", "modelId": "seg"}, "modelType": "KMEANS"}`
	// A PCA model with pca_explained_variance_ratio = 0.9 on x, y and
	// str_label, which kept 3 components.
	pcaModelJSON = `{"modelReference": {"projectId": "my-proj", "datasetId": "analytics", "modelId": "emb"}, "modelType": "PCA", "trainingRuns": [{"trainingOptions": {"pcaExplainedVarianceRatio": 0.9, "scaleFeatures": true, "pcaSolver": "FULL"}, "results": [{"index": 0, "durationMs": "2241", "principalComponentInfos": [{"principalComponentId": "0", "explainedVariance": 1.429525676403004, "explainedVarianceRatio": 0.4710936888146265, "cumulativeExplainedVarianceRatio": 0.4710936888146265}, {"principalComponentId": "1", "explainedVariance": 0.9999999999999997, "explainedVarianceRatio": 0.32954545454545453, "cumulativeExplainedVarianceRatio": 0.800639143360081}, {"principalComponentId": "2", "explainedVariance": 0.5172413793103448, "explainedVarianceRatio": 0.1704545454545455, "cumulativeExplainedVarianceRatio": 0.9710936888146265}]}]}], "featureColumns": [{"name": "x", "type": {"typeKind": "INT64"}}, {"name": "y", "type": {"typeKind": "FLOAT64"}}, {"name": "str_label", "type": {"typeKind": "STRING"}}]}`
	// A PCA model with num_principal_components = 2 and TRANSFORM (x, y * 2
	// AS y2): its feature columns are the clause's inputs.
	pcaTransformModelJSON = `{"modelReference": {"projectId": "my-proj", "datasetId": "analytics", "modelId": "emb2"}, "modelType": "PCA", "trainingRuns": [{"trainingOptions": {"numPrincipalComponents": "2", "scaleFeatures": true, "pcaSolver": "FULL"}, "results": [{"index": 0, "durationMs": "2471", "principalComponentInfos": [{"principalComponentId": "0", "explainedVariance": 1, "explainedVarianceRatio": 0.5000000000000001, "cumulativeExplainedVarianceRatio": 0.5000000000000001}, {"principalComponentId": "1", "explainedVariance": 0.9999999999999997, "explainedVarianceRatio": 0.49999999999999994, "cumulativeExplainedVarianceRatio": 1}]}]}], "featureColumns": [{"name": "y", "type": {"typeKind": "FLOAT64"}}, {"name": "x", "type": {"typeKind": "INT64"}}], "transformColumns": [{"name": "x", "type": {"typeKind": "INT64"}, "transformSql": "x"}, {"name": "y2", "type": {"typeKind": "FLOAT64"}, "transformSql": "y * 2"}]}`
)

func TestDecodeModelJSONFromBigQuery(t *testing.T) {
	t.Parallel()

	ref := TableRef{Project: "my-proj", Dataset: "analytics", Table: "churn"}
	meta, err := DecodeModelJSON([]byte(logregModelJSON), ref)
	require.NoError(t, err)
	assert.Equal(t, &ModelMeta{
		Ref: ref, ModelType: "LOGISTIC_REGRESSION",
		LabelColumns:   []ColumnMeta{{Name: "predicted_str_label", Type: "STRING"}},
		FeatureColumns: []ColumnMeta{{Name: "x", Type: "INT64"}, {Name: "y", Type: "FLOAT64"}},
	}, meta)

	m, ok := predictModelFromAPI(meta)
	require.True(t, ok)
	assert.Equal(t, []ColumnMeta{
		{Name: "predicted_str_label", Type: "STRING"},
		{Name: "predicted_str_label_probs", Type: "STRUCT", Mode: ModeRepeated, Fields: []ColumnMeta{{Name: "label", Type: "STRING"}, {Name: "prob", Type: "FLOAT64"}}},
		{Name: "x", Type: "INT64"},
	}, predictColumns(m, []ColumnMeta{{Name: "x", Type: "INT64"}}, false))

	reg, err := DecodeModelJSON([]byte(linregModelJSON), ref)
	require.NoError(t, err)
	m, ok = predictModelFromAPI(reg)
	require.True(t, ok)
	assert.Equal(t, []ColumnMeta{{Name: "predicted_num_label", Type: "FLOAT64"}}, predictColumns(m, nil, false))

	km, err := DecodeModelJSON([]byte(kmeansModelJSON), ref)
	require.NoError(t, err)
	m, ok = predictModelFromAPI(km)
	require.True(t, ok)
	assert.Equal(t, "kmeans", m.family)

	_, ok = predictModelFromAPI(&ModelMeta{ModelType: "PCA"})
	assert.False(t, ok, "a PCA model with no training results")

	for _, typ := range []string{"AUTOENCODER", "ARIMA_PLUS", "MATRIX_FACTORIZATION", "TENSORFLOW", "ONNX", "XGBOOST"} {
		_, ok = predictModelFromAPI(&ModelMeta{ModelType: typ, FeatureColumns: []ColumnMeta{{Name: "x", Type: "INT64"}}})
		assert.False(t, ok, "%s: a model type whose output is not typed", typ)
	}
}

// TestPCAPredictColumnsFromBigQuery decodes the models.get responses of PCA
// models and checks ML.PREDICT's output against the dry-run schemas
// BigQuery gave on 2026-11-29 for the input (x, y, str_label, passthrough).
func TestPCAPredictColumnsFromBigQuery(t *testing.T) {
	t.Parallel()

	input := []ColumnMeta{{Name: "x", Type: "INT64"}, {Name: "y", Type: "FLOAT64"}, {Name: "str_label", Type: "STRING"}, {Name: "passthrough", Type: "STRING"}}
	pc := func(i string) ColumnMeta { return ColumnMeta{Name: "principal_component_" + i, Type: "FLOAT64"} }

	meta, err := DecodeModelJSON([]byte(pcaModelJSON), TableRef{Project: "my-proj", Dataset: "analytics", Table: "emb"})
	require.NoError(t, err)
	assert.Equal(t, 3, meta.Components, "one per principalComponentInfos entry of the last result")

	m, ok := predictModelFromAPI(meta)
	require.True(t, ok)
	assert.Equal(t, []ColumnMeta{pc("1"), pc("2"), pc("3"), input[3]}, predictColumns(m, input, false), "the features leave the output")
	assert.Equal(t, append([]ColumnMeta{pc("1"), pc("2"), pc("3")}, input...), predictColumns(m, input, true), "keep_original_columns keeps them")

	meta, err = DecodeModelJSON([]byte(pcaTransformModelJSON), TableRef{Project: "my-proj", Dataset: "analytics", Table: "emb2"})
	require.NoError(t, err)

	m, ok = predictModelFromAPI(meta)
	require.True(t, ok)
	assert.Equal(t, []ColumnMeta{pc("1"), pc("2"), input[2], input[3]}, predictColumns(m, input, false), "the TRANSFORM inputs leave the output")
}

// TestModelCacheBound fills the model cache to its limit, then crosses it:
// a fresh full cache keeps its entries, caches nothing more and warns once,
// and an expired entry makes room again.
func TestModelCacheBound(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}

	var logs bytes.Buffer

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.CacheTTLSeconds = 60

	s, err := NewStore(opts, WithClock(clock.Now), WithLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	put := func(i int) bool {
		ref := TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("m%d", i)}
		meta := &ModelMeta{Ref: ref, ModelType: "KMEANS"}

		s.mu.Lock()
		defer s.mu.Unlock()

		return s.models.putLocked(s, fmt.Sprintf("p.d.m%d", i), ref, meta, clock.Now(), false)
	}

	for i := range maxCachedModels {
		require.True(t, put(i), "control: entry %d at or under the limit", i)
	}

	assert.Empty(t, logs.String(), "no warning at the limit")

	assert.False(t, put(maxCachedModels), "one past the limit")
	assert.False(t, put(maxCachedModels+1))
	assert.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("model metadata cache is full")), "one warning")
	assert.Len(t, s.models.entries, maxCachedModels)

	clock.Advance(2 * time.Minute)
	assert.True(t, put(maxCachedModels+2), "expired entries make room")
	assert.Len(t, s.models.entries, 1)
}

// TestGetModelFetchesOnceAndNotifies checks the lookup path: a miss queues
// one fetch and returns at once, the subscribers hear of the model, the next
// lookup is a hit, and a missing model backs off instead of fetching again.
func TestGetModelFetchesOnceAndNotifies(t *testing.T) {
	t.Parallel()

	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/my-proj/datasets/analytics/models/churn":
			_, _ = w.Write([]byte(logregModelJSON))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error": {"code": 404, "message": "Not found: Model"}}`))
		}
	}))
	defer srv.Close()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = true
	opts.DefaultProject, opts.DefaultDataset = "my-proj", "analytics"

	s, err := NewStore(opts, WithRestClient(NewRestClient(
		WithBaseURL(srv.URL),
		WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
	)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	notified := make(chan TableRef, 4)
	t.Cleanup(s.Subscribe(func(ref TableRef) { notified <- ref }))

	_, ok := s.GetModel(TableRef{Table: "churn"})
	assert.False(t, ok, "a miss returns at once")

	select {
	case ref := <-notified:
		assert.Equal(t, "my-proj.analytics.churn", ref.FullName())
	case <-time.After(5 * time.Second):
		t.Fatal("no notification for the fetched model")
	}

	meta, ok := s.GetModel(TableRef{Dataset: "analytics", Table: "churn"})
	require.True(t, ok)
	assert.Equal(t, "LOGISTIC_REGRESSION", meta.ModelType)
	assert.Equal(t, int64(1), calls.Load(), "the hit makes no request")

	_, ok = s.GetModel(TableRef{Table: "gone"})
	assert.False(t, ok)
	require.Eventually(t, func() bool { return calls.Load() == 2 }, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()

		_, pending := s.models.pending["my-proj.analytics.gone"]

		return !pending
	}, 5*time.Second, 10*time.Millisecond)

	_, ok = s.GetModel(TableRef{Table: "gone"})
	assert.False(t, ok)
	assert.Never(t, func() bool { return calls.Load() > 2 }, 200*time.Millisecond, 20*time.Millisecond, "a missing model backs off")
}
