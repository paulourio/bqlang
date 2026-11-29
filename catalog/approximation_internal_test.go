package catalog

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBodySelectNames(t *testing.T) {
	t.Parallel()

	cases := map[string][]string{
		"SELECT country, COUNT(*) AS n FROM t GROUP BY country":     {"country", "n"},
		"SELECT t.a, b c, SUM(x) total FROM t":                      {"a", "c", "total"},
		"SELECT DISTINCT `Mixed Case` FROM t":                       {"mixed case"},
		"WITH w AS (SELECT * FROM t) SELECT id, id + 1 FROM w":      {"id"},
		"SELECT a FROM t UNION ALL SELECT b FROM u":                 {"a"},
		"SELECT ARRAY(SELECT x FROM y) AS arr, STRUCT(1 AS f) AS s": {"arr", "s"},
	}
	for code, want := range cases {
		assert.Equal(t, want, bodySelectNames(code), code)
	}

	for _, code := range []string{
		"SELECT * FROM t",
		"SELECT t.*, a FROM t",
		"SELECT AS STRUCT a, b FROM t",
		"FROM t |> SELECT a",
	} {
		assert.Nil(t, bodySelectNames(code), code)
	}
}

func TestUnknownNameInError(t *testing.T) {
	t.Parallel()

	for msg, want := range map[string]string{
		"Unrecognized name: contry; Did you mean country? [at 1:17]": "contry",
		"Name nope not found inside e [at 1:30]":                     "nope",
		"Unrecognized name: `odd name` [at 1:8]":                     "odd name",
	} {
		got, ok := unknownNameInError(msg)
		assert.True(t, ok, msg)
		assert.Equal(t, want, got, msg)
	}

	_, ok := unknownNameInError("No matching signature for operator + [at 1:8]")
	assert.False(t, ok)
}

// TestSystemProcedureOptionalArgError accepts a call that uses an optional
// argument the declared signature omits, and reports one with more
// arguments than the procedure takes.
func TestSystemProcedureOptionalArgError(t *testing.T) {
	t.Parallel()

	msg := func(proc, types string) string {
		return "No matching signature for procedure " + proc + " for argument types: " + types + ". Supported signature: " + proc + "() [at 1:6]"
	}

	for _, tc := range []struct {
		msg  string
		want bool
	}{
		{msg("BQ.ABORT_SESSION", "STRING"), true},
		{msg("BQ.ABORT_SESSION", "STRING, STRING"), false},
		{msg("BQ.REFRESH_EXTERNAL_METADATA_CACHE", "STRING, ARRAY<STRING>"), true},
		{msg("BQ.REFRESH_EXTERNAL_METADATA_CACHE", "STRING, ARRAY<STRING>, STRUCT<a INT64, c STRING>"), false},
		{msg("BQ.JOBS.CANCEL", "STRING, STRING"), false}, // no optional argument
		{"No matching signature for function F for argument types: STRING. Supported signature: F()", false},
	} {
		assert.Equal(t, tc.want, systemProcedureOptionalArgError(tc.msg), tc.msg)
	}
}
