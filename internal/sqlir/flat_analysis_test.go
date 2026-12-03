package sqlir_test

import (
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/sqlir"
)

func TestFlatResolvedAnalysisExtensions(t *testing.T) {
	h := newResolvedTestHarness(t)

	sql := `
		SELECT
			status,
			COUNT(*) AS cnt,
			SUM(order_id) AS total_id,
			ROW_NUMBER() OVER (PARTITION BY status ORDER BY order_id) AS rn,
			@p AS param_val
		FROM proj.ds.orders
		GROUP BY status, order_id
		ORDER BY cnt DESC
	`
	flatAST, out, cat := h.analyzeSQL(t, sql)
	fr, err := sqlir.ExtractFlatResolvedOutput(sql, flatAST, out, cat)
	require.NoError(t, err)
	require.NotNil(t, fr)

	// ScanOutputCols must cover scans via binary search.
	require.NotEmpty(t, fr.ScanOutputs)
	for _, so := range fr.ScanOutputs {
		cols := fr.ScanOutputCols(so.NodeIdx)
		assert.Len(t, cols, int(so.ColLen))
	}

	// ComputedCols must classify aggregate and window calls with their owner nodes.
	var sawAgg, sawWin bool
	for _, cc := range fr.ComputedCols {
		switch cc.Kind {
		case sqlir.ComputedColKindAggregate:
			sawAgg = true
			assert.Equal(t, googlesql.ResolvedNodeKindResolvedAggregateScan, fr.ExprKind(cc.OwnerNodeIdx))
		case sqlir.ComputedColKindWindow:
			sawWin = true
			assert.Equal(t, googlesql.ResolvedNodeKindResolvedAnalyticFunctionGroup, fr.ExprKind(cc.OwnerNodeIdx))
		default:
		}
	}
	assert.True(t, sawAgg, "expected ComputedColKindAggregate entry")
	assert.True(t, sawWin, "expected ComputedColKindWindow entry")

	// Parameter and OrderByItem metadata must be preserved.
	var sawParam, sawOrderBy bool
	for i := range fr.Exprs {
		switch fr.ExprKind(uint32(i)) {
		case googlesql.ResolvedNodeKindResolvedParameter:
			sawParam = true
			assert.Equal(t, "p", fr.ExprFunc(uint32(i)))
		case googlesql.ResolvedNodeKindResolvedOrderByItem:
			sawOrderBy = true
			assert.NotZero(t, fr.Exprs[i].ColID)
		default:
		}
	}
	assert.True(t, sawParam, "expected ResolvedParameter node")
	assert.True(t, sawOrderBy, "expected ResolvedOrderByItem node")

	// FunctionCallInfo must preserve SQLName.
	var sawSum, sawRowNumber bool
	for _, fc := range fr.FunctionCalls {
		switch fc.SQLName {
		case "SUM":
			sawSum = true
		case "ROW_NUMBER":
			sawRowNumber = true
		}
	}
	assert.True(t, sawSum, "expected SUM SQLName")
	assert.True(t, sawRowNumber, "expected ROW_NUMBER SQLName")

	// SubtreeByteRange on root should cover a valid span.
	s, e, ok := fr.SubtreeByteRange(0)
	assert.True(t, ok)
	assert.Greater(t, e, s)

	// Verify literal expression kinds including BIGNUMERIC and JSON literals.
	assert.True(t, sqlir.IsExpressionKind(googlesql.ASTNodeKindAstBignumericLiteral))
	assert.True(t, sqlir.IsExpressionKind(googlesql.ASTNodeKindAstJsonLiteral))
}
