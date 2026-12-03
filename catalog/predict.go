package catalog

import (
	"slices"
	"strconv"
	"strings"

	"github.com/goccy/go-googlesql"
)

// ML.PREDICT's output depends on its model: the input columns follow the
// columns the model adds. Checked against BigQuery on 2026-11-29 with
// LINEAR_REG, binary and multiclass LOGISTIC_REG on STRING and INT64
// labels, KMEANS and PCA models:
//
//   - a regression adds predicted_<label> FLOAT64;
//   - a classifier adds predicted_<label> of the label's type and
//     predicted_<label>_probs ARRAY<STRUCT<label <type>, prob FLOAT64>>,
//     for two classes and more alike;
//   - KMEANS adds CENTROID_ID INT64 and NEAREST_CENTROIDS_DISTANCE
//     ARRAY<STRUCT<CENTROID_ID INT64, DISTANCE FLOAT64>>;
//   - PCA adds principal_component_1 to _<n> FLOAT64, one per component
//     the model kept, and drops the input columns the model reads (its
//     feature columns, which with a TRANSFORM clause are the clause's
//     inputs) unless the call passes STRUCT(TRUE AS keep_original_columns).
//
// The ML.PREDICT reference page gives other types for some of these; the
// engine's answer is the one above. BigQuery rejects keep_original_columns
// for every other model type, and ARIMA_PLUS models in ML.PREDICT (they take
// ML.FORECAST). Imported and remote models, whose output their files or
// endpoint decide, keep the approximated stub, as do matrix factorization
// models, which need a reservation to train.

// predictModel is what ML.PREDICT's output depends on: the model family,
// the columns the model adds (predicted_<label> for a supervised model,
// principal_component_<i> for PCA) and, for PCA, the feature columns it
// drops from the input.
type predictModel struct {
	family    string // "regression", "classifier", "kmeans" or "pca"
	predicted []ColumnMeta
	features  []string
}

// maxPCAComponents bounds the principal_component_<i> columns ML.PREDICT's
// output may hold. BigQuery rejects a PCA model with more, so a script
// option or a models.get reply past it is not one ML.PREDICT runs on, and
// the call keeps the approximated stub.
const maxPCAComponents = 10_000

// pcaModel describes a PCA model with n components that reads the
// features columns, and reports false for a count past maxPCAComponents.
func pcaModel(n int, features []ColumnMeta) (predictModel, bool) {
	if n <= 0 || n > maxPCAComponents {
		return predictModel{}, false
	}

	m := predictModel{family: "pca", predicted: make([]ColumnMeta, n), features: make([]string, len(features))}
	for i := range m.predicted {
		m.predicted[i] = ColumnMeta{Name: "principal_component_" + strconv.Itoa(i+1), Type: "FLOAT64"}
	}

	for i, c := range features {
		m.features[i] = c.Name
	}

	return m, true
}

