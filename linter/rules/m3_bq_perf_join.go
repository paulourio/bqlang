package rules

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
)

// relationSize classifies the cardinality of a FROM item or query as far as
// the AST alone can prove it.
type relationSize uint8

const (
	relUnknown relationSize = iota
	// relSmall marks provably single-row, literal-only, or array-expansion relations.
	relSmall
	// relLarge marks relations backed by a table or a multi-row query over one.
	relLarge
)

func combineRelationSizes(sizes ...relationSize) relationSize {
	allSmall := len(sizes) > 0
	for _, s := range sizes {
		if s == relLarge {
			return relLarge
		}

		if s != relSmall {
			allSmall = false
		}
	}

	if allSmall {
		return relSmall
	}

	return relUnknown
}

// joinOperands returns the left and right table expressions of a join.
func joinOperands(a *sqlir.FlatAST, joinID uint32) (lhs, rhs uint32, ok bool) {
	lhs, rhs = sqlir.InvalidNode, sqlir.InvalidNode
	for c := a.Nodes[joinID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if !isJoinOperandKind(a.Kind(c)) {
			continue
		}

		switch {
		case lhs == sqlir.InvalidNode:
			lhs = c
		case rhs == sqlir.InvalidNode:
			rhs = c
		default:
		}
	}

	return lhs, rhs, lhs != sqlir.InvalidNode && rhs != sqlir.InvalidNode
}

// isJoinOperandKind reports whether a child of an ASTJoin is a table
// expression rather than join syntax (keyword location, hint, ON, USING).
func isJoinOperandKind(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstLocation,
		googlesql.ASTNodeKindAstHint,
		googlesql.ASTNodeKindAstOnClause,
		googlesql.ASTNodeKindAstUsingClause,
		googlesql.ASTNodeKindAstOnOrUsingClauseList:
		return false
	default:
		return true
	}
}

func isUnnestTableExpr(a *sqlir.FlatAST, id uint32) bool {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstUnnestExpression,
		googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset:
		return true
	case googlesql.ASTNodeKindAstTablePathExpression:
		return a.ChildByKind(id, googlesql.ASTNodeKindAstUnnestExpression) != sqlir.InvalidNode
	default:
		return false
	}
}

// relationAliases returns the lowercased range-variable names a table
// expression exposes, including WITH OFFSET aliases.
func relationAliases(a *sqlir.FlatAST, id uint32) map[string]struct{} {
	out := make(map[string]struct{})
	addRelationAliases(a, id, out)

	return out
}

func addRelationAliases(a *sqlir.FlatAST, id uint32, out map[string]struct{}) {
	add := func(s string) {
		if s != "" {
			out[strings.ToLower(s)] = struct{}{}
		}
	}

	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin:
		a.ForEachChild(id, func(c uint32) bool {
			addRelationAliases(a, c, out)

			return true
		})
	case googlesql.ASTNodeKindAstPipeJoinLhsPlaceholder:
		if stage := findAncestorKind(a, id, googlesql.ASTNodeKindAstPipeJoin); stage != sqlir.InvalidNode {
			for _, src := range pipeFromSources(a, stage) {
				add(src.alias)
			}
		}
	case googlesql.ASTNodeKindAstTablePathExpression:
		alias := extractNodeAlias(a, id)
		if alias == "" {
			alias = pathTail(a.PathParts(a.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)))
		}

		add(alias)
		if off := a.ChildByKind(id, googlesql.ASTNodeKindAstWithOffset); off != sqlir.InvalidNode {
			offAlias := extractNodeAlias(a, off)
			if offAlias == "" {
				offAlias = "offset"
			}

			add(offAlias)
		}
	case googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstTvf,
		googlesql.ASTNodeKindAstGraphTableQuery:
		add(extractNodeAlias(a, id))
	default:
	}
}

type relationClassifier struct {
	a       *sqlir.FlatAST
	visited map[uint32]bool
}

func newRelationClassifier(a *sqlir.FlatAST) *relationClassifier {
	return &relationClassifier{a: a, visited: make(map[uint32]bool)}
}

