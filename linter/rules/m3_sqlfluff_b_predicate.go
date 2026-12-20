package rules

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// --- ST09: JOIN ON operand order follows table appearance order ---

var st09MirroredOps = map[string]string{
	"=":  "=",
	"!=": "!=",
	"<>": "<>",
	"<":  ">",
	">":  "<",
	"<=": ">=",
	">=": "<=",
}

func checkST09(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil || !ctx.FlatAST.HasKind(googlesql.ASTNodeKindAstJoin) {
		return
	}

	a := ctx.FlatAST
	preferLater := false
	if v, ok := ctx.RuleOptions("ST09").String("preferred_first_table_in_join_clause"); ok && strings.EqualFold(v, "later") {
		preferLater = true
	}

	for i := range a.Nodes {
		id := uint32(i)
		switch a.Kind(id) {
		case googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin:
			if p := a.Nodes[id].Parent; p != sqlir.InvalidNode && st09IsJoinTreeParent(a.Kind(p)) {
				continue
			}

			// Root of a FROM join tree: rank its sources once and check every
			// ON clause of the tree against that order.
			var tree st09JoinTree
			tree.collect(a, id)
			st09CheckOnClauses(ctx, tree.ons, st09RankAliases(tree.sources), preferLater)
		case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
			st09CheckPipeJoins(ctx, id, preferLater)
		default:
		}
	}
}

// st09IsJoinTreeParent reports whether a node of kind k nests a join inside
// a larger join tree (whose root owns the alias order).
func st09IsJoinTreeParent(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin, googlesql.ASTNodeKindAstPipeJoin:
		return true
	default:
		return false
	}
}

// st09JoinTree accumulates the sources (in appearance order) and the ON
// clauses of one join tree, skipping subqueries, which own their join trees.
type st09JoinTree struct {
	sources []fromSourceInfo
	ons     []uint32
}

func (t *st09JoinTree) collect(a *sqlir.FlatAST, id uint32) {
	for c := a.Nodes[id].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin:
			t.collect(a, c)
		case googlesql.ASTNodeKindAstOnClause:
			t.ons = append(t.ons, c)
		default:
			t.sources = st09AppendSource(a, c, t.sources)
		}
	}
}

// st09CheckPipeJoins checks the pipe JOIN stages of a pipe container. The
// sources visible to each stage are threaded through the stages once, so a
// chain of pipe JOINs costs linear time.
func st09CheckPipeJoins(ctx *StmtContext, containerID uint32, preferLater bool) {
	a := ctx.FlatAST
	if a.ChildByKind(containerID, googlesql.ASTNodeKindAstPipeJoin) == sqlir.InvalidNode {
		return
	}

	var sources []fromSourceInfo
	if a.Kind(containerID) == googlesql.ASTNodeKindAstSubpipeline {
		sources = subpipelineInitialSources(a, containerID)
	}

	var ranks st09Ranks
	for c := a.Nodes[containerID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstPipeJoin {
			next := stepPipeSources(a, c, sources)
			if !st09SameSources(next, sources) {
				ranks.reset()
			}

			sources = next

			continue
		}

		joinID := a.ChildByKind(c, googlesql.ASTNodeKindAstJoin)
		if joinID == sqlir.InvalidNode {
			continue
		}

		var tree st09JoinTree
		tree.collect(a, joinID)
		ranks.extend(sources)
		st09CheckOnClauses(ctx, tree.ons, ranks.with(tree.sources), preferLater)
		// Same sources as appendPipeJoinSources, appended in place.
		sources = append(sources, collectFromSources(a, joinID)...)
	}
}

// st09SameSources reports whether next is prev unchanged (same backing array
// and length), so incremental ranks stay valid.
func st09SameSources(next, prev []fromSourceInfo) bool {
	return len(next) == len(prev) && (len(next) == 0 || &next[0] == &prev[0])
}

// st09Ranks incrementally ranks the lower-cased aliases of a growing source
// list; a duplicate alias makes the order ambiguous.
type st09Ranks struct {
	order map[string]int
	n     int
	dup   bool
}

func (r *st09Ranks) reset() {
	*r = st09Ranks{}
}

func (r *st09Ranks) extend(sources []fromSourceInfo) {
	if r.order == nil {
		r.order = make(map[string]int, len(sources))
	}

	for ; r.n < len(sources); r.n++ {
		r.dup = r.add(r.order, sources[r.n].alias, r.n) || r.dup
	}
}

func (*st09Ranks) add(order map[string]int, alias string, rank int) (dup bool) {
	if alias == "" {
		return false
	}

	key := strings.ToLower(alias)
	if _, seen := order[key]; seen {
		return true
	}

	order[key] = rank

	return false
}

// with returns the ranks extended by extra (ranked after the current
// sources) without copying or mutating r; the order is empty when any alias
// is duplicated.
func (r *st09Ranks) with(extra []fromSourceInfo) st09Order {
	if r.dup {
		return st09Order{}
	}

	ext := make(map[string]int, len(extra))
	for i, src := range extra {
		if src.alias == "" {
			continue
		}

		if _, seen := r.order[strings.ToLower(src.alias)]; seen || r.add(ext, src.alias, r.n+i) {
			return st09Order{}
		}
	}

	return st09Order{base: r.order, extra: ext}
}

