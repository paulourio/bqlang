package rules

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
)

// --- BQI006: duplicated composite subexpressions -> WITH(v AS expr, ...) ---

const bqi006DefaultMinNodes = 6

// bqi006Root returns the expression rooted under a select column, WHERE,
// HAVING, or QUALIFY clause node, or InvalidNode.
func bqi006Root(a *sqlir.FlatAST, nodeIdx uint32) uint32 {
	expr := a.Nodes[nodeIdx].FirstChild
	if expr == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	switch a.Kind(expr) {
	case googlesql.ASTNodeKindAstStar, googlesql.ASTNodeKindAstStarWithModifiers,
		googlesql.ASTNodeKindAstDotStar, googlesql.ASTNodeKindAstDotStarWithModifiers,
		googlesql.ASTNodeKindAstAlias:
		return sqlir.InvalidNode
	default:
	}

	return expr
}

// bqi006Bindable reports whether subtree id can be bound once in WITH(): it
// must be a composite expression free of window calls, subqueries, scoped
// bindings (lambdas, nested WITH), and volatile calls whose repeated
// evaluation differs from a single binding.
func bqi006Bindable(a *sqlir.FlatAST, id uint32) bool {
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

// insideAggregateBelow reports whether id sits inside an aggregate call's
// argument list strictly below root. Such occurrences are evaluated per input
// row and cannot be hoisted into a group-level WITH() binding.
func insideAggregateBelow(a *sqlir.FlatAST, root, id uint32) bool {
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

func checkBQI006Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	root := bqi006Root(a, nodeIdx)
	if root == sqlir.InvalidNode || len(a.ExprHashes) != len(a.Nodes) {
		return
	}

	minNodes := bqi006DefaultMinNodes
	if v, ok := ctx.RuleOptions("BQI006").Int("min_nodes"); ok && v >= 2 {
		minNodes = v
	}

	// Lambdas and nested WITH() scopes make textual hoisting unsound.
	end := a.Nodes[root].SubtreeEnd
	for i := root; i < end; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstLambda, googlesql.ASTNodeKindAstWithExpression,
			googlesql.ASTNodeKindAstExpressionSubquery:
			return
		default:
		}
	}

	groups := make(map[uint64][]uint32)
	var order []uint64
	for i := root + 1; i < end; i++ {
		if int(a.Nodes[i].SubtreeEnd-i) < minNodes || !bqi006Bindable(a, i) || insideAggregateBelow(a, root, i) {
			continue
		}

		h := a.ExprHashes[i]
		if _, seen := groups[h]; !seen {
			order = append(order, h)
		}

		groups[h] = append(groups[h], i)
	}

	best := bqi006BestGroup(a, groups, order)
	if len(best) < 2 {
		return
	}

	name := uniqueIdentifier(a, "v")
	dup := best[0]
	rootStart, rootEnd := int(a.Nodes[root].Start), int(a.Nodes[root].End)
	var b strings.Builder
	cursor := rootStart
	for _, occ := range best {
		b.WriteString(a.SQL[cursor:a.Nodes[occ].Start])
		b.WriteString(name)
		cursor = int(a.Nodes[occ].End)
	}

	b.WriteString(a.SQL[cursor:rootEnd])

	kwWith := formatter.FormatKeyword("WITH", ctx.PrintOpts)
	kwAs := formatter.FormatKeyword("AS", ctx.PrintOpts)
	newText := kwWith + "(" + name + " " + kwAs + " " + a.Text(dup) + ", " + b.String() + ")"

	ctx.Report(Finding{
		Span: nodeSpan(a, best[1]),
		Message: fmt.Sprintf(
			"subexpression %s is repeated %d times; bind it once with WITH(%s AS ..., ...)",
			abbreviateSQL(a.Text(dup), 60), len(best), name,
		),
		Fixes: []FixSpec{{
			Description:   "Factor the repeated subexpression into an inline WITH() binding",
			Applicability: ApplicabilityDisplayOnly,
			Edits:         []EditSpec{{Start: rootStart, End: rootEnd, NewText: newText}},
		}},
	})
}

// bqi006BestGroup verifies hash groups structurally and returns the
// occurrences of the largest duplicated subtree, in source order.
func bqi006BestGroup(a *sqlir.FlatAST, groups map[uint64][]uint32, order []uint64) []uint32 {
	var best []uint32
	bestSize := uint32(0)
	for _, h := range order {
		cands := groups[h]
		if len(cands) < 2 {
			continue
		}

		rep := cands[0]
		same := []uint32{rep}
		for _, c := range cands[1:] {
			if sqlir.EqualSubtree(a, rep, c) {
				same = append(same, c)
			}
		}

		size := a.Nodes[rep].SubtreeEnd - rep
		if len(same) >= 2 && size > bestSize {
			best, bestSize = same, size
		}
	}

	return best
}

