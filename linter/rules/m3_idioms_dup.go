package rules

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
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

func checkBQI006Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	root := bqi006Root(a, nodeIdx)
	if root == sqlir.InvalidNode || len(a.ExprHashes) != len(a.Nodes) {
		return
	}

	// Any two equal subexpressions strictly inside root are disjoint (a strict
	// descendant has fewer nodes than its ancestor). Since min_nodes >= 2,
	// root needs at least 2*2+1 = 5 nodes before reading options.
	end := a.Nodes[root].SubtreeEnd
	if int(end-root) < 5 {
		return
	}

	minNodes := bqi006DefaultMinNodes
	if v, ok := ctx.RuleOptions("BQI006").Int("min_nodes"); ok && v >= 2 {
		minNodes = v
	}

	if int(end-root) < 2*minNodes+1 {
		return
	}

	if !bqi006MayHaveDuplicateHash(a, root, end, minNodes) {
		return
	}

	// Lambdas and nested WITH() scopes make textual hoisting unsound.
	for i := root; i < end; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstLambda, googlesql.ASTNodeKindAstWithExpression,
			googlesql.ASTNodeKindAstExpressionSubquery:
			return
		default:
		}
	}

	bindable, inAgg := bqi006Classify(a, root)
	groups := make(map[uint64][]uint32)
	var order []uint64
	for i := root + 1; i < end; i++ {
		if int(a.Nodes[i].SubtreeEnd-i) < minNodes || !bindable[i-root] || inAgg[i-root] {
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
			SourceSpans:   []syntax.ByteSpan{{Start: rootStart, End: rootEnd}},
		}},
	})
}

// bqi006MayHaveDuplicateHash performs a zero-allocation early check for whether
// root's descendants contain at least two candidate subtrees (size >= minNodes)
// with the same structural hash. When more than 32 candidate subtrees exist, it
// conservatively returns true so the full hash-map pass handles them.
func bqi006MayHaveDuplicateHash(a *sqlir.FlatAST, root, end uint32, minNodes int) bool {
	var seen [32]uint64
	n := 0
	for i := root + 1; i < end; i++ {
		if int(a.Nodes[i].SubtreeEnd-i) < minNodes {
			continue
		}

		h := a.ExprHashes[i]
		for j := range n {
			if seen[j] == h {
				return true
			}
		}

		if n == len(seen) {
			return true
		}

		seen[n] = h
		n++
	}

	return false
}

// bqi006Classify computes, for every node of root's subtree (indexed by
// id - root), bqi006Bindable and insideAggregateBelow in two linear passes:
// a reverse-preorder pass propagates disqualifying descendants upward, and a
// preorder pass propagates enclosing aggregate calls downward. Calling the
// per-node predicates in a loop costs O(nodes x depth) on nested calls.
func bqi006Classify(a *sqlir.FlatAST, root uint32) (bindable, inAgg []bool) {
	end := a.Nodes[root].SubtreeEnd
	n := int(end - root)
	tainted := make([]bool, n) // subtree contains a node that blocks binding
	isAgg := make([]bool, n)
	bindable = make([]bool, n)
	inAgg = make([]bool, n)

	for i := end - 1; ; i-- {
		k := i - root
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstAnalyticFunctionCall, googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstLambda, googlesql.ASTNodeKindAstWithExpression,
			googlesql.ASTNodeKindAstStar:
			tainted[k] = true
		case googlesql.ASTNodeKindAstFunctionCall:
			name, _ := functionCallNameAndArgs(a, i)
			tainted[k] = isVolatileFunctionName(name)
			isAgg[k] = isAggregateFunctionName(name)
		default:
		}

		for c := a.Nodes[i].FirstChild; c != sqlir.InvalidNode && !tainted[k]; c = a.Nodes[c].NextSibling {
			tainted[k] = tainted[c-root]
		}

		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstPathExpression, googlesql.ASTNodeKindAstIdentifier,
			googlesql.ASTNodeKindAstNamedArgument, googlesql.ASTNodeKindAstAlias,
			googlesql.ASTNodeKindAstWindowSpecification, googlesql.ASTNodeKindAstOrderBy,
			googlesql.ASTNodeKindAstStringLiteral, googlesql.ASTNodeKindAstBytesLiteral:
		default:
			bindable[k] = !tainted[k]
		}

		if i == root {
			break
		}
	}

	for i := root + 1; i < end; i++ {
		p := a.Nodes[i].Parent - root
		inAgg[i-root] = isAgg[p] || (p != 0 && inAgg[p])
	}

	return bindable, inAgg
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
	runes := []rune(s)
	if len(runes) > maxLen {
		if maxLen <= 3 {
			return "..."
		}

		return string(runes[:maxLen-3]) + "..."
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
			SourceSpans:   []syntax.ByteSpan{nodeSpan(a, group[0])},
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
