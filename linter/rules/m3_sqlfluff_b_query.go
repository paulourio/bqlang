package rules

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// --- ST05: Derived-table subqueries in FROM / JOIN -> CTE ---

func checkST05Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if hasAncestorKind(a, nodeIdx, googlesql.ASTNodeKindAstTvf, googlesql.ASTNodeKindAstTvfArgument) {
		return
	}

	position := st05Position(a, nodeIdx)
	// The roadmap contract covers FROM and JOIN derived tables, so the
	// default is "both" rather than SQLFluff's "join"; the rule is opt-in.
	forbid := "both"
	if v, ok := ctx.RuleOptions("ST05").String("forbid_subquery_in"); ok && v != "" {
		forbid = strings.ToLower(v)
	}

	if forbid != "both" && forbid != position {
		return
	}

	var fixes []FixSpec
	if !st05HasNestedDerivedTable(a, nodeIdx) {
		fixes = st05Fixes(ctx, nodeIdx)
	}

	ctx.Report(Finding{
		Code:    "ST05",
		Span:    nodeSpan(a, nodeIdx),
		Message: fmt.Sprintf("derived-table subquery in %s clause; extract it into a named CTE", strings.ToUpper(position)),
		Fixes:   fixes,
	})
}

// st05Fixes returns the CTE extraction fix for the derived table subID.
//
// Only a derived table whose own FROM clause holds no further derived table
// gets one. Every extraction inserts at the root WITH clause, so the fixer
// applies one per pass anyway, and each fix copies its subquery's body: a fix
// on every level of N nested derived tables would cost text quadratic in N.
// Hoisting the innermost first keeps the cost linear, and each later pass
// finds the next level innermost, so the fixer still extracts them all, in
// dependency order.
func st05Fixes(ctx *ASTContext, nodeIdx uint32) []FixSpec {
	var fixes []FixSpec
	if edits, ok := st05HoistEdits(ctx, nodeIdx); ok {
		fixes = []FixSpec{{
			Description:    "Extract subquery into a CTE",
			Applicability:  ApplicabilityUnsafe,
			IsolationLevel: 1,
			Edits:          edits,
		}}
	}

	return fixes
}

// st05HasNestedDerivedTable reports that the FROM clauses of the derived
// table subID's own SELECTs hold a derived table. The walk stops at nested
// queries, so its cost is bounded by those FROM clauses, not the depth.
func st05HasNestedDerivedTable(a *sqlir.FlatAST, subID uint32) bool {
	q := a.ChildByKind(subID, googlesql.ASTNodeKindAstQuery)
	if q == sqlir.InvalidNode {
		return false
	}

	stack := []uint32{q}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		for c := a.Nodes[id].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			switch a.Kind(c) {
			case googlesql.ASTNodeKindAstTableSubquery:
				return true
			case googlesql.ASTNodeKindAstSetOperation, googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstFromClause,
				googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin:
				stack = append(stack, c)
			default:
			}
		}
	}

	return false
}

func st05Position(a *sqlir.FlatAST, id uint32) string {
	parent := a.Nodes[id].Parent
	if parent == sqlir.InvalidNode {
		return "from"
	}

	switch a.Kind(parent) {
	case googlesql.ASTNodeKindAstJoin:
		first := a.Nodes[parent].FirstChild
		if first == id {
			return "from"
		}

		return "join"
	case googlesql.ASTNodeKindAstParenthesizedJoin:
		return "join"
	default:
		return "from"
	}
}

// st05HoistEdits builds the CTE extraction edits when the subquery lives in a
// top-level query statement whose only WITH clause is the root one, carries an
// alias that does not collide with existing names, and is uncorrelated.
func st05HoistEdits(ctx *ASTContext, subID uint32) ([]EditSpec, bool) {
	a := ctx.FlatAST
	rootQuery, ok := st05RootQuery(a, subID)
	if !ok {
		return nil, false
	}

	alias := extractNodeAlias(a, subID)
	aliasNode := a.ChildByKind(subID, googlesql.ASTNodeKindAstAlias)
	qID := a.ChildByKind(subID, googlesql.ASTNodeKindAstQuery)
	if alias == "" || aliasNode == sqlir.InvalidNode || qID == sqlir.InvalidNode || st05NameTaken(a, alias) {
		return nil, false
	}

	openIdx := syntax.PrevNonTriviaToken(a.Tokens, int(a.Nodes[qID].Start), int(a.Nodes[subID].Start))
	closeIdx := syntax.NextNonTriviaToken(a.Tokens, int(a.Nodes[qID].End), int(a.Nodes[subID].End))
	if openIdx < 0 || closeIdx < 0 || a.Tokens[openIdx].Text(ctx.StmtSQL) != "(" || a.Tokens[closeIdx].Text(ctx.StmtSQL) != ")" {
		return nil, false
	}

	name := syntax.QuoteIdentIfNeeded(alias)
	body := ctx.StmtSQL[a.Nodes[qID].Start:a.Nodes[qID].End]
	cte := name + " " + formatter.FormatKeyword("AS", ctx.PrintOpts) + " (" + body + ")"
	insert, ok := st05InsertEdit(ctx, rootQuery, subID, cte)
	if !ok {
		return nil, false
	}

	replace := EditSpec{Start: a.Tokens[openIdx].Start, End: int(a.Nodes[aliasNode].End), NewText: name}

	return []EditSpec{insert, replace}, true
}

