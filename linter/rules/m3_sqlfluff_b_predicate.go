package rules

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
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

func checkST09Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	joinID := a.Nodes[nodeIdx].Parent
	if joinID == sqlir.InvalidNode || a.Kind(joinID) != googlesql.ASTNodeKindAstJoin {
		return
	}

	order := st09JoinAliasOrder(a, joinID)
	if len(order) < 2 {
		return
	}

	preferLater := false
	if v, ok := ctx.RuleOptions("ST09").String("preferred_first_table_in_join_clause"); ok && strings.EqualFold(v, "later") {
		preferLater = true
	}

	end := a.Nodes[nodeIdx].SubtreeEnd
	for i := nodeIdx + 1; i < end; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstExpressionSubquery:
			i = a.Nodes[i].SubtreeEnd

			continue
		case googlesql.ASTNodeKindAstBinaryExpression:
			checkST09Comparison(ctx, i, order, preferLater)
		default:
		}

		i++
	}
}

// st09JoinAliasOrder maps each lower-cased source alias visible to joinID's ON
// clause to its appearance rank (earlier sources rank lower).
func st09JoinAliasOrder(a *sqlir.FlatAST, joinID uint32) map[string]int {
	var sources []fromSourceInfo
	if parent := a.Nodes[joinID].Parent; parent != sqlir.InvalidNode && a.Kind(parent) == googlesql.ASTNodeKindAstPipeJoin {
		container := a.Nodes[parent].Parent
		if container == sqlir.InvalidNode {
			return nil
		}

		sources = pipeContainerSources(a, container, parent)
		for c := a.Nodes[joinID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			if a.Kind(c) != googlesql.ASTNodeKindAstPipeJoinLhsPlaceholder {
				sources = append(sources, st09DirectSourcesOfChild(a, c)...)
			}
		}
	} else {
		sources = st09DirectSources(a, joinID)
	}

	order := make(map[string]int, len(sources))
	for idx, src := range sources {
		if src.alias == "" {
			continue
		}

		key := strings.ToLower(src.alias)
		if _, dup := order[key]; dup {
			return nil
		}

		order[key] = idx
	}

	return order
}

// st09DirectSources lists the FROM sources under a join tree in appearance
// order, skipping ON/USING clauses.
func st09DirectSources(a *sqlir.FlatAST, joinID uint32) []fromSourceInfo {
	var out []fromSourceInfo
	for c := a.Nodes[joinID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		out = append(out, st09DirectSourcesOfChild(a, c)...)
	}

	return out
}

func st09DirectSourcesOfChild(a *sqlir.FlatAST, c uint32) []fromSourceInfo {
	switch a.Kind(c) {
	case googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin:
		return st09DirectSources(a, c)
	case googlesql.ASTNodeKindAstTablePathExpression,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
		googlesql.ASTNodeKindAstTvf:
		alias := extractNodeAlias(a, c)
		if alias == "" && a.Kind(c) != googlesql.ASTNodeKindAstTableSubquery {
			if pathID := a.ChildByKind(c, googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
				alias = pathTail(a.PathParts(pathID))
			}
		}

		return []fromSourceInfo{{nodeID: c, alias: alias}}
	default:
		return nil
	}
}

func st09OperandAlias(a *sqlir.FlatAST, id uint32, order map[string]int) (int, bool) {
	if a.Kind(id) != googlesql.ASTNodeKindAstPathExpression {
		return 0, false
	}

	parts := a.PathParts(id)
	if len(parts) < 2 {
		return 0, false
	}

	rank, ok := order[strings.ToLower(parts[0])]

	return rank, ok
}

func checkST09Comparison(ctx *ASTContext, binID uint32, order map[string]int, preferLater bool) {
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

func st09SwapEdits(ctx *ASTContext, lhs, rhs uint32, op, mirrored string) ([]EditSpec, bool) {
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

	opIdx := nextNonTriviaSQLToken(a.Tokens, le, rs)
	if opIdx < 0 || a.Tokens[opIdx].Text(ctx.StmtSQL) != op {
		return nil, false
	}

	edits = append(edits, EditSpec{Start: a.Tokens[opIdx].Start, End: a.Tokens[opIdx].End, NewText: mirrored})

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
		!m3bSubtreeIsVolatile(a, lhs) && st10IsColumnish(a, lhs):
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
	return strings.Contains(text, "{{") || strings.Contains(text, "{%") || strings.Contains(text, "{#") ||
		strings.Contains(text, "__bqpls_expr_")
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
