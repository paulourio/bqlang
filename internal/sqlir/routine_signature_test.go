package sqlir_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
)

func TestRoutineFromDeclaration(t *testing.T) {
	t.Parallel()

	// declared accepts simple type names and rejects everything else, so the
	// test sees which text each parameter passes.
	declared := func(name, typeSQL string) (catalog.ColumnMeta, bool) {
		if strings.ContainsAny(typeSQL, "<(") {
			return catalog.ColumnMeta{}, false
		}

		return catalog.ColumnMeta{Name: name, Type: strings.ToUpper(typeSQL)}, true
	}

	read := func(sql string) catalog.ScriptRoutine {
		r, ok := sqlir.RoutineFromDeclaration(parseFlatASTs(t, sql)[0], declared)
		require.True(t, ok, sql)

		return r
	}

	f := read("CREATE TEMP FUNCTION ds.f(x INT64, y ARRAY<STRING>, z ANY TYPE) RETURNS STRING AS (x + nope)")
	assert.Equal(t, catalog.RoutineScalarFunction, f.Kind)
	assert.Equal(t, []string{"ds", "f"}, f.Name)
	require.Len(t, f.Args, 3)
	assert.Equal(t, "INT64", f.Args[0].Type.Type)
	assert.Nil(t, f.Args[1].Type, "a type that does not analyze is ANY TYPE")
	assert.Nil(t, f.Args[2].Type)
	require.NotNil(t, f.Returns)
	assert.Equal(t, "STRING", f.Returns.Type)

	agg := read("CREATE TEMP AGGREGATE FUNCTION g(x FLOAT64) AS (SUM(nope))")
	assert.Equal(t, catalog.RoutineAggregateFunction, agg.Kind)
	assert.Nil(t, agg.Returns, "no RETURNS makes the function opaque")

	tf := read("CREATE TEMP TABLE FUNCTION tf(t ANY TABLE, n INT64) RETURNS TABLE<a INT64, b STRING> AS (SELECT nope AS a)")
	assert.Equal(t, catalog.RoutineTableFunction, tf.Kind)
	require.Len(t, tf.Args, 2)
	assert.True(t, tf.Args[0].IsTable)
	assert.Equal(t, []string{"a", "b"}, []string{tf.Columns[0].Name, tf.Columns[1].Name})

	assert.Nil(t, read("CREATE TEMP TABLE FUNCTION tf2(n INT64) AS (SELECT nope AS a)").Columns)

	p := read("CREATE PROCEDURE ds.p(IN x INT64, OUT y STRING) BEGIN SELECT nope; END")
	assert.Equal(t, catalog.RoutineProcedure, p.Kind)
	assert.Len(t, p.Args, 2)

	_, ok := sqlir.RoutineFromDeclaration(parseFlatASTs(t, "SELECT 1 AS a")[0], declared)
	assert.False(t, ok)
}