// st05RootQuery returns the statement's root query when subID is reachable
// from it without crossing expression subqueries, nested WITH clauses, or
// pipe WITH stages.
func st05RootQuery(a *sqlir.FlatAST, subID uint32) (uint32, bool) {
	if len(a.Nodes) == 0 || a.Kind(0) != googlesql.ASTNodeKindAstQueryStatement {
		return sqlir.InvalidNode, false
	}

	root := a.ChildByKind(0, googlesql.ASTNodeKindAstQuery)
	if root == sqlir.InvalidNode || !a.Contains(root, subID) {
		return sqlir.InvalidNode, false
	}

	for sib := a.Nodes[root].FirstChild; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
		if a.Kind(sib) == googlesql.ASTNodeKindAstPipeWith {
			return sqlir.InvalidNode, false
		}
	}

	for cur := a.Nodes[subID].Parent; cur != root && cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstLambda,
			googlesql.ASTNodeKindAstInExpression,
			googlesql.ASTNodeKindAstPipeWith:
			return sqlir.InvalidNode, false
		case googlesql.ASTNodeKindAstQuery:
			if a.ChildByKind(cur, googlesql.ASTNodeKindAstWithClause) != sqlir.InvalidNode {
				return sqlir.InvalidNode, false
			}
		default:
		}
	}

	return root, true
}

func st05NameTaken(a *sqlir.FlatAST, name string) bool {
	for _, c := range a.Scope().CTEs() {
		if strings.EqualFold(c.Name, name) {
			return true
		}
	}

	for _, ref := range a.Scope().TableRefs() {
		if len(ref.Parts) > 0 && strings.EqualFold(pathTail(normalizeTablePathParts(ref.Parts)), name) {
			return true
		}
	}

	for i := range a.Nodes {
		if a.Kind(uint32(i)) != googlesql.ASTNodeKindAstTableClause {
			continue
		}

		if pathID := a.ChildByKind(uint32(i), googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
			if tail := pathTail(normalizeTablePathParts(a.PathParts(pathID))); tail != "" && strings.EqualFold(tail, name) {
				return true
			}
		}
	}

	return false
}

func st05WithEntryName(a *sqlir.FlatAST, entryID uint32) string {
	target := entryID
	if a.Kind(entryID) == googlesql.ASTNodeKindAstWithClauseEntry {
		if aq := a.ChildByKind(entryID, googlesql.ASTNodeKindAstAliasedQuery); aq != sqlir.InvalidNode {
			target = aq
		}
	}

	if ident := a.ChildByKind(target, googlesql.ASTNodeKindAstIdentifier); ident != sqlir.InvalidNode {
		return identValue(a, ident)
	}

	return ""
}

func st05SubtreeRefsAnyTable(a *sqlir.FlatAST, rootID uint32, names map[string]struct{}) bool {
	if len(names) == 0 {
		return false
	}

	end := a.Nodes[rootID].SubtreeEnd
	for i := rootID + 1; i < end; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstTablePathExpression, googlesql.ASTNodeKindAstTableClause:
			if pathID := a.ChildByKind(i, googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
				parts := normalizeTablePathParts(a.PathParts(pathID))
				if len(parts) == 1 {
					if _, ok := names[strings.ToLower(parts[0])]; ok {
						return true
					}
				}
			}
		default:
		}
	}

	return false
}