// tableExpr classifies a FROM item. leftAliases holds the range variables
// visible to a correlated right-hand path such as `t.arr`.
func (rc *relationClassifier) tableExpr(id uint32, leftAliases map[string]struct{}) relationSize {
	a := rc.a
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstTablePathExpression:
		return rc.tablePath(id, leftAliases)
	case googlesql.ASTNodeKindAstTableSubquery:
		return rc.query(a.ChildByKind(id, googlesql.ASTNodeKindAstQuery))
	case googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin:
		return rc.join(id, leftAliases)
	case googlesql.ASTNodeKindAstPipeJoinLhsPlaceholder:
		stage := findAncestorKind(a, id, googlesql.ASTNodeKindAstPipeJoin)
		if stage == sqlir.InvalidNode {
			return relUnknown
		}

		container := a.Nodes[stage].Parent
		if container == sqlir.InvalidNode || a.Kind(container) != googlesql.ASTNodeKindAstQuery {
			return relUnknown
		}

		return rc.queryChildren(container, stage)
	default:
		return relUnknown
	}
}

func (rc *relationClassifier) tablePath(id uint32, leftAliases map[string]struct{}) relationSize {
	a := rc.a
	if isUnnestTableExpr(a, id) {
		return relSmall
	}

	parts := a.PathParts(a.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression))
	switch {
	case len(parts) == 0:
		return relUnknown
	case len(parts) == 1:
		if cte, ok := a.Scope().LookupCTE(parts[0], id); ok {
			return rc.cte(cte)
		}

		return relLarge
	default:
		if _, correlated := leftAliases[strings.ToLower(parts[0])]; correlated {
			// Implicit array expansion of a correlated path (`FROM t, t.arr`).
			return relSmall
		}

		return relLarge
	}
}

func (rc *relationClassifier) join(id uint32, leftAliases map[string]struct{}) relationSize {
	a := rc.a
	var sizes []relationSize
	visible := maps.Clone(leftAliases)
	if visible == nil {
		visible = make(map[string]struct{})
	}

	for c := a.Nodes[id].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if !isJoinOperandKind(a.Kind(c)) {
			continue
		}

		sizes = append(sizes, rc.tableExpr(c, maps.Clone(visible)))
		addRelationAliases(a, c, visible)
	}

	return combineRelationSizes(sizes...)
}

func (rc *relationClassifier) cte(cte sqlir.CTEEntry) relationSize {
	if cte.IsRecursive || rc.visited[cte.EntryNode] {
		return relUnknown
	}

	rc.visited[cte.EntryNode] = true
	defer delete(rc.visited, cte.EntryNode)

	return rc.query(cte.QueryNode)
}

// query classifies an ASTQuery (or query expression) node.
func (rc *relationClassifier) query(id uint32) relationSize {
	if id == sqlir.InvalidNode {
		return relUnknown
	}

	if rc.a.Kind(id) == googlesql.ASTNodeKindAstQuery {
		return rc.queryChildren(id, sqlir.InvalidNode)
	}

	return rc.queryExpr(id)
}

// queryChildren folds the body, pipe operators, and LIMIT of an ASTQuery up
// to (excluding) stopID.
func (rc *relationClassifier) queryChildren(queryID, stopID uint32) relationSize {
	a := rc.a
	state := relUnknown
	for c := a.Nodes[queryID].FirstChild; c != sqlir.InvalidNode && c != stopID; c = a.Nodes[c].NextSibling {
		next, ok := rc.stepQueryChild(c, state)
		if !ok {
			return relUnknown
		}

		state = next
	}

	return state
}