// predictModelFromScript describes a model a CREATE MODEL statement of the
// script trains.
func predictModelFromScript(r ScriptRoutine) (predictModel, bool) {
	switch {
	case r.ModelType == "KMEANS":
		return predictModel{family: "kmeans"}, true
	case r.ModelType == "PCA":
		return pcaModel(r.Outputs, r.Columns)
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

// predictColumns returns ML.PREDICT's output for model m on input. keep is
// the call's keep_original_columns setting, which only PCA takes.
func predictColumns(m predictModel, input []ColumnMeta, keep bool) []ColumnMeta {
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
	case "pca":
		out = append(out, m.predicted...)
		if keep {
			break
		}

		for _, c := range input {
			if !slices.ContainsFunc(m.features, func(f string) bool { return strings.EqualFold(f, c.Name) }) {
				out = append(out, c)
			}
		}

		return out
	default:
		out = append(out, m.predicted...)
	}

	return append(out, input...)
}

// TVFCall is one table-valued function call whose output
// Catalog.TVFCallOutput computes.
type TVFCall struct {
	// Path names the function.
	Path []string
	// Model is the path of its MODEL argument, or nil.
	Model []string
	// Input holds the columns of its first TABLE or query argument.
	Input []ColumnMeta
	// Settings holds the fields of its STRUCT(value AS name, ...)
	// arguments, by lower-case name, as each value's source text, such as
	// ML.PREDICT's keep_original_columns.
	Settings map[string]string
	// SettingsOpaque reports another argument, besides the MODEL and the
	// first relation, whose settings the source text does not show.
	SettingsOpaque bool
}

// keepOriginalColumns returns the call's keep_original_columns setting and
// whether the call gives one. ok is false when the call does not show it:
// an argument it cannot read, or a value other than a TRUE or FALSE
// literal, such as a query parameter.
func (call TVFCall) keepOriginalColumns() (keep, given, ok bool) {
	if call.SettingsOpaque {
		return false, false, false
	}

	v, given := call.Settings["keep_original_columns"]
	if !given {
		return false, false, true
	}

	switch strings.ToUpper(strings.TrimSpace(v)) {
	case "TRUE":
		return true, true, true
	case "FALSE":
		return false, true, true
	default:
		return false, true, false
	}
}

// PredictOutput returns the output columns of an ML.PREDICT call when the
// catalog knows its model: one the script trains with CREATE MODEL, or one
// models.get described (Store.GetModel, which queues a fetch on a miss). It
// reports false for a model it does not know yet or whose output it cannot
// type, such as imported or remote models, and for settings it cannot read
// or that BigQuery rejects, such as keep_original_columns on a model other
// than PCA.
func (c *Catalog) PredictOutput(call TVFCall) ([]ColumnMeta, bool) {
	if c == nil || c.state == nil || len(call.Model) == 0 {
		return nil, false
	}

	keep, given, ok := call.keepOriginalColumns()
	if !ok {
		return nil, false
	}

	st := c.state

	var m predictModel

	if r, script := st.overlay.lookupRoutine(RoutineModel, call.Model, st.store.DefaultProject(), st.store.DefaultDataset()); script {
		m, ok = predictModelFromScript(r)
	} else {
		modelRef := TableRefFromPath(call.Model, st.store.DefaultProject(), st.store.DefaultDataset())
		if meta, cached := st.store.GetModel(modelRef); cached {
			m, ok = predictModelFromAPI(meta)
		} else {
			if st.store.IsModelPending(modelRef) {
				st.recordPending(modelRef)
			}

			ok = false
		}
	}

	if !ok || (given && m.family != "pca") {
		return nil, false
	}

	return predictColumns(m, call.Input, keep), true
}

// API model types, as models.get names them, by the family whose
// ML.PREDICT output predictColumns builds.
var (
	apiRegressionModels = map[string]bool{
		"LINEAR_REGRESSION": true, "BOOSTED_TREE_REGRESSOR": true, "RANDOM_FOREST_REGRESSOR": true,
		"DNN_REGRESSOR": true, "DNN_LINEAR_COMBINED_REGRESSOR": true,
	}
	apiClassifierModels = map[string]bool{
		"LOGISTIC_REGRESSION": true, "BOOSTED_TREE_CLASSIFIER": true, "RANDOM_FOREST_CLASSIFIER": true,
		"DNN_CLASSIFIER": true, "DNN_LINEAR_COMBINED_CLASSIFIER": true,
	}
)

// predictModelFromAPI describes a fetched model. models.get names its label
// columns as ML.PREDICT does, predicted_<label>, with their output types.
func predictModelFromAPI(meta *ModelMeta) (predictModel, bool) {
	supervised := len(meta.LabelColumns) == 1 && strings.HasPrefix(strings.ToLower(meta.LabelColumns[0].Name), "predicted_")

	switch {
	case meta.ModelType == "KMEANS":
		return predictModel{family: "kmeans"}, true
	case meta.ModelType == "PCA":
		return pcaModel(meta.Components, meta.FeatureColumns)
	case apiRegressionModels[meta.ModelType] && supervised:
		return predictModel{family: "regression", predicted: meta.LabelColumns}, true
	case apiClassifierModels[meta.ModelType] && supervised:
		return predictModel{family: "classifier", predicted: meta.LabelColumns}, true
	default:
		return predictModel{}, false
	}
}

// TVFCallOutput returns the exact output of one table-valued function call,
// for SetTVFOutputs: ML.PREDICT on a model the catalog knows, or a script
// table function that ScriptTableFunctionOutput can type.
func (c *Catalog) TVFCallOutput(call TVFCall, opts *googlesql.AnalyzerOptions) ([]ColumnMeta, bool) {
	if strings.EqualFold(strings.Join(call.Path, "."), "ML.PREDICT") {
		return c.PredictOutput(call)
	}

	return c.ScriptTableFunctionOutput(call.Path, call.Input, opts)
}