func st05InsertEdit(ctx *ASTContext, rootQuery, subID uint32, cte string) (EditSpec, bool) {
	a := ctx.FlatAST
	withID := a.ChildByKind(rootQuery, googlesql.ASTNodeKindAstWithClause)
	if withID == sqlir.InvalidNode {
		start := int(a.Nodes[rootQuery].Start)
		indent := lineIndentAt(ctx.StmtSQL, start)

		return EditSpec{
			Start:   start,
			End:     start,
			NewText: formatter.FormatKeyword("WITH", ctx.PrintOpts) + " " + cte + "\n" + indent,
		}, true
	}

	entries := m3bChildren(a, withID)
	entries = slices.DeleteFunc(entries, func(e uint32) bool {
		k := a.Kind(e)

		return k != googlesql.ASTNodeKindAstAliasedQuery && k != googlesql.ASTNodeKindAstWithClauseEntry
	})
	if len(entries) == 0 {
		return EditSpec{}, false
	}

	recursive := a.Nodes[withID].Flags&sqlir.FlagRecursive != 0
	for idx, e := range entries {
		if !a.Contains(e, subID) {
			continue
		}

		if recursive && st05HasRecursiveForwardRef(a, entries[idx:], subID) {
			return EditSpec{}, false
		}

		start := int(a.Nodes[e].Start)

		return EditSpec{Start: start, End: start, NewText: cte + ",\n" + m3bColumnIndent(ctx.StmtSQL, start)}, true
	}

	last := entries[len(entries)-1]
	end := int(a.Nodes[last].End)

	return EditSpec{Start: end, End: end, NewText: ",\n" + m3bColumnIndent(ctx.StmtSQL, int(a.Nodes[last].Start)) + cte}, true
}

func st05HasRecursiveForwardRef(a *sqlir.FlatAST, entries []uint32, subID uint32) bool {
	laterNames := make(map[string]struct{}, len(entries))
	for _, later := range entries {
		if n := st05WithEntryName(a, later); n != "" {
			laterNames[strings.ToLower(n)] = struct{}{}
		}
	}

	return st05SubtreeRefsAnyTable(a, subID, laterNames)
}

// m3bColumnIndent returns whitespace that aligns a new line with offset off,
// keeping tabs from the line prefix.
func m3bColumnIndent(sql string, off int) string {
	ls := off
	for ls > 0 && sql[ls-1] != '\n' {
		ls--
	}

	b := []byte(sql[ls:off])
	for i, c := range b {
		if c != '\t' {
			b[i] = ' '
		}
	}

	return string(b)
}

// --- ST06: SELECT column order (wildcards, simple targets, calculations) ---

func checkST06Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	selID := a.Nodes[nodeIdx].Parent
	if selID == sqlir.InvalidNode || a.Kind(selID) != googlesql.ASTNodeKindAstSelect || st06Exempt(a, selID) {
		return
	}

	cols := m3bChildren(a, nodeIdx)
	bands := make([]int, len(cols))
	firstBad := -1
	maxBand := 0
	for i, col := range cols {
		bands[i] = st06Band(a, col)
		if bands[i] < maxBand && firstBad < 0 {
			firstBad = i
		}

		maxBand = max(maxBand, bands[i])
	}

	if firstBad < 0 {
		return
	}

	ctx.Report(Finding{
		Code:    "ST06",
		Span:    nodeSpan(a, cols[firstBad]),
		Message: "SELECT targets should list wildcards first, then simple columns, then calculations",
		Fixes:   st06Fixes(ctx, nodeIdx, cols, bands),
	})
}

func st06Band(a *sqlir.FlatAST, colID uint32) int {
	expr := selectColExprNode(a, colID)
	if expr == sqlir.InvalidNode {
		return 2
	}

	switch a.Kind(expr) {
	case googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstDotStar,
		googlesql.ASTNodeKindAstStarWithModifiers,
		googlesql.ASTNodeKindAstDotStarWithModifiers:
		return 0
	case googlesql.ASTNodeKindAstCastExpression:
		inner := a.Nodes[expr].FirstChild
		if inner != sqlir.InvalidNode && (a.Kind(inner) == googlesql.ASTNodeKindAstPathExpression || st10IsLiteral(a, inner)) {
			return 1
		}

		return 2
	case googlesql.ASTNodeKindAstPathExpression, googlesql.ASTNodeKindAstNullLiteral:
		return 1
	default:
		if st10IsLiteral(a, expr) {
			return 1
		}

		return 2
	}
}

