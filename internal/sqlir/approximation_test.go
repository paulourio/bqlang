package sqlir_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
)

// colOf returns GoogleSQL's 1-based column of needle on the first line.
func colOf(t *testing.T, sql, needle string) int {
	t.Helper()

	i := strings.Index(sql, needle)
	require.GreaterOrEqual(t, i, 0, needle)

	return i + 1
}

func TestApproximationContextPlacesErrorsBesideOpaqueCalls(t *testing.T) {
	t.Parallel()

	opaque := [][]string{{"echo"}}
	noTables := func([]string) ([]string, bool) { return nil, false }

	cases := []struct {
		sql, errAt string
		beside     bool
	}{
		{"SELECT 1 + TRUE AS bad, echo(x) + 1 AS ok FROM t", "1 + TRUE", false},
		{"SELECT 1 + TRUE AS bad, echo(x) + 1 AS ok FROM t", "echo(x) + 1", true},
		{"SELECT a FROM t WHERE echo(a)", "echo(a)", true},
		{"SELECT echo(a) AS v FROM t WHERE a + TRUE", "a + TRUE", false},
	}

	for _, tc := range cases {
		a := parseFlatASTs(t, tc.sql)[0]
		got := sqlir.ApproximationContext(a, tc.sql, 1, colOf(t, tc.sql, tc.errAt), opaque, noTables, nil)
		assert.Equal(t, tc.beside, got.ErrorBesideOpaqueCall, "%s at %q", tc.sql, tc.errAt)
	}
}

func TestApproximationContextTVFInputs(t *testing.T) {
	t.Parallel()

	cols := func(path []string) ([]string, bool) {
		if strings.EqualFold(strings.Join(path, "."), "ds.users") {
			return []string{"user_id", "country"}, true
		}

		return nil, false
	}

	ctx := func(sql string) catalog.ApproximationContext {
		return sqlir.ApproximationContext(parseFlatASTs(t, sql)[0], sql, 0, 0, nil, cols, nil)
	}

	got := ctx("SELECT user_id FROM ML.PREDICT(MODEL m, TABLE ds.users)")
	assert.True(t, got.InputsKnown)
	assert.Equal(t, []string{"user_id", "country"}, got.InputColumns)

	assert.False(t, ctx("SELECT user_id FROM ML.PREDICT(MODEL m, (SELECT 1 AS a))").InputsKnown, "a query input")
	assert.False(t, ctx("SELECT user_id FROM ML.PREDICT(MODEL m, TABLE ds.unknown)").InputsKnown, "an unknown table")

	typed := func(path []string) ([]catalog.ColumnMeta, bool) {
		names, ok := cols(path)
		out := make([]catalog.ColumnMeta, len(names))
		for i, n := range names {
			out[i] = catalog.ColumnMeta{Name: n, Type: "STRING"}
		}

		return out, ok
	}

	inputs := sqlir.TVFTableInputs(parseFlatASTs(t, "SELECT user_id FROM ml.predict(MODEL m, TABLE ds.users)")[0], typed, nil)
	require.Contains(t, inputs, "ML.PREDICT")
	assert.Len(t, inputs["ML.PREDICT"], 2)
	assert.Nil(t, sqlir.TVFTableInputs(parseFlatASTs(t, "SELECT 1 AS a")[0], typed, nil))
}

func TestTVFQueryArgsCarryTheirWithEntries(t *testing.T) {
	t.Parallel()

	sql := "WITH c AS (SELECT 1 AS a), d AS (SELECT 2 AS b)\nSELECT x FROM ML.PREDICT(MODEL m, (SELECT a FROM c))"
	args := sqlir.TVFQueryArgs(parseFlatASTs(t, sql)[0])
	require.Len(t, args, 1)
	assert.Equal(t, "WITH c AS (SELECT 1 AS a), d AS (SELECT 2 AS b) (SELECT a FROM c)", args[0].SQL)

	plain := sqlir.TVFQueryArgs(parseFlatASTs(t, "SELECT x FROM ML.PREDICT(MODEL m, (SELECT 1 AS a))")[0])
	require.Len(t, plain, 1)
	assert.Equal(t, "(SELECT 1 AS a)", plain[0].SQL)

	assert.Empty(t, sqlir.TVFQueryArgs(parseFlatASTs(t, "SELECT x FROM ML.PREDICT(MODEL m, TABLE t)")[0]), "a TABLE argument")
}

func TestApproximationContextKnowsAnalyzedQueryArgs(t *testing.T) {
	t.Parallel()

	sql := "SELECT x FROM ML.PREDICT(MODEL m, (SELECT 1 AS a, 'b' AS b))"
	a := parseFlatASTs(t, sql)[0]
	args := sqlir.TVFQueryArgs(a)
	require.Len(t, args, 1)

	none := func([]string) ([]string, bool) { return nil, false }

	unknown := sqlir.ApproximationContext(a, sql, 0, 0, nil, none, nil)
	assert.False(t, unknown.InputsKnown, "a query input that did not analyze")

	known := sqlir.ApproximationContext(a, sql, 0, 0, nil, none, sqlir.QueryArgColumns{
		args[0].Node: {{Name: "a", Type: "INT64"}, {Name: "B", Type: "STRING"}},
	})
	assert.True(t, known.InputsKnown)
	assert.Equal(t, []string{"a", "b"}, known.InputColumns)
}

