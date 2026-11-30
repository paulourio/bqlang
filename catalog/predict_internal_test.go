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
	assert.Equal(t, []ColumnMeta{{Name: "predicted_num", Type: "FLOAT64"}, {Name: "x", Type: "INT64"}}, predictColumns(reg, input, false))

	cls, ok := predictModelFromScript(ScriptRoutine{Kind: RoutineModel, ModelType: "LOGISTIC_REG", Columns: []ColumnMeta{{Name: "lbl", Type: "INT64"}}})
	assert.True(t, ok)
	assert.Equal(t, []ColumnMeta{
		{Name: "predicted_lbl", Type: "INT64"},
		{Name: "predicted_lbl_probs", Type: "STRUCT", Mode: ModeRepeated, Fields: []ColumnMeta{{Name: "label", Type: "INT64"}, {Name: "prob", Type: "FLOAT64"}}},
		{Name: "x", Type: "INT64"},
	}, predictColumns(cls, input, false))

	km, ok := predictModelFromScript(ScriptRoutine{Kind: RoutineModel, ModelType: "KMEANS"})
	assert.True(t, ok)
	assert.Equal(t, []ColumnMeta{
		{Name: "CENTROID_ID", Type: "INT64"},
		{Name: "NEAREST_CENTROIDS_DISTANCE", Type: "STRUCT", Mode: ModeRepeated, Fields: []ColumnMeta{{Name: "CENTROID_ID", Type: "INT64"}, {Name: "DISTANCE", Type: "FLOAT64"}}},
		{Name: "x", Type: "INT64"},
	}, predictColumns(km, input, false))

	pca, ok := predictModelFromScript(ScriptRoutine{Kind: RoutineModel, ModelType: "PCA", Outputs: 2, Columns: []ColumnMeta{{Name: "X", Type: "INT64"}}})
	assert.True(t, ok)
	pcs := []ColumnMeta{{Name: "principal_component_1", Type: "FLOAT64"}, {Name: "principal_component_2", Type: "FLOAT64"}}
	both := []ColumnMeta{{Name: "x", Type: "INT64"}, {Name: "z", Type: "STRING"}}
	assert.Equal(t, append(append([]ColumnMeta(nil), pcs...), both[1]), predictColumns(pca, both, false), "a feature, matched without case, leaves the output")
	assert.Equal(t, append(append([]ColumnMeta(nil), pcs...), both...), predictColumns(pca, both, true))

	_, ok = predictModelFromScript(ScriptRoutine{Kind: RoutineModel, ModelType: "PCA"})
	assert.False(t, ok, "a PCA model whose component count training decides")

	_, ok = predictModelFromScript(ScriptRoutine{Kind: RoutineModel, ModelType: "AUTOENCODER"})
	assert.False(t, ok, "a model type whose output is not typed")
}

// TestKeepOriginalColumnsSetting checks which settings arguments let
// ML.PREDICT's output be typed.
func TestKeepOriginalColumnsSetting(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name            string
		call            TVFCall
		keep, given, ok bool
	}{
		{"no settings", TVFCall{}, false, false, true},
		{"another setting", TVFCall{Settings: map[string]string{"threshold": "0.6"}}, false, false, true},
		{"TRUE", TVFCall{Settings: map[string]string{"keep_original_columns": "TRUE"}}, true, true, true},
		{"false", TVFCall{Settings: map[string]string{"keep_original_columns": "false"}}, false, true, true},
		{"a parameter", TVFCall{Settings: map[string]string{"keep_original_columns": "@keep"}}, false, true, false},
		{"an argument it cannot read", TVFCall{SettingsOpaque: true}, false, false, false},
	} {
		keep, given, ok := c.call.keepOriginalColumns()
		assert.Equal(t, []bool{c.keep, c.given, c.ok}, []bool{keep, given, ok}, c.name)
	}
}

// TestPCAComponentBound crosses maxPCAComponents from a script option and
// from a models.get reply, with a control at the bound.
func TestPCAComponentBound(t *testing.T) {
	t.Parallel()

	m, ok := predictModelFromScript(ScriptRoutine{Kind: RoutineModel, ModelType: "PCA", Outputs: maxPCAComponents})
	assert.True(t, ok, "at the bound")
	assert.Len(t, m.predicted, maxPCAComponents)
	assert.Equal(t, "principal_component_10000", m.predicted[maxPCAComponents-1].Name)

	_, ok = predictModelFromScript(ScriptRoutine{Kind: RoutineModel, ModelType: "PCA", Outputs: maxPCAComponents + 1})
	assert.False(t, ok, "past the bound")

	_, ok = predictModelFromAPI(&ModelMeta{ModelType: "PCA", Components: maxPCAComponents})
	assert.True(t, ok, "at the bound")

	_, ok = predictModelFromAPI(&ModelMeta{ModelType: "PCA", Components: maxPCAComponents + 1})
	assert.False(t, ok, "past the bound")
}