// st09Order maps lower-cased source aliases to appearance ranks (earlier
// sources rank lower) as a base map plus a small extension.
type st09Order struct {
	base, extra map[string]int
}

func (o st09Order) size() int { return len(o.base) + len(o.extra) }

func (o st09Order) rank(key string) (int, bool) {
	if v, ok := o.extra[key]; ok {
		return v, true
	}

	v, ok := o.base[key]

	return v, ok
}

// st09RankAliases ranks sources in appearance order; the order is empty
// when an alias is duplicated.
func st09RankAliases(sources []fromSourceInfo) st09Order {
	var r st09Ranks
	r.extend(sources)
	if r.dup {
		return st09Order{}
	}

	return st09Order{base: r.order}
}

// st09CheckOnClauses checks the comparisons of each ON clause against order.
// Subqueries are skipped: their joins are checked against their own order.
func st09CheckOnClauses(ctx *StmtContext, ons []uint32, order st09Order, preferLater bool) {
	if order.size() < 2 {
		return
	}

	a := ctx.FlatAST
	for _, on := range ons {
		end := a.Nodes[on].SubtreeEnd
		for i := on + 1; i < end; {
			switch a.Kind(i) {
			case googlesql.ASTNodeKindAstExpressionSubquery, googlesql.ASTNodeKindAstQuery:
				i = a.Nodes[i].SubtreeEnd

				continue
			case googlesql.ASTNodeKindAstBinaryExpression:
				checkST09Comparison(ctx, i, order, preferLater)
			default:
			}

			i++
		}
	}
}

func st09DirectSourcesOfChild(a *sqlir.FlatAST, c uint32) []fromSourceInfo {
	return st09AppendSource(a, c, nil)
}

// st09AppendSource appends the FROM sources of join child c to out. It
// accumulates into one slice, so deep left-nested join chains stay linear.
func st09AppendSource(a *sqlir.FlatAST, c uint32, out []fromSourceInfo) []fromSourceInfo {
	switch a.Kind(c) {
	case googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin:
		for gc := a.Nodes[c].FirstChild; gc != sqlir.InvalidNode; gc = a.Nodes[gc].NextSibling {
			out = st09AppendSource(a, gc, out)
		}

		return out
	case googlesql.ASTNodeKindAstTablePathExpression,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
		googlesql.ASTNodeKindAstTvf:
		alias := extractNodeAlias(a, c)
		if alias == "" && a.Kind(c) != googlesql.ASTNodeKindAstTableSubquery {
			if pathID := a.ChildByKind(c, googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
				alias = pathTail(normalizeTablePathParts(a.PathParts(pathID)))
			}
		}

		return append(out, fromSourceInfo{nodeID: c, alias: alias})
	default:
		return out
	}
}

func st09OperandAlias(a *sqlir.FlatAST, id uint32, order st09Order) (int, bool) {
	if a.Kind(id) != googlesql.ASTNodeKindAstPathExpression {
		return 0, false
	}

	parts := a.PathParts(id)
	if len(parts) < 2 {
		return 0, false
	}

	return order.rank(strings.ToLower(parts[0]))
}

func checkST09Comparison(ctx *StmtContext, binID uint32, order st09Order, preferLater bool) {
	a := ctx.FlatAST
	op := a.Payload(binID)
	mirrored, ok := st09MirroredOps[op]
	if !ok || a.Nodes[binID].Flags&sqlir.FlagIsNot != 0 {
		return
	}

	lhs := a.Nodes[binID].FirstChild
	if lhs == sqlir.InvalidNode {
		return
	}

	rhs := a.Nodes[lhs].NextSibling
	if rhs == sqlir.InvalidNode || a.Nodes[rhs].NextSibling != sqlir.InvalidNode {
		return
	}

	lRank, ok1 := st09OperandAlias(a, lhs, order)
	rRank, ok2 := st09OperandAlias(a, rhs, order)
	if !ok1 || !ok2 || lRank == rRank || (lRank < rRank) != preferLater {
		return
	}

	edits, ok := st09SwapEdits(ctx, lhs, rhs, op, mirrored)
	if !ok {
		return
	}

	want := "earlier"
	if preferLater {
		want = "later"
	}

	ctx.Report(Finding{
		Code:    "ST09",
		Span:    nodeSpan(a, binID),
		Message: fmt.Sprintf("JOIN condition should reference the %s table first", want),
		Fixes: []FixSpec{{
			Description:   "Swap JOIN condition operands",
			Applicability: m3bApplicability(a.Tokens, ApplicabilitySafe, edits),
			Edits:         edits,
		}},
	})
}

