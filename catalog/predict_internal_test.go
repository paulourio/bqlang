package catalog

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestPredictColumnsMatchBigQuery pins ML.PREDICT's output to the schemas a
// dry run reported on 2026-11-29 (see the comment in predict.go).
func TestPredictColumnsMatchBigQuery(t *testing.T) {
	t.Parallel()

	input := []ColumnMeta{{Name: "x", Type: "INT64"}}

	reg, ok := predictModelFromScript(ScriptRoutine{Kind: RoutineModel, ModelType: "LINEAR_REG", Columns: []ColumnMeta{{Name: "num", Type: "INT64"}}})
	assert.True(t, ok)
	assert.Equal(t, []ColumnMeta{{Name: "predicted_num", Type: "FLOAT64"}, {Name: "x", Type: "INT64"}}, predictColumns(reg, input))

	cls, ok := predictModelFromScript(ScriptRoutine{Kind: RoutineModel, ModelType: "LOGISTIC_REG", Columns: []ColumnMeta{{Name: "lbl", Type: "INT64"}}})
	assert.True(t, ok)
	assert.Equal(t, []ColumnMeta{
		{Name: "predicted_lbl", Type: "INT64"},
		{Name: "predicted_lbl_probs", Type: "STRUCT", Mode: ModeRepeated, Fields: []ColumnMeta{{Name: "label", Type: "INT64"}, {Name: "prob", Type: "FLOAT64"}}},
		{Name: "x", Type: "INT64"},
	}, predictColumns(cls, input))

	km, ok := predictModelFromScript(ScriptRoutine{Kind: RoutineModel, ModelType: "KMEANS"})
	assert.True(t, ok)
	assert.Equal(t, []ColumnMeta{
		{Name: "CENTROID_ID", Type: "INT64"},
		{Name: "NEAREST_CENTROIDS_DISTANCE", Type: "STRUCT", Mode: ModeRepeated, Fields: []ColumnMeta{{Name: "CENTROID_ID", Type: "INT64"}, {Name: "DISTANCE", Type: "FLOAT64"}}},
		{Name: "x", Type: "INT64"},
	}, predictColumns(km, input))

	_, ok = predictModelFromScript(ScriptRoutine{Kind: RoutineModel, ModelType: "PCA"})
	assert.False(t, ok, "a model type whose output is not typed")
}
