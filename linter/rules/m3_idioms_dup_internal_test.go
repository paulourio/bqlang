package rules

import (
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/benchdata"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

// oracleBQI006Bindable is the pre-linear per-node predicate kept as a test
// oracle; it reports whether subtree id can be bound once in WITH(): it
// must be a composite expression free of window calls, subqueries, scoped
// bindings (lambdas, nested WITH), and volatile calls whose repeated
// evaluation differs from a single binding.
func oracleBQI006Bindable(a *sqlir.FlatAST, id uint32) bool {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstPathExpression, googlesql.ASTNodeKindAstIdentifier,
		googlesql.ASTNodeKindAstNamedArgument, googlesql.ASTNodeKindAstAlias,
		googlesql.ASTNodeKindAstWindowSpecification, googlesql.ASTNodeKindAstOrderBy,
		googlesql.ASTNodeKindAstStringLiteral, googlesql.ASTNodeKindAstBytesLiteral:
		return false
	default:
	}

	end := a.Nodes[id].SubtreeEnd
	for i := id; i < end; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstAnalyticFunctionCall, googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstLambda, googlesql.ASTNodeKindAstWithExpression,
			googlesql.ASTNodeKindAstStar:
			return false
		case googlesql.ASTNodeKindAstFunctionCall:
			name, _ := functionCallNameAndArgs(a, i)
			if isVolatileFunctionName(name) {
				return false
			}
		default:
		}
	}

	return true
}

// oracleInsideAggregateBelow is the pre-linear per-node predicate kept as a
// test oracle; it reports whether id sits inside an aggregate call's
// argument list strictly below root. Such occurrences are evaluated per input
// row and cannot be hoisted into a group-level WITH() binding.
func oracleInsideAggregateBelow(a *sqlir.FlatAST, root, id uint32) bool {
	for cur := a.Nodes[id].Parent; cur != sqlir.InvalidNode && cur != a.Nodes[root].Parent; cur = a.Nodes[cur].Parent {
		if a.Kind(cur) == googlesql.ASTNodeKindAstFunctionCall {
			if name, _ := functionCallNameAndArgs(a, cur); isAggregateFunctionName(name) {
				return true
			}
		}

		if cur == root {
			break
		}
	}

	return false
}

func parseDupFlatAST(t *testing.T, stmtSQL string) *sqlir.FlatAST {
	t.Helper()

	require.NoError(t, wasm.Init())
	po, err := wasm.NewParserOptions()
	require.NoError(t, err)

	tokens, mask := syntax.ScanWithFlags(stmtSQL)
	flat, err := wasm.WithLockErr(func() (*sqlir.FlatAST, error) {
		loc, lErr := googlesql.NewParseResumeLocationFromString(stmtSQL)
		if lErr != nil {
			return nil, lErr
		}

		out, pErr := googlesql.ParseNextScriptStatement(loc, po)
		if pErr != nil {
			return nil, pErr
		}

		stmt, sErr := out.Statement()
		if sErr != nil {
			return nil, sErr
		}

		return sqlir.ExtractFlatASTLocked(stmtSQL, stmt, tokens, mask)
	})
	wasm.MaybeNudgeGC()
	require.NoError(t, err)

	return flat
}

// TestBQI006ClassifyMatchesPerNodePredicates checks that the linear
// bqi006Classify passes agree with the per-node predicates on every node of
// every expression root, including aggregates, windows, volatile calls,
// lambdas, subqueries, and deep call pyramids.
func TestBQI006ClassifyMatchesPerNodePredicates(t *testing.T) {
	t.Parallel()

	inputs := []string{
		"SELECT SUM(IFNULL(a + b * 2, 0)) + COUNT(IF(c > 1, c, NULL)) AS x FROM t",
		"SELECT ARRAY_LENGTH(ARRAY(SELECT x FROM UNNEST([1, 2]) AS x)) + (a + b + c) AS y FROM t",
		"SELECT SUM(a) OVER (PARTITION BY b ORDER BY c) + ABS(a - b) * ABS(a - b) AS z FROM t",
		"SELECT RAND() + ABS(a - b) + GENERATE_UUID() AS w, ARRAY_FILTER([1, 2], e -> e > a + 1) AS f FROM t",
		"SELECT MAX(CASE WHEN a > 0 THEN SUM(b) ELSE COUNT(*) END) AS m FROM t GROUP BY c",
		"SELECT WITH(v AS a + 1, v * 2) AS q, 'lit' AS s, b'bytes' AS bb FROM t WHERE (a + b) * 2 > (a + b) * 3",
		strings.TrimSuffix(benchdata.DeepNesting(40), ";\n"),
	}

	for _, sql := range inputs {
		a := parseDupFlatAST(t, sql)
		for root := range uint32(len(a.Nodes)) {
			bindable, inAgg := bqi006Classify(a, root)
			for i := root + 1; i < a.Nodes[root].SubtreeEnd; i++ {
				require.Equal(t, oracleBQI006Bindable(a, i), bindable[i-root], "bindable sql=%q root=%d node=%d", sql, root, i)
				require.Equal(t, oracleInsideAggregateBelow(a, root, i), inAgg[i-root], "inAgg sql=%q root=%d node=%d", sql, root, i)
			}
		}
	}
}

// TestBQI006ScalesLinearlyWithNesting asserts allocations grow linearly with
// call-pyramid depth (the per-node predicates were quadratic: about 3.9x per
// doubling).
func TestBQI006ScalesLinearlyWithNesting(t *testing.T) {
	measure := func(depth int) float64 {
		a := parseDupFlatAST(t, strings.TrimSuffix(benchdata.DeepNesting(depth), ";\n"))
		ctx := NewASTContext("d.sql", a.SQL, a, nil, nil, nil, func(Finding) {})
		var selCols []uint32
		for i := range a.Nodes {
			if a.Kind(uint32(i)) == googlesql.ASTNodeKindAstSelectColumn {
				selCols = append(selCols, uint32(i))
			}
		}

		return testing.AllocsPerRun(5, func() {
			for _, id := range selCols {
				checkBQI006Node(ctx, id)
			}
		})
	}

	small, large := measure(100), measure(400)
	ratio := large / small
	t.Logf("allocs depth100=%.0f depth400=%.0f ratio=%.2f", small, large, ratio)
	assert.Less(t, ratio, 6.0, "linear growth is about 4x for 4x depth; quadratic is about 16x")
}