func st09SwapEdits(ctx *StmtContext, lhs, rhs uint32, op, mirrored string) ([]EditSpec, bool) {
	a := ctx.FlatAST
	ls, le := m3bOuterSpan(a, lhs)
	rs, re := m3bOuterSpan(a, rhs)
	edits := []EditSpec{
		{Start: ls, End: le, NewText: ctx.StmtSQL[rs:re]},
		{Start: rs, End: re, NewText: ctx.StmtSQL[ls:le]},
	}

	if mirrored == op {
		return edits, true
	}

	opIdx := syntax.NextNonTriviaToken(a.Tokens, le, rs)
	if opIdx < 0 || a.Tokens[opIdx].Text(ctx.StmtSQL) != op {
		return nil, false
	}

	edits = append(edits, EditSpec{Start: int(a.Tokens[opIdx].Start), End: int(a.Tokens[opIdx].End), NewText: mirrored})

	return edits, true
}

// --- ST10: Constant predicate (tautological or contradictory comparison) ---

var st10ComparisonOps = map[string]bool{
	"=": true, "!=": true, "<>": true, "<": true, ">": true, "<=": true, ">=": true,
}

func checkST10Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	op := a.Payload(nodeIdx)
	if !st10ComparisonOps[op] {
		return
	}

	lhs := a.Nodes[nodeIdx].FirstChild
	if lhs == sqlir.InvalidNode {
		return
	}

	rhs := a.Nodes[lhs].NextSibling
	if rhs == sqlir.InvalidNode || a.Nodes[rhs].NextSibling != sqlir.InvalidNode {
		return
	}

	var msg string
	switch {
	case st10IsLiteral(a, lhs) && st10IsLiteral(a, rhs):
		if (ctx.JinjaControlFlow && st10IsTemplatingIdiom(a, op, lhs, rhs)) || st10IsDMLPlaceholder(a, nodeIdx) ||
			st10IsTemplated(a.Text(lhs)) || st10IsTemplated(a.Text(rhs)) {
			return
		}

		msg = fmt.Sprintf("comparison between constants %q always yields the same result", a.Text(nodeIdx))
	case op != "!=" && op != "<>" && !st10IsLiteral(a, lhs) && sqlir.EqualSubtree(a, lhs, rhs) &&
		!m3bSubtreeIsVolatile(a, ctx.ScriptTempTables, lhs) && st10IsColumnish(a, lhs):
		msg = fmt.Sprintf("expression compared with itself in %q; likely a mistyped column", a.Text(nodeIdx))
	default:
		return
	}

	ctx.Report(Finding{
		Code:    "ST10",
		Span:    nodeSpan(a, nodeIdx),
		Message: msg,
	})
}

func st10IsLiteral(a *sqlir.FlatAST, id uint32) bool {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstStringLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBytesLiteral,
		googlesql.ASTNodeKindAstDateOrTimeLiteral:
		return true
	default:
		return false
	}
}

// st10IsTemplated reports literal text produced by Jinja substitution, whose
// rendered value is unknown until templating ('{{ target.name }}' = 'prod').
func st10IsTemplated(text string) bool {
	return syntax.HasJinjaDelimiters(text) || strings.Contains(text, "__bqpls_expr_")
}

// st10IsColumnish restricts self-comparison findings to column references and
// field accesses, the shapes produced by mistyped qualifiers or names.
func st10IsColumnish(a *sqlir.FlatAST, id uint32) bool {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstPathExpression, googlesql.ASTNodeKindAstDotIdentifier:
		return !st10IsTemplated(a.Text(id))
	default:
		return false
	}
}

// st10IsTemplatingIdiom matches 1 = 1 and 1 = 0 (and 0 = 1), the scaffolding
// predicates that Jinja templates append conditional clauses to
// (WHERE 1 = 1 {% if %} AND ... {% endif %}). They are exempt only in
// statements with Jinja control flow, where the rendered predicate is not
// constant; in plain SQL they are dead code that TRUE / FALSE spells directly,
// so ST10 flags them as the roadmap contract requires. SQLFluff exempts them
// everywhere.
func st10IsTemplatingIdiom(a *sqlir.FlatAST, op string, lhs, rhs uint32) bool {
	if op != "=" || a.Kind(lhs) != googlesql.ASTNodeKindAstIntLiteral || a.Kind(rhs) != googlesql.ASTNodeKindAstIntLiteral {
		return false
	}

	l, r := strings.TrimSpace(a.Text(lhs)), strings.TrimSpace(a.Text(rhs))

	return (l == "1" && (r == "1" || r == "0")) || (l == "0" && r == "1")
}

// st10IsDMLPlaceholder exempts a constant comparison that forms the entire
// mandatory WHERE predicate of an UPDATE/DELETE (the WHERE TRUE idiom) or the
// whole MERGE ON condition (the ON FALSE insert-only idiom).
func st10IsDMLPlaceholder(a *sqlir.FlatAST, id uint32) bool {
	parent := a.Nodes[id].Parent
	if parent == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(parent) {
	case googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstUpdateStatement,
		googlesql.ASTNodeKindAstMergeStatement:
		return true
	case googlesql.ASTNodeKindAstWhereClause:
		gp := a.Nodes[parent].Parent

		return gp != sqlir.InvalidNode && (a.Kind(gp) == googlesql.ASTNodeKindAstDeleteStatement ||
			a.Kind(gp) == googlesql.ASTNodeKindAstUpdateStatement)
	default:
		return false
	}
}
