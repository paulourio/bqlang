package syntax_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

func TestRegressionBugFixesSyntax(t *testing.T) {
	t.Parallel()

	t.Run("P2-12 OffsetMap accuracy on prefix-templated composite identifiers", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name   string
			src    string
			suffix string
		}{
			{"env_events", "SELECT * FROM {{ env }}_events AS e", "_events"},
			{"prefix_col", "SELECT {{ prefix }}_col + 1 FROM tbl", "_col"},
			{"a_b", "SELECT {{ a }}_{{ b }} + 1 FROM tbl", "_"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				proj := syntax.ProjectSQL(tc.src, syntax.Scan(tc.src))
				require.NotEmpty(t, proj.Exprs)

				ph0 := proj.Exprs[0]
				// Right boundary of placeholder maps cleanly to OrigEnd.
				origEnd, okEnd := proj.OffsetMap.ShadowByteToOrig(ph0.ShadowEnd)
				assert.True(t, okEnd)
				assert.Equal(t, ph0.OrigEnd, origEnd)
				assert.Equal(t, ph0.ShadowEnd, proj.OffsetMap.OrigByteToShadow(ph0.OrigEnd))

				// Suffix immediately following placeholder is contiguous with no space drift.
				os, oe, ok := proj.OffsetMap.ShadowRangeToOrig(ph0.ShadowEnd, ph0.ShadowEnd+len(tc.suffix))
				assert.True(t, ok)
				assert.Equal(t, ph0.OrigEnd, os)
				assert.Equal(t, tc.suffix, tc.src[os:oe])
			})
		}
	})

	t.Run("P1-02 embedded Jinja block tags inside SQL line comments when inside open block", func(t *testing.T) {
		t.Parallel()

		src := "SELECT a FROM tbl WHERE 1 = 1 {% if cond %}AND b = 1 -- inline note{% endif %}\n; SELECT 2;"
		toks := syntax.Scan(src)
		proj := syntax.ProjectSQL(src, toks)
		assert.Contains(t, proj.SQL, "AND b = 1")
		assert.NotContains(t, proj.SQL, "{% endif %}")

		stmts := syntax.SplitStatements(src, toks)
		require.Len(t, stmts, 2)
		assert.Equal(t, "SELECT 2;", src[stmts[1].Start:stmts[1].End])

		branchSrc := "{% if cond %}SELECT 1 -- note {% else %}SELECT 2{% endif %}"
		bProj := syntax.ProjectSQL(branchSrc, nil)
		require.Len(t, bProj.Branches, 1)
		assert.Equal(t, syntax.BranchElse, bProj.Branches[0].Kind)
		assert.True(t, bProj.Branches[0].Closed)

		// Negative control: outside any open Jinja block, comments remain opaque.
		opaque := "SELECT 1 -- {% endif %}\n; SELECT 2;"
		oStmts := syntax.SplitStatements(opaque, nil)
		require.Len(t, oStmts, 2)
	})
}
