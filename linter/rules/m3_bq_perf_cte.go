package rules

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/sqlir"
)

// --- BQP008: Heavy CTE evaluated by multiple consumers ---

func checkBQP008(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if !a.HasKind(googlesql.ASTNodeKindAstWithClause) {
		return
	}

	ctes := a.Scope().CTEs()
	if len(ctes) == 0 {
		return
	}

	opts := loadBQP008Options(ctx.RuleOptions("BQP008"))
	var ev cteEvaluationCounter
	ev.init(a, ctes)
	for i, cte := range ctes {
		if cte.IsRecursive || bqp008InUnsplittableBody(a, cte.EntryNode) {
			continue
		}

		n := ev.evaluationsIdx(i)
		if n < opts.minConsumers {
			continue
		}

		reason, heavy := heavyQueryReason(a, cte.QueryNode)
		if !heavy && opts.requireHeavyOp {
			continue
		}

		subject := fmt.Sprintf("CTE %s is consumed %s", cte.Name, timesPhrase(n))
		if heavy {
			subject = fmt.Sprintf("CTE %s performs %s and its result is consumed %s", cte.Name, reason, timesPhrase(n))
		}

		ctx.Report(Finding{
			Code:    "BQP008",
			Span:    nodeSpan(a, cte.NameNode),
			Message: subject + "; BigQuery recomputes a non-recursive CTE for every reference, so materialize it once into a TEMP table",
		})
	}
}

type bqp008Options struct {
	minConsumers   int
	requireHeavyOp bool
}

// loadBQP008Options reads [lint.rules.bqp008]: min_consumers (default 2) and
// require_heavy_op (default true).
func loadBQP008Options(opts bqconfig.RuleOptions) bqp008Options {
	cfg := bqp008Options{minConsumers: 2, requireHeavyOp: true}
	if v, ok := opts.Int("min_consumers"); ok && v >= 1 {
		cfg.minConsumers = v
	}

	if v, ok := opts.Bool("require_heavy_op"); ok {
		cfg.requireHeavyOp = v
	}

	return cfg
}

// bqp008InUnsplittableBody reports whether a CTE lives in a body that cannot
// be split into a TEMP table: views, table functions, and SQL UDFs.
func bqp008InUnsplittableBody(a *sqlir.FlatAST, entryNode uint32) bool {
	return hasAncestorKind(a, entryNode,
		googlesql.ASTNodeKindAstCreateViewStatement,
		googlesql.ASTNodeKindAstCreateMaterializedViewStatement,
		googlesql.ASTNodeKindAstCreateTableFunctionStatement,
		googlesql.ASTNodeKindAstCreateFunctionStatement,
	)
}

// cteEvaluationCounter computes how many row-producing consumers read each
// CTE body: one per reference from the outer query, multiplied through the
// count of any CTE that contains the reference. Unreferenced CTEs count zero.
type cteEvaluationCounter struct {
	a           *sqlir.FlatAST
	ctes        []sqlir.CTEEntry
	entryIdx    map[uint32]int
	refs        [][]uint32
	memo        []int
	visiting    []bool
	memoBuf     [16]int
	visitingBuf [16]bool
	refsBuf     [16][]uint32
	refNodesBuf [32]uint32
}

func (ev *cteEvaluationCounter) init(a *sqlir.FlatAST, ctes []sqlir.CTEEntry) {
	n := len(ctes)
	ev.a = a
	ev.ctes = ctes
	if n <= len(ev.memoBuf) {
		ev.memo = ev.memoBuf[:n]
		ev.visiting = ev.visitingBuf[:n]
		ev.refs = ev.refsBuf[:n]
	} else {
		ev.memo = make([]int, n)
		ev.visiting = make([]bool, n)
		ev.refs = make([][]uint32, n)
		ev.entryIdx = make(map[uint32]int, n)
		for i, cte := range ctes {
			ev.entryIdx[cte.EntryNode] = i
		}
	}

	for i := range n {
		ev.memo[i] = -1
	}

	refUsed := 0
	for _, ref := range a.Scope().TableRefs() {
		if len(ref.Parts) != 1 {
			continue
		}

		cte, ok := a.Scope().LookupCTE(ref.Parts[0], ref.Node)
		if !ok {
			continue
		}

		idx := ev.indexOf(cte.EntryNode)
		if idx < 0 {
			continue
		}

		if ev.refs[idx] == nil && refUsed < len(ev.refNodesBuf) {
			ev.refNodesBuf[refUsed] = ref.Node
			ev.refs[idx] = ev.refNodesBuf[refUsed : refUsed+1 : refUsed+1]
			refUsed++
		} else {
			ev.refs[idx] = append(ev.refs[idx], ref.Node)
		}
	}
}

func (ev *cteEvaluationCounter) indexOf(entryNode uint32) int {
	if ev.entryIdx != nil {
		if idx, ok := ev.entryIdx[entryNode]; ok {
			return idx
		}

		return -1
	}

	for i := range ev.ctes {
		if ev.ctes[i].EntryNode == entryNode {
			return i
		}
	}

	return -1
}

func (ev *cteEvaluationCounter) evaluationsIdx(idx int) int {
	if ev.memo[idx] >= 0 {
		return ev.memo[idx]
	}

	if ev.visiting[idx] {
		return 1
	}

	ev.visiting[idx] = true
	entryNode := ev.ctes[idx].EntryNode
	total := 0
	for _, ref := range ev.refs[idx] {
		if isReductionConsumer(ev.a, ref) {
			// A grand-total consumer (aggregate without GROUP BY) re-reads the
			// CTE for a single row; the share-of-total idiom is not reported.
			continue
		}

		total += ev.contextEvaluations(ref, entryNode)
	}

	ev.visiting[idx] = false
	ev.memo[idx] = total

	return total
}

