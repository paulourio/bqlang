package lsp_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/lsp"
)

func TestCaseFixSafety(t *testing.T) {
	t.Parallel()

	const udf = "CREATE TEMP FUNCTION sampleValue() AS (IF(RAND() < 0.5, 1, NULL)); SELECT "
	for _, query := range []string{
		"SELECT x FROM UNNEST([2, 1]) AS x ORDER BY CASE WHEN 1 IS NOT NULL THEN 1 END, x DESC LIMIT 1",
		udf + "CASE WHEN sampleValue() IS NULL THEN 2 ELSE sampleValue() END",
		udf + "CASE sampleValue() WHEN 1 THEN 0 ELSE CASE sampleValue() WHEN 1 THEN 1 ELSE 2 END END",
		// A temporary function that shadows a built-in name.
		"CREATE TEMP FUNCTION ABS(x INT64) AS (x + CAST(RAND() * 10 AS INT64)); " +
			"SELECT CASE WHEN ABS(1) IS NULL THEN 2 ELSE ABS(1) END",
	} {
		sql := query + "; SELECT COUNT(1) AS n FROM UNNEST([1]) AS v"
		f, _ := newCAFixture(t, modernCaps())
		pub := f.open(sql)
		for _, d := range pub.Diagnostics {
			if d.Code == "ST02" || d.Code == "ST04" {
				for _, a := range f.codeActions(d.Range, []string{"quickfix"}, d) {
					assert.False(t, a.IsPreferred, a.Title)
				}
			}
		}

		actions := f.codeActions(lsp.Range{}, []string{"source.fixAll"})
		require.Len(t, actions, 1)
		edits, _ := editsFor(t, f.resolve(actions[0]).Edit, f.uri)
		fixed := applyTextEdits(t, sql, edits)
		assert.Contains(t, fixed, "COUNT(*)")
		assert.Equal(t, strings.Count(query, "CASE"), strings.Count(fixed, "CASE"), fixed)
	}
}