// stepQueryChild applies one ASTQuery child to the running size; ok is false
// for pipe operators whose output cardinality the AST cannot bound.
func (rc *relationClassifier) stepQueryChild(c uint32, state relationSize) (relationSize, bool) {
	a := rc.a
	switch a.Kind(c) {
	case googlesql.ASTNodeKindAstWithClause, googlesql.ASTNodeKindAstOrderBy:
		return state, true
	case googlesql.ASTNodeKindAstLimitOffset:
		if limitIsAtMostOne(a, c) {
			return relSmall, true
		}

		return state, true
	case googlesql.ASTNodeKindAstPipeLimitOffset:
		if lo := a.ChildByKind(c, googlesql.ASTNodeKindAstLimitOffset); lo != sqlir.InvalidNode && limitIsAtMostOne(a, lo) {
			return relSmall, true
		}

		return state, true
	case googlesql.ASTNodeKindAstPipeAggregate:
		sel := a.ChildByKind(c, googlesql.ASTNodeKindAstSelect)
		if sel != sqlir.InvalidNode && a.ChildByKind(sel, googlesql.ASTNodeKindAstGroupBy) == sqlir.InvalidNode {
			return relSmall, true
		}

		return state, true
	case googlesql.ASTNodeKindAstPipeJoin:
		joinID := a.ChildByKind(c, googlesql.ASTNodeKindAstJoin)
		if joinID == sqlir.InvalidNode {
			return relUnknown, false
		}

		_, rhs, ok := joinOperands(a, joinID)
		if !ok {
			return relUnknown, false
		}

		return combineRelationSizes(state, rc.tableExpr(rhs, relationAliases(a, a.Nodes[joinID].FirstChild))), true
	case googlesql.ASTNodeKindAstPipeWhere,
		googlesql.ASTNodeKindAstPipeSelect,
		googlesql.ASTNodeKindAstPipeExtend,
		googlesql.ASTNodeKindAstPipeAs,
		googlesql.ASTNodeKindAstPipeOrderBy,
		googlesql.ASTNodeKindAstPipeSet,
		googlesql.ASTNodeKindAstPipeDrop,
		googlesql.ASTNodeKindAstPipeRename,
		googlesql.ASTNodeKindAstPipeWindow,
		googlesql.ASTNodeKindAstPipeDistinct:
		return state, true
	default:
		if isPipeStageKind(a.Kind(c)) {
			return relUnknown, false
		}

		return rc.queryExpr(c), true
	}
}

func (rc *relationClassifier) queryExpr(id uint32) relationSize {
	a := rc.a
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstQuery:
		return rc.queryChildren(id, sqlir.InvalidNode)
	case googlesql.ASTNodeKindAstSelect:
		return rc.selectSize(id)
	case googlesql.ASTNodeKindAstSetOperation:
		var sizes []relationSize
		a.ForEachChild(id, func(c uint32) bool {
			if a.Kind(c) != googlesql.ASTNodeKindAstSetOperationMetadataList {
				sizes = append(sizes, rc.queryExpr(c))
			}

			return true
		})

		return combineRelationSizes(sizes...)
	case googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(id, googlesql.ASTNodeKindAstFromClause)
		if fromID == sqlir.InvalidNode || a.Nodes[fromID].FirstChild == sqlir.InvalidNode {
			return relUnknown
		}

		return rc.tableExpr(a.Nodes[fromID].FirstChild, nil)
	default:
		return relUnknown
	}
}

func (rc *relationClassifier) selectSize(selID uint32) relationSize {
	a := rc.a
	fromID := a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause)
	if fromID == sqlir.InvalidNode {
		return relSmall
	}

	if a.ChildByKind(selID, googlesql.ASTNodeKindAstGroupBy) == sqlir.InvalidNode && selectHasDirectAggregate(a, selID) {
		return relSmall
	}

	item := a.Nodes[fromID].FirstChild
	if item == sqlir.InvalidNode {
		return relUnknown
	}

	return rc.tableExpr(item, nil)
}

// selectHasDirectAggregate reports whether the SELECT list or HAVING clause of
// selID calls an aggregate function outside analytic calls and subqueries.
func selectHasDirectAggregate(a *sqlir.FlatAST, selID uint32) bool {
	if a.ChildByKind(selID, googlesql.ASTNodeKindAstHaving) != sqlir.InvalidNode {
		return true
	}

	listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return false
	}

	end := a.Nodes[listID].SubtreeEnd
	for i := listID + 1; i < end; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstAnalyticFunctionCall,
			googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstLambda:
			i = a.Nodes[i].SubtreeEnd

			continue
		case googlesql.ASTNodeKindAstFunctionCall:
			if a.Nodes[i].Flags&sqlir.FlagChainedCall == 0 {
				if name, _ := functionCallNameAndArgs(a, i); isAggregateFunctionName(name) {
					return true
				}
			}
		default:
		}

		i++
	}

	return false
}

func limitIsAtMostOne(a *sqlir.FlatAST, limitOffsetID uint32) bool {
	limitID := a.ChildByKind(limitOffsetID, googlesql.ASTNodeKindAstLimit)
	if limitID == sqlir.InvalidNode {
		return false
	}

	lit := a.Nodes[limitID].FirstChild
	if lit == sqlir.InvalidNode || a.Kind(lit) != googlesql.ASTNodeKindAstIntLiteral {
		return false
	}

	v := strings.TrimSpace(a.Payload(lit))

	return v == "0" || v == "1"
}