// contextEvaluations returns how often the query containing refNode runs.
func (ev *cteEvaluationCounter) contextEvaluations(refNode, self uint32) int {
	a := ev.a
	for cur := a.Nodes[refNode].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		if a.Kind(cur) != googlesql.ASTNodeKindAstWithClauseEntry {
			continue
		}

		idx := ev.indexOf(cur)
		if idx < 0 {
			continue
		}

		if cur == self {
			// Self-reference inside a recursive CTE body.
			return 0
		}

		return ev.evaluationsIdx(idx)
	}

	return 1
}

// heavyQueryReason reports the first shuffle-inducing operator inside queryID:
// a join of two relations, aggregation, window, set operation, or DISTINCT.
func heavyQueryReason(a *sqlir.FlatAST, queryID uint32) (string, bool) {
	if queryID == sqlir.InvalidNode {
		return "", false
	}

	end := a.Nodes[queryID].SubtreeEnd
	for i := queryID; i < end; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstJoin:
			if joinShuffles(a, i) {
				return "a JOIN", true
			}
		case googlesql.ASTNodeKindAstGroupBy:
			return "a GROUP BY", true
		case googlesql.ASTNodeKindAstPipeAggregate:
			sel := a.ChildByKind(i, googlesql.ASTNodeKindAstSelect)
			if sel != sqlir.InvalidNode && a.ChildByKind(sel, googlesql.ASTNodeKindAstGroupBy) != sqlir.InvalidNode {
				return "a GROUP BY", true
			}
		case googlesql.ASTNodeKindAstAnalyticFunctionCall:
			return "a window function", true
		case googlesql.ASTNodeKindAstSetOperation, googlesql.ASTNodeKindAstPipeSetOperation:
			return "a set operation", true
		case googlesql.ASTNodeKindAstPipeDistinct:
			return "DISTINCT", true
		case googlesql.ASTNodeKindAstSelect:
			if a.Nodes[i].Flags&sqlir.FlagDistinct != 0 {
				return "DISTINCT", true
			}
		default:
		}
	}

	return "", false
}

// joinShuffles reports whether joinID combines two relations, as opposed to
// expanding a correlated array of its left input.
func joinShuffles(a *sqlir.FlatAST, joinID uint32) bool {
	lhs, rhs, ok := joinOperands(a, joinID)
	if !ok || isUnnestTableExpr(a, rhs) {
		return false
	}

	if a.Kind(rhs) == googlesql.ASTNodeKindAstTablePathExpression {
		parts := a.PathParts(a.ChildByKind(rhs, googlesql.ASTNodeKindAstPathExpression))
		if len(parts) > 1 {
			if _, correlated := relationAliases(a, lhs)[strings.ToLower(parts[0])]; correlated {
				return false
			}
		}
	}

	return true
}

// isReductionConsumer reports whether the query reading refNode aggregates it
// into a single row (aggregates without GROUP BY).
func isReductionConsumer(a *sqlir.FlatAST, refNode uint32) bool {
	cur := refNode
	for {
		p := a.Nodes[cur].Parent
		if p == sqlir.InvalidNode {
			return false
		}

		switch a.Kind(p) {
		case googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin, googlesql.ASTNodeKindAstFromClause:
			cur = p

			continue
		case googlesql.ASTNodeKindAstSelect:
			return a.ChildByKind(p, googlesql.ASTNodeKindAstGroupBy) == sqlir.InvalidNode &&
				selectHasDirectAggregate(a, p) &&
				!isCorrelatedSubqueryQuery(a, a.Nodes[p].Parent)
		case googlesql.ASTNodeKindAstFromQuery, googlesql.ASTNodeKindAstPipeJoin:
			return pipeReducesAfter(a, p) && !isCorrelatedSubqueryQuery(a, a.Nodes[p].Parent)
		default:
			return false
		}
	}
}

// isCorrelatedSubqueryQuery reports whether queryID is the body of a
// correlated expression subquery, which BigQuery decorrelates into a grouped
// join rather than a single-row reduction.
func isCorrelatedSubqueryQuery(a *sqlir.FlatAST, queryID uint32) bool {
	if queryID == sqlir.InvalidNode || a.Kind(queryID) != googlesql.ASTNodeKindAstQuery {
		return false
	}

	p := a.Nodes[queryID].Parent

	return p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstExpressionSubquery && subqueryIsCorrelatedAST(a, queryID)
}

// pipeReducesAfter reports whether the first AGGREGATE following stageID in
// its pipeline has no GROUP BY.
func pipeReducesAfter(a *sqlir.FlatAST, stageID uint32) bool {
	for sib := a.Nodes[stageID].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
		if a.Kind(sib) != googlesql.ASTNodeKindAstPipeAggregate {
			continue
		}

		sel := a.ChildByKind(sib, googlesql.ASTNodeKindAstSelect)

		return sel != sqlir.InvalidNode && a.ChildByKind(sel, googlesql.ASTNodeKindAstGroupBy) == sqlir.InvalidNode
	}

	return false
}

func timesPhrase(n int) string {
	if n == 1 {
		return "once"
	}

	return fmt.Sprintf("%d times", n)
}
