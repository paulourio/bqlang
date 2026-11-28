package catalog

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDocReturnType(t *testing.T) {
	t.Parallel()

	// want is ColumnMeta.SQLType, which writes an unnamed STRUCT field as a
	// space before its type.
	accepted := []struct {
		name, text, want string
	}{
		{"CONTAINS_SUBSTR", "`BOOL`", "BOOL"},
		{"KLL_QUANTILES.INIT_FLOAT64", "KLL sketch as `BYTES`", "BYTES"},
		{"TEXT_ANALYZE", "`ARRAY<STRING>`", "ARRAY<STRING>"},
		{"ML.DISTANCE", "`ML.DISTANCE` returns a `FLOAT64` value that represents the distance. Returns `NULL` if either `vector1` or `vector2` is `NULL`.", "FLOAT64"},
		{"AI.SIMILARITY", "`AI.SIMILARITY` returns a `FLOAT64` value. If an error occurs, the function returns `NULL`.", "FLOAT64"},
		{"ML.LABEL_ENCODER", "`ML.LABEL_ENCODER` returns an `INT64` value that represents the encoded string expression.", "INT64"},
		{"BAG_OF_WORDS", "`ARRAY<STRUCT<term STRING, count INT64>>` Definitions: - `term`: A unique term.", "ARRAY<STRUCT<term STRING, count INT64>>"},
		{"TF_IDF", "`ARRAY<STRUCT<term STRING, tf_idf DOUBLE>>` Definitions: - `term`: a term.", "ARRAY<STRUCT<term STRING, tf_idf FLOAT64>>"},
		{"ML.DECODE_IMAGE", "`ML.DECODE_IMAGE` returns a `STRUCT<ARRAY<INT64>, ARRAY<FLOAT64>>` value that represents the image.", "STRUCT< ARRAY<INT64>,  ARRAY<FLOAT64>>"},
		{"ML.CONVERT_COLOR_SPACE", "returns a `STRUCT` value in the form `STRUCT<ARRAY<INT64>, ARRAY<FLOAT64>>`.", "STRUCT< ARRAY<INT64>,  ARRAY<FLOAT64>>"},
		{"AI.PARSE_DOCUMENT", "The `AI.PARSE_DOCUMENT` function returns a `JSON` object with the following fields:", "JSON"},
	}
	for _, tc := range accepted {
		col, ok := docReturnType(tc.name, tc.text)
		if assert.True(t, ok, "%s: %q", tc.name, tc.text) {
			assert.Equal(t, tc.want, col.SQLType(), "%s", tc.name)
		}
	}

	rejected := []struct {
		name, text string
	}{
		{"REGEXP_SUBSTR", "`STRING` or `BYTES`"},
		{"AI.CLASSIFY", "If you don't specify an `OUTPUT_MODE`, then `AI.CLASSIFY` returns a `STRING` value."},
		{"DLP_KEY_CHAIN", "`STRUCT`"},
		{"AI.EMBED", "`AI.EMBED` returns a `STRUCT` value for each row in the table."},
		{"MEASURE", "`MEASURE<T>`"},
		{"MAX_BY", "Matches the input `x` data type."},
		{"GAP_FILL", "`TABLE`"},
		{"ST_REGIONSTATS", "``sql STRUCT<   count,   min FLOAT64,"},
		{"ML.FORECAST", "`ML.FORECAST` returns the following columns:"},
		{"PI", ""},
	}
	for _, tc := range rejected {
		col, ok := docReturnType(tc.name, tc.text)
		assert.False(t, ok, "%s: %q parsed as %s", tc.name, tc.text, col.SQLType())
	}
}

// TestDocumentedReturnTypesFromEmbeddedDocs pins the types read from the
// embedded BigQuery reference for functions GoogleSQL does not know natively.
func TestDocumentedReturnTypesFromEmbeddedDocs(t *testing.T) {
	t.Parallel()

	types := documentedReturnTypes()
	for name, want := range map[string]string{
		"CONTAINS_SUBSTR":           "BOOL",
		"ML.STANDARD_SCALER":        "FLOAT64",
		"ML.DISTANCE":               "FLOAT64",
		"ML.LABEL_ENCODER":          "INT64",
		"TEXT_ANALYZE":              "ARRAY<STRING>",
		"DLP_DETERMINISTIC_ENCRYPT": "STRING",
	} {
		col, ok := types[name]
		if assert.True(t, ok, name) {
			assert.Equal(t, want, col.SQLType(), name)
		}
	}

	for _, name := range []string{"REGEXP_SUBSTR", "AI.CLASSIFY", "AI.TRANSLATE", "DLP_KEY_CHAIN", "ML.FORECAST"} {
		_, ok := types[name]
		assert.False(t, ok, name)
	}
}
