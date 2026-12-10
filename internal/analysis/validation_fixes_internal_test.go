package analysis

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

func TestV3_StructAnalyzedStatementSizeBound(t *testing.T) {
	t.Parallel()

	sz := unsafe.Sizeof(AnalyzedStatement{})
	assert.LessOrEqual(t, sz, uintptr(160), "AnalyzedStatement size %d B exceeds 160 B budget", sz)
}

func TestV3_6_CompletionGuardsZeroAllocAndBounds(t *testing.T) {
	t.Run("plain SQL without pipe, FOR, or WITH performs zero allocations", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("SELECT ")
		for i := range 200 {
			if i > 0 {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "col_%03d", i)
		}
		sb.WriteString(" FROM analytics.events WHERE user_id = 42 AND ")
		stmtSQL := sb.String()
		localOff := len(stmtSQL)

		var nilEng *Engine
		allocs := testing.AllocsPerRun(50, func() {
			_, _ = detectPipeCompletionPrefix(stmtSQL, localOff)
			_ = nilEng.latestPipeStageColumnsWASM(nil, stmtSQL, localOff)
			_ = detectEnclosingForInQueries(stmtSQL, localOff)
			_ = collectWithExprVarNamesFromTokens(stmtSQL)
		})
		assert.Zero(t, allocs, "plain SQL completion pre-checks must not allocate")
	})

	t.Run("FOR...IN enclosing frames bounded at maxCompletionForInFrames with control", func(t *testing.T) {
		buildNestedFor := func(depth int) string {
			var sb strings.Builder
			sb.WriteString("BEGIN\n")
			for i := range depth {
				fmt.Fprintf(&sb, "FOR r_%d IN (SELECT %d AS c_%d) DO\n", i, i, i)
			}
			sb.WriteString("SELECT ")
			return sb.String()
		}

		// Control right at the bound: all frames preserved.
		atBound := buildNestedFor(maxCompletionForInFrames)
		framesAt := detectEnclosingForInQueries(atBound, len(atBound))
		require.Len(t, framesAt, maxCompletionForInFrames)
		assert.Equal(t, "r_0", framesAt[0].varName)
		assert.Equal(t, fmt.Sprintf("r_%d", maxCompletionForInFrames-1), framesAt[len(framesAt)-1].varName)

		// Crossing the bound: capped at maxCompletionForInFrames, retaining innermost frames.
		overBound := buildNestedFor(maxCompletionForInFrames + 10)
		framesOver := detectEnclosingForInQueries(overBound, len(overBound))
		require.Len(t, framesOver, maxCompletionForInFrames)
		assert.Equal(t, "r_10", framesOver[0].varName)
		assert.Equal(t, fmt.Sprintf("r_%d", maxCompletionForInFrames+9), framesOver[len(framesOver)-1].varName)
	})

	t.Run("repairUnclosedPipePrefixSQL caps candidates and avoids duplicate full-prefix copies", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("WITH base_cte AS (SELECT order_id, amount FROM orders)")
		for i := range 200 {
			fmt.Fprintf(&sb, ",\ncte_%03d AS (SELECT order_id FROM orders WHERE amount > %d)", i, i)
		}
		sb.WriteString(",\nactive_pipe AS (\n  FROM base_cte\n  |> EXTEND amount * 2 AS doubled_amt\n")
		prefix := sb.String()

		cands := repairUnclosedPipePrefixSQL(prefix)
		require.NotEmpty(t, cands)
		assert.LessOrEqual(t, len(cands), maxPipeRepairCandidates)

		fullPrefixCopies := 0
		for _, c := range cands {
			if len(c) >= len(prefix)/2 {
				fullPrefixCopies++
			}
		}
		assert.Equal(t, 1, fullPrefixCopies, "must emit at most one full-prefix repair candidate")
	})
}

func TestV3_7_BinarySearchMatchesLinearLookups(t *testing.T) {
	t.Parallel()

	sql := "SELECT 1;\nSELECT 2;\nSELECT 3;\nSELECT 4"
	spans := syntax.SplitStatements(sql, nil)
	require.Len(t, spans, 4)

	stmts := make([]*AnalyzedStatement, len(spans))
	starts := make([]int, len(spans))
	for i, sp := range spans {
		stmts[i] = &AnalyzedStatement{
			ShadowSpan:   syntax.ByteSpan{Start: sp.Start, End: sp.End},
			OrigSpan:     syntax.ByteSpan{Start: sp.Start, End: sp.End},
			HasSemicolon: sp.HasSemicolon,
		}
		starts[i] = sp.Start
	}

	proj := syntax.ProjectSQL(sql, syntax.Scan(sql))
	orderedSnap := &DocumentSnapshot{
		Text:             sql,
		Projected:        proj,
		Statements:       stmts,
		split:            projectedSplit{sql: proj.SQL, spans: spans},
		origSpansOrdered: true,
	}
	linearSnap := &DocumentSnapshot{
		Text:             sql,
		Projected:        proj,
		Statements:       stmts,
		split:            projectedSplit{sql: proj.SQL, spans: spans},
		origSpansOrdered: false,
	}

	for off := 0; off <= len(sql)+1; off++ {
		assert.Equal(t, statementIndexAtByte(linearSnap, off), statementIndexAtByte(orderedSnap, off), "statementIndexAtByte(%d)", off)

		wantStmtIdx := 0
		for i, s := range starts {
			if s > off {
				break
			}
			wantStmtIdx = i
		}
		assert.Equal(t, wantStmtIdx, statementIndexAt(starts, off), "statementIndexAt(%d)", off)

		gotSQL, gotLocal := completionStatementSlice(orderedSnap, off)
		// Reference linear scan over spans.
		wantSQL, wantLocal := "", 0
		shadowOff := proj.OffsetMap.OrigByteToShadow(off)
		for i, sp := range spans {
			endLimit := sp.End
			if !sp.HasSemicolon {
				if i+1 < len(spans) {
					endLimit = spans[i+1].Start
				} else {
					endLimit = len(proj.SQL)
				}
			}
			if shadowOff >= sp.Start && shadowOff <= endLimit {
				wantSQL = proj.SQL[sp.Start:max(sp.End, shadowOff)]
				wantLocal = shadowOff - sp.Start
				break
			}
		}
		assert.Equal(t, wantSQL, gotSQL, "completionStatementSlice sql(%d)", off)
		assert.Equal(t, wantLocal, gotLocal, "completionStatementSlice local(%d)", off)
	}

	for _, st := range stmts {
		assert.Equal(t, statementIndexOf(linearSnap, st), statementIndexOf(orderedSnap, st))
	}
}
