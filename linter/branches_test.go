package linter_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/linter"
)

const branchLintTemplate = `SELECT COUNT(1) AS c, CASE WHEN user_id > 0 THEN 1 ELSE NULL END AS f
  FROM {{ ref('users') }}
{% if var('mode') == 'a' %}
 WHERE user_id > 0
{% elif var('mode') == 'b' %}
 WHERE user_id IN (SELECT COUNT(1) FROM {{ ref('orders') }})
{% else %}
 WHERE country = NULL
   {% if flag %}
   AND user_id > 1
   {% else %}
   AND CASE WHEN user_id > 0 THEN 1 ELSE NULL END = 1 -- noqa: ST01
   {% endif %}
{% endif %}
;
`

type branchDiag struct {
	code string
	line int
}

func branchDiags(diags []linter.Diagnostic) []branchDiag {
	out := make([]branchDiag, 0, len(diags))
	for _, d := range diags {
		out = append(out, branchDiag{code: d.Code, line: d.Range.Start.Line})
	}

	return out
}

func TestSecondaryJinjaBranchesAreLinted(t *testing.T) {
	t.Parallel()

	l, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)

	opts := linter.CheckOptions{Filename: "branches.sql.j2"}
	diags, err := l.Check(t.Context(), branchLintTemplate, opts)
	require.NoError(t, err)

	// Primary findings on line 0, the elif CV04 on line 5, the else CV05 on
	// line 7; the nested else ST01 on line 11 is suppressed by its noqa,
	// which therefore is not reported as unused (BQL001).
	assert.ElementsMatch(t, []branchDiag{
		{code: "CV04", line: 0},
		{code: "ST01", line: 0},
		{code: "CV04", line: 5},
		{code: "CV05", line: 7},
	}, branchDiags(diags))

	for _, d := range diags {
		if d.Range.Start.Line > 0 {
			assert.Empty(t, d.Fixes, "secondary-branch finding %s must be report-only (I2)", d.Code)
		}
	}

	t.Run("CheckPrepared without branches parses them itself", func(t *testing.T) {
		t.Parallel()

		parsed, pErr := l.ParseInput(t.Context(), branchLintTemplate, opts)
		require.NoError(t, pErr)
		prepared, aErr := l.AnalyzeParsed(t.Context(), parsed, nil)
		require.NoError(t, aErr)
		require.NotEmpty(t, prepared.Branches)

		prepared.Branches = nil
		got, cErr := l.CheckPrepared(t.Context(), prepared)
		require.NoError(t, cErr)
		assert.Equal(t, diags, got)
	})

	t.Run("fix leaves secondary branches untouched", func(t *testing.T) {
		t.Parallel()

		res, fErr := l.Fix(t.Context(), branchLintTemplate, linter.FixOptions{CheckOptions: opts})
		require.NoError(t, fErr)
		assert.Equal(t, 1, strings.Count(res.Source, "COUNT(1)"), "only the primary COUNT(1) is fixed")
		assert.Contains(t, res.Source, "WHERE user_id IN (SELECT COUNT(1) FROM {{ ref('orders') }})")
		assert.Contains(t, res.Source, "WHERE country = NULL")
		assert.ElementsMatch(t, []branchDiag{
			{code: "CV04", line: 5},
			{code: "CV05", line: 7},
		}, branchDiags(res.Remaining))
	})
}