// --- BQP010: Unfiltered CROSS JOIN between multi-row relations ---

func checkBQP010Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if a.Payload(nodeIdx) != "CROSS" {
		return
	}

	lhs, rhs, ok := joinOperands(a, nodeIdx)
	if !ok {
		return
	}

	leftAliases := relationAliases(a, lhs)
	rc := newRelationClassifier(a)
	if rc.tableExpr(lhs, nil) != relLarge || rc.tableExpr(rhs, leftAliases) != relLarge {
		return
	}

	rightAliases := relationAliases(a, rhs)
	for _, pred := range crossJoinFilterPredicates(a, nodeIdx) {
		if predicateMayEquiJoin(a, pred, leftAliases, rightAliases) {
			// BigQuery plans WHERE equi-joins as hash joins (CV12 owns the style).
			return
		}
	}

	sp := nodeSpan(a, nodeIdx)
	if loc := a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstLocation); loc != sqlir.InvalidNode {
		sp = nodeSpan(a, loc)
		sp.End = int(a.Nodes[rhs].End)
	}

	ctx.Report(Finding{
		Code:    "BQP010",
		Span:    sp,
		Message: "CROSS JOIN between two multi-row relations without an equality predicate materializes a Cartesian product; join on a key, or CROSS JOIN only single-row relations or UNNEST arrays",
	})
}

// crossJoinFilterPredicates returns the predicates that filter the output of
// joinID: ON conditions of enclosing joins plus the owning WHERE (or the
// following pipe WHERE operators).
func crossJoinFilterPredicates(a *sqlir.FlatAST, joinID uint32) []uint32 {
	var out []uint32
	cur := joinID
	for {
		p := a.Nodes[cur].Parent
		if p == sqlir.InvalidNode {
			return out
		}

		switch a.Kind(p) {
		case googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin:
			if on := a.ChildByKind(p, googlesql.ASTNodeKindAstOnClause); on != sqlir.InvalidNode {
				out = append(out, andConjuncts(a, a.Nodes[on].FirstChild)...)
			}

			cur = p

			continue
		case googlesql.ASTNodeKindAstFromClause:
			return append(out, fromClauseFilterPredicates(a, p)...)
		case googlesql.ASTNodeKindAstPipeJoin:
			return append(out, followingPipeWherePredicates(a, p)...)
		default:
			return out
		}
	}
}

func fromClauseFilterPredicates(a *sqlir.FlatAST, fromID uint32) []uint32 {
	owner := a.Nodes[fromID].Parent
	if owner == sqlir.InvalidNode {
		return nil
	}

	switch a.Kind(owner) {
	case googlesql.ASTNodeKindAstSelect:
		whereID := a.ChildByKind(owner, googlesql.ASTNodeKindAstWhereClause)
		if whereID == sqlir.InvalidNode {
			return nil
		}

		return andConjuncts(a, a.Nodes[whereID].FirstChild)
	case googlesql.ASTNodeKindAstFromQuery:
		return followingPipeWherePredicates(a, owner)
	default:
		return nil
	}
}

func followingPipeWherePredicates(a *sqlir.FlatAST, stageID uint32) []uint32 {
	var out []uint32
	for sib := a.Nodes[stageID].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
		switch a.Kind(sib) {
		case googlesql.ASTNodeKindAstPipeWhere:
			if w := a.ChildByKind(sib, googlesql.ASTNodeKindAstWhereClause); w != sqlir.InvalidNode {
				out = append(out, andConjuncts(a, a.Nodes[w].FirstChild)...)
			}
		case googlesql.ASTNodeKindAstPipeJoin,
			googlesql.ASTNodeKindAstPipeExtend,
			googlesql.ASTNodeKindAstPipeAs,
			googlesql.ASTNodeKindAstPipeOrderBy,
			googlesql.ASTNodeKindAstPipeWindow:
		default:
			return out
		}
	}

	return out
}

// predicateMayEquiJoin reports whether pred is (or may be) an equality whose
// operands reference opposite sides. Unattributable column references are
// assumed to correlate both sides.
func predicateMayEquiJoin(a *sqlir.FlatAST, pred uint32, left, right map[string]struct{}) bool {
	if a.Kind(pred) != googlesql.ASTNodeKindAstBinaryExpression || !isEquiJoinOperator(a.Payload(pred)) {
		return false
	}

	lhs, rhs, ok := binaryOperands(a, pred)
	if !ok {
		return false
	}

	lSides := exprSides(a, lhs, left, right)
	rSides := exprSides(a, rhs, left, right)
	if lSides == 0 || rSides == 0 {
		return false
	}

	const unknownSide = sideLeft | sideRight
	if lSides == unknownSide || rSides == unknownSide {
		return true
	}

	return (lSides&sideLeft != 0 && rSides&sideRight != 0) || (lSides&sideRight != 0 && rSides&sideLeft != 0)
}