// st06Exempt skips SELECTs whose column positions are significant: AS STRUCT /
// AS VALUE, set-operation branches, INSERT sources, IN-subquery tuples, pipe
// EXTEND/AGGREGATE stages, and queries that reference output columns by
// ordinal.
func st06Exempt(a *sqlir.FlatAST, selID uint32) bool {
	if a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs) != sqlir.InvalidNode ||
		hasAncestorKind(a, selID, googlesql.ASTNodeKindAstInsertStatement, googlesql.ASTNodeKindAstInExpression) ||
		st06HasOrdinalRefs(a, selID) {
		return true
	}

	parent := a.Nodes[selID].Parent
	if parent != sqlir.InvalidNode && a.Kind(parent) == googlesql.ASTNodeKindAstPipeSelect {
		parent = a.Nodes[parent].Parent
	}

	if parent == sqlir.InvalidNode || a.Kind(parent) != googlesql.ASTNodeKindAstQuery || st06QueryIsPositional(a, parent) {
		return true
	}

	for cur := a.Nodes[parent].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstQuery:
			if st06QueryIsPositional(a, cur) {
				return true
			}
		case googlesql.ASTNodeKindAstSetOperation,
			googlesql.ASTNodeKindAstPipeSetOperation,
			googlesql.ASTNodeKindAstInsertStatement:
			return true
		case googlesql.ASTNodeKindAstCreateViewStatement,
			googlesql.ASTNodeKindAstCreateMaterializedViewStatement:
			return a.ChildByKind(cur, googlesql.ASTNodeKindAstColumnWithOptionsList) != sqlir.InvalidNode ||
				a.ChildByKind(cur, googlesql.ASTNodeKindAstColumnList) != sqlir.InvalidNode
		case googlesql.ASTNodeKindAstCreateTableStatement:
			return a.ChildByKind(cur, googlesql.ASTNodeKindAstTableElementList) != sqlir.InvalidNode ||
				a.ChildByKind(cur, googlesql.ASTNodeKindAstColumnList) != sqlir.InvalidNode
		default:
			return false
		}
	}

	return false
}

func st06QueryIsPositional(a *sqlir.FlatAST, qID uint32) bool {
	for c := a.Nodes[qID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstPipeSetOperation, googlesql.ASTNodeKindAstPipeRecursiveUnion:
			return true
		case googlesql.ASTNodeKindAstOrderBy, googlesql.ASTNodeKindAstPipeOrderBy:
			if st06SubtreeHasOrdinal(a, c) {
				return true
			}
		default:
		}
	}

	return false
}

func st06HasOrdinalRefs(a *sqlir.FlatAST, selID uint32) bool {
	for _, k := range []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstGroupBy, googlesql.ASTNodeKindAstOrderBy} {
		if c := a.ChildByKind(selID, k); c != sqlir.InvalidNode && st06SubtreeHasOrdinal(a, c) {
			return true
		}
	}

	return false
}

func st06SubtreeHasOrdinal(a *sqlir.FlatAST, clauseID uint32) bool {
	for c := a.Nodes[clauseID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstIntLiteral:
			return true
		case googlesql.ASTNodeKindAstGroupingItem,
			googlesql.ASTNodeKindAstOrderingExpression,
			googlesql.ASTNodeKindAstRollup,
			googlesql.ASTNodeKindAstCube,
			googlesql.ASTNodeKindAstGroupingSetList,
			googlesql.ASTNodeKindAstGroupingSet,
			googlesql.ASTNodeKindAstStructConstructorWithParens:
			if st06SubtreeHasOrdinal(a, c) {
				return true
			}
		default:
		}
	}

	return false
}

func st06Fixes(ctx *ASTContext, listID uint32, cols []uint32, bands []int) []FixSpec {
	a := ctx.FlatAST
	if hasCommentInSpan(a.Tokens, int(a.Nodes[listID].Start), int(a.Nodes[listID].End)) {
		return nil
	}

	order := make([]int, len(cols))
	for i := range order {
		order[i] = i
	}

	slices.SortStableFunc(order, func(x, y int) int { return bands[x] - bands[y] })

	var edits []EditSpec
	for slot, src := range order {
		if slot == src {
			continue
		}

		s, e := m3bOuterSpan(a, cols[slot])
		ss, se := m3bOuterSpan(a, cols[src])
		edits = append(edits, EditSpec{Start: s, End: e, NewText: ctx.StmtSQL[ss:se]})
	}

	return []FixSpec{{
		Description:   "Reorder SELECT targets",
		Applicability: ApplicabilityUnsafe,
		Edits:         edits,
	}}
}

// --- ST07: JOIN ... USING (...) -> explicit ON predicates ---

