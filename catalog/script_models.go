package catalog

import (
	"math"
	"strings"

	"github.com/goccy/go-googlesql"
)

// modelRoutine records the model that a CREATE MODEL statement trains: its
// name, its upper-case model_type, and its label columns with the types the
// training data gives them, so that ML.PREDICT on it can return exact
// columns. The labels are input_label_cols, or the column named label by
// default; a model without them, such as KMEANS, has none. A PCA model
// records its feature columns and num_principal_components instead, when
// it trains without a TRANSFORM clause. Remote models predict whatever
// their endpoint returns and are not recorded.
func modelRoutine(stmt *googlesql.ResolvedCreateModelStmt) (ScriptRoutine, bool) {
	name, err := stmt.NamePath()
	if err != nil || len(name) == 0 {
		return ScriptRoutine{}, false
	}

	if remote, remoteErr := stmt.IsRemote(); remoteErr != nil || remote {
		return ScriptRoutine{}, false
	}

	opts, err := stmt.OptionList()
	if err != nil {
		return ScriptRoutine{}, false
	}

	modelType, labels, components := "", []string(nil), 0

	for _, opt := range opts {
		optName, _ := opt.Name()
		switch strings.ToLower(optName) {
		case "model_type":
			modelType = strings.ToUpper(optionString(opt))
		case "input_label_cols":
			labels = optionStrings(opt)
		case "num_principal_components":
			components = optionInt(opt)
		}
	}

	if modelType == "" {
		return ScriptRoutine{}, false
	}

	r := ScriptRoutine{Kind: RoutineModel, Name: name, ModelType: modelType}
	if modelType == "PCA" {
		// With a TRANSFORM clause, ML.PREDICT drops the clause's inputs,
		// which the resolved statement does not list; with
		// pca_explained_variance_ratio, the component count comes from
		// training.
		if out, err := stmt.TransformOutputColumnList(); err == nil && len(out) == 0 && components > 0 {
			r.Columns, r.Outputs = trainingColumns(stmt), components
		}

		return r, true
	}

	if !modelTakesLabel(modelType) {
		return r, true
	}

	if len(labels) == 0 {
		labels = []string{"label"}
	}

	cols := trainingColumns(stmt)
	for _, label := range labels {
		col, ok := findColumnFold(cols, label)
		if !ok {
			// A label the training data lacks: the model fails to train.
			return ScriptRoutine{}, false
		}

		r.Columns = append(r.Columns, col)
	}

	return r, true
}

// trainingColumns returns the columns a model trains on: the TRANSFORM
// clause's output when it has one, else the query's.
func trainingColumns(stmt *googlesql.ResolvedCreateModelStmt) []ColumnMeta {
	out, err := stmt.TransformOutputColumnList()
	if err != nil || len(out) == 0 {
		out, err = stmt.OutputColumnList()
		if err != nil {
			return nil
		}
	}

	cols := make([]ColumnMeta, 0, len(out))
	for _, oc := range out {
		if isTypedNil(oc) {
			continue
		}

		name, _ := oc.Name()
		rc, err := oc.Column()
		if err != nil || isTypedNil(rc) {
			continue
		}

		t, err := rc.Type()
		if err != nil || isTypedNil(t) {
			continue
		}

		cols = append(cols, googlesqlTypeToColumnMeta(name, t))
	}

	return cols
}

func findColumnFold(cols []ColumnMeta, name string) (ColumnMeta, bool) {
	for _, c := range cols {
		if strings.EqualFold(c.Name, name) {
			return c, true
		}
	}

	return ColumnMeta{}, false
}

// optionString returns a string literal option's value, or "".
func optionString(opt *googlesql.ResolvedOption) string {
	vals := optionStrings(opt)
	if len(vals) != 1 {
		return ""
	}

	return vals[0]
}

// optionInt returns an INT64 literal option's value when it is positive and
// fits in an int32, or 0.
func optionInt(opt *googlesql.ResolvedOption) int {
	expr, err := opt.Value()
	if err != nil {
		return 0
	}

	lit, ok := expr.(*googlesql.ResolvedLiteral)
	if !ok || isTypedNil(lit) {
		return 0
	}

	val, err := lit.Value()
	if err != nil || val == nil {
		return 0
	}

	if kind, kindErr := val.TypeKind(); kindErr != nil || kind != googlesql.TypeKindTypeInt64 {
		return 0
	}

	n, err := val.Int64Value()
	if err != nil || n <= 0 || n > math.MaxInt32 {
		return 0
	}

	return int(n)
}

// optionStrings returns the strings of a string or ARRAY<STRING> literal
// option, or nil.
func optionStrings(opt *googlesql.ResolvedOption) []string {
	expr, err := opt.Value()
	if err != nil {
		return nil
	}

	lit, ok := expr.(*googlesql.ResolvedLiteral)
	if !ok || isTypedNil(lit) {
		return nil
	}

	val, err := lit.Value()
	if err != nil || val == nil {
		return nil
	}

	kind, err := val.TypeKind()
	if err != nil {
		return nil
	}

	if kind == googlesql.TypeKindTypeArray {
		elems, err := val.Elements()
		if err != nil {
			return nil
		}

		out := make([]string, 0, len(elems))
		for _, e := range elems {
			if s, err := e.StringValue(); err == nil {
				out = append(out, s)
			}
		}

		return out
	}

	if kind != googlesql.TypeKindTypeString {
		return nil
	}

	if s, err := val.StringValue(); err == nil {
		return []string{s}
	}

	return nil
}

// Supervised model types, by the label they predict
// (docs/bigqueryml/bigqueryml-syntax-predict.md, Output).
var (
	regressionModels = map[string]bool{
		"LINEAR_REG": true, "BOOSTED_TREE_REGRESSOR": true, "RANDOM_FOREST_REGRESSOR": true,
		"DNN_REGRESSOR": true, "DNN_LINEAR_COMBINED_REGRESSOR": true,
	}
	classifierModels = map[string]bool{
		"LOGISTIC_REG": true, "BOOSTED_TREE_CLASSIFIER": true, "RANDOM_FOREST_CLASSIFIER": true,
		"DNN_CLASSIFIER": true, "DNN_LINEAR_COMBINED_CLASSIFIER": true,
	}
)

// modelTakesLabel reports whether a model type trains on label columns.
func modelTakesLabel(modelType string) bool {
	return regressionModels[modelType] || classifierModels[modelType]
}