const (
	sideLeft  = 1
	sideRight = 2
)

// exprSides returns a bitmask of the join sides referenced by exprID; a
// reference that cannot be attributed sets both bits.
func exprSides(a *sqlir.FlatAST, exprID uint32, left, right map[string]struct{}) int {
	sides := 0
	for _, ref := range exprColumnRefs(a, exprID) {
		head, qualified := columnRefHead(a, ref)
		_, inLeft := left[head]
		_, inRight := right[head]
		switch {
		case qualified && inLeft && !inRight:
			sides |= sideLeft
		case qualified && inRight && !inLeft:
			sides |= sideRight
		default:
			sides |= sideLeft | sideRight
		}
	}

	return sides
}

// --- BQP019: Function-wrapped join key ---

// checkBQP019Node flags an equi-join key wrapped in a function or cast when
// the wrapped column belongs to a persistent base table. Wrapping a key of
// a CTE, derived table, or UNNEST costs nothing BigQuery could have saved:
// those relations have no partitions or clustered blocks to prune. With
// resolution, the finding is kept only when the wrapped column is a
// partition or clustering column of the resolved table (resolution only
// suppresses, so resolved findings stay a subset of AST findings).
func checkBQP019Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	condID := bqp019ConditionRoot(a, nodeIdx)
	if condID == sqlir.InvalidNode {
		return
	}

	var sources []fromSourceInfo
	for _, pred := range andConjuncts(a, condID) {
		if !isFunctionWrappedEquiJoin(a, pred) {
			continue
		}

		if sources == nil {
			sources = bqp019Sources(a, nodeIdx)
		}

		key, ok := bqp019WrappedBaseKey(a, ctx.FlatResolved, pred, sources)
		if !ok {
			continue
		}

		ctx.Report(Finding{
			Code:    "BQP019",
			Span:    nodeSpan(a, pred),
			Message: key.message(),
		})
	}
}

// bqp019Sources returns the FROM items visible to the join predicate of an
// ON clause or MERGE statement.
func bqp019Sources(a *sqlir.FlatAST, nodeIdx uint32) []fromSourceInfo {
	if a.Kind(nodeIdx) == googlesql.ASTNodeKindAstMergeStatement {
		return mergeSources(a, nodeIdx)
	}

	joinID := a.Nodes[nodeIdx].Parent
	sources := collectFromSources(a, joinID)
	if a.ChildByKind(joinID, googlesql.ASTNodeKindAstPipeJoinLhsPlaceholder) != sqlir.InvalidNode {
		if stage := findAncestorKind(a, joinID, googlesql.ASTNodeKindAstPipeJoin); stage != sqlir.InvalidNode {
			sources = append(pipeFromSources(a, stage), sources...)
		}
	}

	return sources
}

// mergeSources returns the MERGE target (always a table) and its USING
// source.
func mergeSources(a *sqlir.FlatAST, mergeID uint32) []fromSourceInfo {
	var out []fromSourceInfo
	target := a.Nodes[mergeID].FirstChild
	if target == sqlir.InvalidNode || a.Kind(target) != googlesql.ASTNodeKindAstPathExpression {
		return nil
	}

	parts := a.PathParts(target)
	alias := pathTail(parts)
	next := a.Nodes[target].NextSibling
	if next != sqlir.InvalidNode && a.Kind(next) == googlesql.ASTNodeKindAstAlias {
		if id := a.ChildByKind(next, googlesql.ASTNodeKindAstIdentifier); id != sqlir.InvalidNode {
			alias = identValue(a, id)
		}

		next = a.Nodes[next].NextSibling
	}

	out = append(out, fromSourceInfo{nodeID: target, kind: fromSourceTable, parts: parts, alias: alias})
	if next == sqlir.InvalidNode {
		return out
	}

	switch a.Kind(next) {
	case googlesql.ASTNodeKindAstTablePathExpression:
		srcParts := a.PathParts(a.ChildByKind(next, googlesql.ASTNodeKindAstPathExpression))
		srcAlias := extractNodeAlias(a, next)
		if srcAlias == "" {
			srcAlias = pathTail(srcParts)
		}

		out = append(out, fromSourceInfo{nodeID: next, kind: fromSourceTable, parts: srcParts, alias: srcAlias})
	case googlesql.ASTNodeKindAstTableSubquery:
		out = append(out, fromSourceInfo{nodeID: next, kind: fromSourceSubquery, alias: extractNodeAlias(a, next)})
	default:
	}

	return out
}