// uniqueIdentifier returns base, or base followed by a number, such that the
// result collides (case-insensitively) with no identifier in the statement.
func uniqueIdentifier(a *sqlir.FlatAST, base string) string {
	used := make(map[string]struct{})
	for i := range a.Nodes {
		if a.Kind(uint32(i)) == googlesql.ASTNodeKindAstIdentifier {
			used[strings.ToLower(identValue(a, uint32(i)))] = struct{}{}
		}
	}

	if _, taken := used[base]; !taken {
		return base
	}

	for n := 1; ; n++ {
		cand := base + strconv.Itoa(n)
		if _, taken := used[cand]; !taken {
			return cand
		}
	}
}

func abbreviateSQL(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxLen {
		return s[:maxLen-3] + "..."
	}

	return s
}

// --- BQI007: repeated identical OVER (...) specs -> WINDOW w AS (...) ---

func checkBQI007Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	sel := nodeIdx
	list := a.ChildByKind(sel, googlesql.ASTNodeKindAstSelectList)
	if list == sqlir.InvalidNode {
		return
	}

	var specs []uint32
	end := a.Nodes[list].SubtreeEnd
	for i := list; i < end; i++ {
		if isExpressionBoundary(a.Kind(i)) {
			i = a.Nodes[i].SubtreeEnd - 1

			continue
		}

		if a.Kind(i) != googlesql.ASTNodeKindAstAnalyticFunctionCall {
			continue
		}

		spec := a.ChildByKind(i, googlesql.ASTNodeKindAstWindowSpecification)
		if spec != sqlir.InvalidNode && windowSpecHasClauses(a, spec) {
			specs = append(specs, spec)
		}
	}

	group := largestEqualGroup(a, specs)
	if len(group) < 2 {
		return
	}

	existing := a.ChildByKind(sel, googlesql.ASTNodeKindAstWindowClause)
	name := uniqueIdentifier(a, "w")
	specText := a.Text(group[0])
	kwAs := formatter.FormatKeyword("AS", ctx.PrintOpts)

	edits := make([]EditSpec, 0, len(group)+1)
	for _, s := range group {
		edits = append(edits, EditSpec{Start: int(a.Nodes[s].Start), End: int(a.Nodes[s].End), NewText: name})
	}

	insertAt := int(a.Nodes[sel].End)
	insertText := " " + formatter.FormatKeyword("WINDOW", ctx.PrintOpts) + " " + name + " " + kwAs + " " + specText
	if existing != sqlir.InvalidNode {
		insertAt = int(a.Nodes[existing].End)
		insertText = ", " + name + " " + kwAs + " " + specText
	}

	edits = mergeInsertion(edits, insertAt, insertText)

	ctx.Report(Finding{
		Span: nodeSpan(a, group[1]),
		Message: fmt.Sprintf(
			"window specification %s is repeated %d times; define it once in a WINDOW clause",
			abbreviateSQL(specText, 60), len(group),
		),
		Fixes: []FixSpec{{
			Description:   fmt.Sprintf("Name the window %s in a WINDOW clause and reference it with OVER %s", name, name),
			Applicability: ApplicabilityUnsafe,
			Edits:         edits,
		}},
	})
}

// windowSpecHasClauses reports whether spec carries PARTITION BY, ORDER BY,
// or a frame (not an empty OVER () or a bare named-window reference).
func windowSpecHasClauses(a *sqlir.FlatAST, spec uint32) bool {
	for c := a.Nodes[spec].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstPartitionBy, googlesql.ASTNodeKindAstOrderBy, googlesql.ASTNodeKindAstWindowFrame:
			return true
		default:
		}
	}

	return false
}

// largestEqualGroup partitions ids by structural equality and returns the
// largest class (first in source order on ties).
func largestEqualGroup(a *sqlir.FlatAST, ids []uint32) []uint32 {
	var best []uint32
	used := make([]bool, len(ids))
	for i, id := range ids {
		if used[i] {
			continue
		}

		cls := []uint32{id}
		for j := i + 1; j < len(ids); j++ {
			if !used[j] && sqlir.EqualSubtree(a, id, ids[j]) {
				used[j] = true
				cls = append(cls, ids[j])
			}
		}

		if len(cls) > len(best) {
			best = cls
		}
	}

	return best
}

// mergeInsertion adds a zero-width insertion at off, folding it into an
// existing edit that ends exactly at off so edits never touch.
func mergeInsertion(edits []EditSpec, off int, text string) []EditSpec {
	for i := range edits {
		if edits[i].End == off {
			edits[i].NewText += text

			return edits
		}
	}

	edits = append(edits, EditSpec{Start: off, End: off, NewText: text})
	sort.SliceStable(edits, func(i, j int) bool { return edits[i].Start < edits[j].Start })

	return edits
}
