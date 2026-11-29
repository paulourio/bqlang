package catalog

import (
	"strings"

	"github.com/goccy/go-googlesql"
)

// ML.PREDICT's output depends on its model: the input columns follow the
// columns the model adds. Checked against BigQuery on 2026-11-29 with
// LINEAR_REG, binary and multiclass LOGISTIC_REG on STRING and INT64
// labels, and KMEANS models:
//
//   - a regression adds predicted_<label> FLOAT64;
//   - a classifier adds predicted_<label> of the label's type and
//     predicted_<label>_probs ARRAY<STRUCT<label <type>, prob FLOAT64>>,
//     for two classes and more alike;
//   - KMEANS adds CENTROID_ID INT64 and NEAREST_CENTROIDS_DISTANCE
//     ARRAY<STRUCT<CENTROID_ID INT64, DISTANCE FLOAT64>>.
//
// The ML.PREDICT reference page gives other types for some of these; the
// engine's answer is the one above. Other model types, such as PCA,
// imported and remote models, keep the approximated stub.

// predictModel is what ML.PREDICT's output depends on: the model family,
// and for supervised models the predicted_<label> columns with their types.
type predictModel struct {
	family    string // "regression", "classifier" or "kmeans"
	predicted []ColumnMeta
}

// predictModelFromScript describes a model a CREATE MODEL statement of the
// script trains.
func predictModelFromScript(r ScriptRoutine) (predictModel, bool) {
	switch {
	case r.ModelType == "KMEANS":
		return predictModel{family: "kmeans"}, true
	case regressionModels[r.ModelType] && len(r.Columns) == 1:
		return predictModel{family: "regression", predicted: []ColumnMeta{{Name: "predicted_" + r.Columns[0].Name, Type: "FLOAT64"}}}, true
	case classifierModels[r.ModelType] && len(r.Columns) == 1:
		label := r.Columns[0]
		label.Name = "predicted_" + label.Name

		return predictModel{family: "classifier", predicted: []ColumnMeta{label}}, true
	default:
		return predictModel{}, false
	}
}

// predictColumns returns ML.PREDICT's output for model m on input.
func predictColumns(m predictModel, input []ColumnMeta) []ColumnMeta {
	var out []ColumnMeta

	switch m.family {
	case "kmeans":
		out = append(out,
			ColumnMeta{Name: "CENTROID_ID", Type: "INT64"},
			ColumnMeta{Name: "NEAREST_CENTROIDS_DISTANCE", Type: "STRUCT", Mode: ModeRepeated, Fields: []ColumnMeta{
				{Name: "CENTROID_ID", Type: "INT64"},
				{Name: "DISTANCE", Type: "FLOAT64"},
			}},
		)
	case "classifier":
		for _, p := range m.predicted {
			label := p
			label.Name = "label"

			out = append(out, p, ColumnMeta{Name: p.Name + "_probs", Type: "STRUCT", Mode: ModeRepeated, Fields: []ColumnMeta{
				label,
				{Name: "prob", Type: "FLOAT64"},
			}})
		}
	default:
		out = append(out, m.predicted...)
	}

	return append(out, input...)
}

// PredictOutput returns the output columns of ML.PREDICT(MODEL model,
// input) when the catalog knows the model: one the script trains with
// CREATE MODEL. It reports false for a model it does not know or whose
// output it cannot type.
func (c *Catalog) PredictOutput(model []string, input []ColumnMeta) ([]ColumnMeta, bool) {
	if c == nil || c.state == nil || len(model) == 0 {
		return nil, false
	}

	st := c.state

	r, ok := st.overlay.lookupRoutine(RoutineModel, model, st.store.DefaultProject(), st.store.DefaultDataset())
	if !ok {
		return nil, false
	}

	m, ok := predictModelFromScript(r)
	if !ok {
		return nil, false
	}

	return predictColumns(m, input), true
}

// TVFCallOutput returns the exact output of one table-valued function call
// with input as its first relation argument, for SetTVFOutputs:
// ML.PREDICT on a model the catalog knows, or a script table function that
// ScriptTableFunctionOutput can type.
func (c *Catalog) TVFCallOutput(path, model []string, input []ColumnMeta, opts *googlesql.AnalyzerOptions) ([]ColumnMeta, bool) {
	if strings.EqualFold(strings.Join(path, "."), "ML.PREDICT") {
		return c.PredictOutput(model, input)
	}

	return c.ScriptTableFunctionOutput(path, input, opts)
}