// isBaseTableSource reports whether src reads a persistent table rather than
// a CTE, derived table, UNNEST, TVF, or INFORMATION_SCHEMA view.
func isBaseTableSource(a *sqlir.FlatAST, src fromSourceInfo, fromNode uint32) bool {
	if src.kind != fromSourceTable || len(src.parts) == 0 || isInformationSchemaPath(src.parts) {
		return false
	}

	if len(src.parts) == 1 {
		if _, isCTE := a.Scope().LookupCTE(src.parts[0], fromNode); isCTE {
			return false
		}
	}

	return true
}

// bqp019Key describes a wrapped join key of a persistent base table. role
// is "partition" or "clustering" when resolution confirmed it, "" in AST
// mode.
type bqp019Key struct {
	column string
	table  string
	role   string
}

func (k bqp019Key) message() string {
	if k.role == "" {
		return fmt.Sprintf(
			"function or CAST wraps join key %s of table %s; if it is a partition or clustering column, the join cannot prune %s on it; join on the stored column or store a join-ready key upstream",
			k.column, k.table, k.table,
		)
	}

	return fmt.Sprintf(
		"function or CAST wraps %s column %s of table %s, so the join cannot prune %s on it; join on the stored column or store a join-ready key upstream",
		k.role, k.column, k.table, k.table,
	)
}

// bqp019WrappedBaseKey returns the first wrapped operand of pred whose
// columns all bind to one persistent base table. Unqualified columns bind to
// a base table only when every visible source is one.
func bqp019WrappedBaseKey(
	a *sqlir.FlatAST,
	fr *sqlir.FlatResolved,
	pred uint32,
	sources []fromSourceInfo,
) (bqp019Key, bool) {
	lhs, rhs, _ := binaryOperands(a, pred)
	for _, side := range [2]uint32{lhs, rhs} {
		if !isWrappedJoinKey(a, side) {
			continue
		}

		src, found := bqp019OperandSource(a, side, sources, pred)
		if !found {
			continue
		}

		names := wrappedColumnNames(a, side)
		if len(names) == 0 {
			continue
		}

		col, role, keep := bqp019ResolvedKey(a, fr, src, names)
		if !keep {
			continue
		}

		return bqp019Key{column: col, table: strings.Join(src.parts, "."), role: role}, true
	}

	return bqp019Key{}, false
}

func bqp019OperandSource(a *sqlir.FlatAST, side uint32, sources []fromSourceInfo, pred uint32) (fromSourceInfo, bool) {
	qual, ok := singleQualifier(a, side)
	if ok && qual != "" {
		for _, src := range sources {
			if strings.EqualFold(src.alias, qual) {
				return src, isBaseTableSource(a, src, pred)
			}
		}

		return fromSourceInfo{}, false
	}

	// Unqualified or mixed: attributable only when every source is a base
	// table, and then reported against the first.
	if len(sources) == 0 {
		return fromSourceInfo{}, false
	}

	for _, src := range sources {
		if !isBaseTableSource(a, src, pred) {
			return fromSourceInfo{}, false
		}
	}

	return sources[0], true
}

// wrappedColumnNames returns the lowercase top-level column names referenced
// by a wrapped join key.
func wrappedColumnNames(a *sqlir.FlatAST, exprID uint32) []string {
	var out []string
	for _, ref := range exprColumnRefs(a, exprID) {
		parts := a.PathParts(ref)
		switch {
		case len(parts) > 1:
			out = append(out, strings.ToLower(parts[1]))
		case len(parts) == 1:
			out = append(out, strings.ToLower(parts[0]))
		default:
		}
	}

	return out
}