func checkST07Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	joinID := a.Nodes[nodeIdx].Parent
	if joinID == sqlir.InvalidNode || a.Kind(joinID) != googlesql.ASTNodeKindAstJoin {
		return
	}

	var fixes []FixSpec
	if edits, ok := st07Edits(ctx, joinID, nodeIdx); ok {
		fixes = []FixSpec{{
			Description:   "Rewrite USING as explicit ON predicates",
			Applicability: ApplicabilityUnsafe,
			Edits:         edits,
		}}
	}

	ctx.Report(Finding{
		Code:    "ST07",
		Span:    nodeSpan(a, nodeIdx),
		Message: "JOIN ... USING merges columns implicitly; prefer explicit ON predicates",
		Fixes:   fixes,
	})
}

// st07Edits rewrites USING into ON predicates qualified by the two sources'
// aliases. The rewritten text depends on those aliases, so the fix also
// claims each explicit alias with an identity edit: a concurrent fix that
// removes or renames the alias (AL05) then overlaps this one and is
// deferred to the next pass instead of leaving `c.col` without a `c`.
func st07Edits(ctx *ASTContext, joinID, usingID uint32) ([]EditSpec, bool) {
	a := ctx.FlatAST
	if a.Payload(joinID) == "FULL" || a.Nodes[joinID].Flags&sqlir.FlagNatural != 0 {
		return nil, false
	}

	kids := m3bChildren(a, joinID)
	usingPos := slices.Index(kids, usingID)
	if len(kids) < 3 || usingPos < 2 {
		return nil, false
	}

	left := st09DirectSourcesOfChild(a, kids[0])
	right := st09DirectSourcesOfChild(a, kids[usingPos-1])
	if a.Kind(kids[0]) == googlesql.ASTNodeKindAstJoin || len(left) != 1 || len(right) != 1 ||
		left[0].alias == "" || right[0].alias == "" || strings.EqualFold(left[0].alias, right[0].alias) {
		return nil, false
	}

	cols := m3bChildren(a, usingID)
	if len(cols) == 0 || st07UsingColumnsReferencedBare(a, joinID, cols) {
		return nil, false
	}

	l, r := syntax.QuoteIdentIfNeeded(left[0].alias), syntax.QuoteIdentIfNeeded(right[0].alias)
	preds := make([]string, 0, len(cols))
	for _, c := range cols {
		name := syntax.QuoteIdentIfNeeded(identValue(a, c))
		preds = append(preds, l+"."+name+" = "+r+"."+name)
	}

	text := formatter.FormatKeyword("ON", ctx.PrintOpts) + " " +
		strings.Join(preds, " "+formatter.FormatKeyword("AND", ctx.PrintOpts)+" ")
	sp := nodeSpan(a, usingID)
	edits := make([]EditSpec, 0, 3)
	for _, side := range []fromSourceInfo{left[0], right[0]} {
		if aliasID := a.ChildByKind(side.nodeID, googlesql.ASTNodeKindAstAlias); aliasID != sqlir.InvalidNode {
			asp := nodeSpan(a, aliasID)
			edits = append(edits, EditSpec{Start: asp.Start, End: asp.End, NewText: ctx.StmtSQL[asp.Start:asp.End]})
		}
	}

	return append(edits, EditSpec{Start: sp.Start, End: sp.End, NewText: text}), true
}

// st07UsingColumnsReferencedBare reports whether the enclosing SELECT uses a
// wildcard or an unqualified reference to a USING column, both of which would
// become ambiguous after the rewrite.
func st07UsingColumnsReferencedBare(a *sqlir.FlatAST, joinID uint32, cols []uint32) bool {
	selID := findAncestorKind(a, joinID, googlesql.ASTNodeKindAstSelect)
	if selID == sqlir.InvalidNode {
		return true
	}

	if listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList); listID != sqlir.InvalidNode && selectListHasWildcard(a, listID) {
		return true
	}

	names := make(map[string]struct{}, len(cols))
	for _, c := range cols {
		names[strings.ToLower(identValue(a, c))] = struct{}{}
	}

	end := a.Nodes[selID].SubtreeEnd
	usingID := a.ChildByKind(joinID, googlesql.ASTNodeKindAstUsingClause)
	for _, ref := range a.Scope().ColumnRefs(sqlir.InvalidNode) {
		if ref.Node <= selID || ref.Node >= end || ref.IsQualified || len(ref.Parts) == 0 ||
			(usingID != sqlir.InvalidNode && a.Contains(usingID, ref.Node)) {
			continue
		}

		if _, hit := names[strings.ToLower(ref.Parts[0])]; hit {
			return true
		}
	}

	return false
}
