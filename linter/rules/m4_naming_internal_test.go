package rules

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestLoadNamingOptionsMergesFamilyAndRule(t *testing.T) {
	t.Parallel()

	cfg := map[string]bqconfig.RuleOptions{
		"bqn": {
			"exempt_columns": []string{"record_source"},
			"table_suffixes": []string{"fact"},
			"allowed_layers": []string{"raw"},
		},
		"bqn002": {
			"exempt_columns": []string{"Load_*"},
			"table_suffixes": []string{"_dim", "DIM"},
		},
	}
	get := func(code string) bqconfig.RuleOptions { return cfg[strings.ToLower(code)] }

	opts := loadNamingOptions(get, "BQN002")
	assert.Equal(t, []string{"_dim"}, opts.tableSuffixes, "rule table overrides family; entries normalize and dedupe")
	assert.Equal(t, []string{"record_source", "load_*"}, opts.exemptColumns, "exemption lists union")
	assert.Equal(t, []string{"raw"}, opts.layers, "family value applies when the rule table omits the key")
	assert.True(t, opts.datasetPattern.MatchString("sales_orders_raw"))
	assert.False(t, opts.customPattern)

	def := loadNamingOptions(func(string) bqconfig.RuleOptions { return nil }, "BQN003")
	assert.Contains(t, def.classWords, "_id")
	assert.True(t, def.datasetPattern.MatchString("sales_orders_04_anl"))
	assert.False(t, def.datasetPattern.MatchString("sales_04_anl"))
	assert.True(t, matchesNameList("LOAD_DTS", []string{"load_*"}))
}

func TestClassWordTypesAndTypeFamilies(t *testing.T) {
	t.Parallel()

	word, types, ok := classWordTypes("Created_DTM")
	assert.True(t, ok)
	assert.Equal(t, "_dtm", word)
	assert.Equal(t, []string{"DATETIME"}, types)

	_, _, ok = classWordTypes("customer_bk")
	assert.False(t, ok, "untyped class words impose no type")

	_, _, ok = classWordTypes("customer")
	assert.False(t, ok)

	for in, want := range map[string]string{
		"decimal":           "NUMERIC",
		"NUMERIC(10, 2)":    "NUMERIC",
		"ARRAY<INT64>":      "ARRAY",
		"integer":           "INT64",
		"BOOLEAN":           "BOOL",
		"STRUCT<a INT64>":   "STRUCT",
		" timestamp ":       "TIMESTAMP",
		"BIGDECIMAL(40, 2)": "BIGNUMERIC",
	} {
		assert.Equal(t, want, normalizeTypeFamily(in), in)
	}
}