// bqp019ResolvedKey reports whether the wrapped key is kept and which column
// to name. When a resolved scan with metadata backs src, the key is kept only
// if one of names is its partition or clustering column; otherwise the AST
// verdict stands with the first name and no role.
func bqp019ResolvedKey(
	a *sqlir.FlatAST,
	fr *sqlir.FlatResolved,
	src fromSourceInfo,
	names []string,
) (col, role string, keep bool) {
	if fr == nil {
		return names[0], "", true
	}

	for _, sc := range fr.TableScans {
		if sc.Meta == nil || !scanMatchesAnySource(a, sc, []fromSourceInfo{src}) {
			continue
		}

		for _, n := range names {
			if role := scanKeyRole(sc, n); role != "" {
				return n, role, true
			}
		}

		return "", "", false
	}

	return names[0], "", true
}

// scanKeyRole returns "partition" or "clustering" when col is that kind of
// column of the resolved table scan, or "".
func scanKeyRole(sc sqlir.TableScanInfo, col string) string {
	if sc.PartitionField != "" && strings.EqualFold(col, sc.PartitionField) {
		return "partition"
	}

	if sc.Meta.Clustering != nil && slices.ContainsFunc(sc.Meta.Clustering.Fields, func(f string) bool {
		return strings.EqualFold(col, f)
	}) {
		return "clustering"
	}

	return ""
}

// bqp019ConditionRoot returns the join predicate of an ON clause or MERGE
// statement, skipping correlated UNNEST joins that never shuffle.
func bqp019ConditionRoot(a *sqlir.FlatAST, nodeIdx uint32) uint32 {
	switch a.Kind(nodeIdx) {
	case googlesql.ASTNodeKindAstOnClause:
		joinID := a.Nodes[nodeIdx].Parent
		if joinID == sqlir.InvalidNode || a.Kind(joinID) != googlesql.ASTNodeKindAstJoin {
			return sqlir.InvalidNode
		}

		if _, rhs, ok := joinOperands(a, joinID); !ok || isUnnestTableExpr(a, rhs) {
			return sqlir.InvalidNode
		}

		return a.Nodes[nodeIdx].FirstChild
	case googlesql.ASTNodeKindAstMergeStatement:
		return mergeConditionExpr(a, nodeIdx)
	default:
		return sqlir.InvalidNode
	}
}

// isFunctionWrappedEquiJoin reports whether pred equates columns of two
// relations with at least one side wrapped in a function or cast.
func isFunctionWrappedEquiJoin(a *sqlir.FlatAST, pred uint32) bool {
	if a.Kind(pred) != googlesql.ASTNodeKindAstBinaryExpression || !isEquiJoinOperator(a.Payload(pred)) {
		return false
	}

	lhs, rhs, ok := binaryOperands(a, pred)
	if !ok || (!isWrappedJoinKey(a, lhs) && !isWrappedJoinKey(a, rhs)) {
		return false
	}

	return operandsSpanDistinctRelations(a, lhs, rhs)
}

// isWrappedJoinKey reports whether exprID applies a function or cast to at
// least one column reference.
func isWrappedJoinKey(a *sqlir.FlatAST, exprID uint32) bool {
	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstFunctionCall, googlesql.ASTNodeKindAstCastExpression:
	default:
		return false
	}

	if subtreeHasKind(a, exprID, googlesql.ASTNodeKindAstExpressionSubquery) {
		return false
	}

	return len(exprColumnRefs(a, exprID)) > 0
}

// operandsSpanDistinctRelations reports whether both operands reference
// columns and are not provably bound to the same single range variable.
func operandsSpanDistinctRelations(a *sqlir.FlatAST, lhs, rhs uint32) bool {
	lq, lok := singleQualifier(a, lhs)
	rq, rok := singleQualifier(a, rhs)
	if lq == "" && lok || rq == "" && rok {
		// One operand has no column reference: a filter, not a join key.
		return false
	}

	if lok && rok && lq != "" && lq == rq {
		return false
	}

	return true
}

// singleQualifier returns the shared lowercase qualifier of every column
// reference in exprID. ok is false when references are unqualified or mixed;
// ok is true with "" when exprID references no columns.
func singleQualifier(a *sqlir.FlatAST, exprID uint32) (qual string, ok bool) {
	refs := exprColumnRefs(a, exprID)
	if len(refs) == 0 {
		return "", true
	}

	for _, ref := range refs {
		head, qualified := columnRefHead(a, ref)
		if !qualified {
			return "", false
		}

		if qual != "" && qual != head {
			return "", false
		}

		qual = head
	}

	return qual, true
}