// TestTVFOutputsNeedEveryCallToAgree checks that a function gets a
// schema only when every call of it has a known input and yields the same
// schema, since the catalog looks the function up by name.
func TestTVFOutputsNeedEveryCallToAgree(t *testing.T) {
	t.Parallel()

	tables := func(path []string) ([]catalog.ColumnMeta, bool) {
		switch strings.Join(path, ".") {
		case "a":
			return []catalog.ColumnMeta{{Name: "x", Type: "INT64"}}, true
		case "b":
			return []catalog.ColumnMeta{{Name: "y", Type: "STRING"}}, true
		default:
			return nil, false
		}
	}

	// The output is the input, as for SELECT * FROM t.
	echo := func(call sqlir.TVFCall) ([]catalog.ColumnMeta, bool) { return call.Input, true }

	outputs := func(sql string) map[string][]catalog.ColumnMeta {
		return sqlir.TVFOutputs(parseFlatASTs(t, sql)[0], tables, nil, echo)
	}

	got := outputs("SELECT x FROM f(TABLE a) JOIN f(TABLE a) USING (x)")
	assert.Equal(t, map[string][]catalog.ColumnMeta{"F": {{Name: "x", Type: "INT64"}}}, got, "two calls that agree")

	assert.Nil(t, outputs("SELECT 1 FROM f(TABLE a), f(TABLE b)"), "two calls with different schemas")
	assert.Nil(t, outputs("SELECT 1 FROM f(TABLE a), f(TABLE missing)"), "a call whose input is unknown")
	assert.Nil(t, outputs("SELECT 1 FROM f((SELECT 1 AS z))"), "a query input that did not analyze")
}

// TestTVFOutputsPassTheCallSettings checks the settings a call's
// STRUCT(value AS name, ...) argument gives, which decide ML.PREDICT's
// output on a PCA model, and that an argument whose settings the text does
// not show is reported.
func TestTVFOutputsPassTheCallSettings(t *testing.T) {
	t.Parallel()

	tables := func([]string) ([]catalog.ColumnMeta, bool) {
		return []catalog.ColumnMeta{{Name: "x", Type: "INT64"}}, true
	}

	settings := func(sql string) (map[string]string, bool) {
		var (
			got    map[string]string
			opaque bool
		)

		sqlir.TVFOutputs(parseFlatASTs(t, sql)[0], tables, nil, func(call sqlir.TVFCall) ([]catalog.ColumnMeta, bool) {
			got, opaque = call.Settings, call.SettingsOpaque

			return call.Input, true
		})

		return got, opaque
	}

	got, opaque := settings("SELECT x FROM ML.PREDICT(MODEL m, TABLE t)")
	assert.Nil(t, got)
	assert.False(t, opaque, "no settings argument")

	got, opaque = settings("SELECT x FROM ML.PREDICT(MODEL m, TABLE t, STRUCT(TRUE AS Keep_Original_Columns, 0.5 AS threshold))")
	assert.Equal(t, map[string]string{"keep_original_columns": "TRUE", "threshold": "0.5"}, got, "names lower-cased, values as written")
	assert.False(t, opaque)

	for _, sql := range []string{
		"SELECT x FROM ML.PREDICT(MODEL m, TABLE t, STRUCT(TRUE))",
		"SELECT x FROM ML.PREDICT(MODEL m, TABLE t, STRUCT<keep_original_columns BOOL>(TRUE))",
		"SELECT x FROM ML.PREDICT(MODEL m, TABLE t, STRUCT(TRUE AS keep_original_columns, FALSE AS keep_original_columns))",
		"SELECT x FROM ML.PREDICT(MODEL m, TABLE t, (SELECT AS STRUCT TRUE AS keep_original_columns))",
		"SELECT x FROM ML.PREDICT(MODEL m, TABLE t, @settings)",
	} {
		_, opaque = settings(sql)
		assert.True(t, opaque, sql)
	}
}

func TestBlankStubNamedArgumentsKeepsOffsets(t *testing.T) {
	t.Parallel()

	sql := "SELECT AI.GENERATE(x, connection_id =>\n'c'), F(a => 1) FROM t"
	a := parseFlatASTs(t, sql)[0]

	got, changed := sqlir.BlankStubNamedArguments(a, []string{"AI.GENERATE"})
	require.True(t, changed)
	want := "SELECT AI.GENERATE(x, " + strings.Repeat(" ", len("connection_id =>")) + "\n'c'), F(a => 1) FROM t"
	assert.Equal(t, want, got, "only the stub's names, newline kept")
	assert.Len(t, got, len(sql))

	_, changed = sqlir.BlankStubNamedArguments(parseFlatASTs(t, "SELECT F(a => 1) FROM t")[0], []string{"AI.GENERATE"})
	assert.False(t, changed, "no stub call")
}
