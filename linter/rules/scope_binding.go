package rules

import (
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
)

func enclosingSubqueryWrapper(a *sqlir.FlatAST, startID uint32) (wrapperID, queryID uint32, ok bool) {
	if a == nil || startID == sqlir.InvalidNode {
		return 0, 0, false
	}

	prev := startID
	for cur := a.Nodes[startID].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstExpressionSubquery:
			qID := a.ChildByKind(cur, googlesql.ASTNodeKindAstQuery)
			if qID == sqlir.InvalidNode {
				return 0, 0, false
			}

			return cur, qID, true

		case googlesql.ASTNodeKindAstInExpression, googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
			qID := a.ChildByKind(cur, googlesql.ASTNodeKindAstQuery)
			if qID != sqlir.InvalidNode && (prev == qID || a.Contains(qID, prev)) {
				return cur, qID, true
			}

		case googlesql.ASTNodeKindAstTableSubquery:
			qID := a.ChildByKind(cur, googlesql.ASTNodeKindAstQuery)
			if qID != sqlir.InvalidNode && subqueryIsCorrelatedAST(a, qID) && hasEnclosingSubqueryWrapper(a, cur) {
				return cur, qID, true
			}

			return 0, 0, false

		case googlesql.ASTNodeKindAstWithClauseEntry,
			googlesql.ASTNodeKindAstAliasedQuery,
			googlesql.ASTNodeKindAstQueryStatement,
			googlesql.ASTNodeKindAstSubpipelineStatement:
			return 0, 0, false

		default:
		}
		prev = cur
	}

	return 0, 0, false
}

func hasEnclosingSubqueryWrapper(a *sqlir.FlatAST, startID uint32) bool {
	if a == nil || startID == sqlir.InvalidNode {
		return false
	}

	prev := startID
	for cur := a.Nodes[startID].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstExpressionSubquery:
			return a.ChildByKind(cur, googlesql.ASTNodeKindAstQuery) != sqlir.InvalidNode

		case googlesql.ASTNodeKindAstInExpression, googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
			qID := a.ChildByKind(cur, googlesql.ASTNodeKindAstQuery)
			if qID != sqlir.InvalidNode && (prev == qID || a.Contains(qID, prev)) {
				return true
			}

		case googlesql.ASTNodeKindAstWithClauseEntry,
			googlesql.ASTNodeKindAstAliasedQuery,
			googlesql.ASTNodeKindAstQueryStatement,
			googlesql.ASTNodeKindAstSubpipelineStatement:
			return false

		default:
		}
		prev = cur
	}

	return false
}

// Known Limitations / Deferred 20/80 Follow-Ups (AST scoping & BQM002/BQP004 helpers):
//   - Pipe `TEE` / `FORK` side-effect subpipelines, `|> IF` branch unions, and
//     `|> RECURSIVE UNION` / `WITH RECURSIVE ... WITH DEPTH` corner cases use
//     conservative AST fallbacks rather than full pipe dataflow simulation.
//   - Postfix schema modifier output aliases (`PIVOT(...) AS p`,
//     `UNPIVOT(...) AS p`, `MATCH_RECOGNIZE(...) AS p` followed by `p.*`),
//     raw, triple-quoted, and empty-string `PIVOT` literals (`r'...'`,
//     `p__empty_string_value`), and pipe `|> SELECT AS VALUE ... |> AS d`
//     scalar-table propagation remain deferred follow-ups.
//   - Exotic `UNNEST` element expressions (`ARRAY(SELECT AS STRUCT ...)`,
//     `CAST(... AS ARRAY<STRUCT<...>>)`, `IF(..., STRUCT(...), STRUCT(...))`)
//     and `FlatResolved` `ARRAY<STRUCT>` disambiguation for unqualified `UNNEST`
//     aliases, along with obscure pipe/analytic/`STRUCT` shadowing combinations,
//     are accepted as conservative 20/80 scope boundaries for future refinement.
func subqueryIsCorrelatedAST(a *sqlir.FlatAST, qID uint32) bool {
	if a == nil || qID == sqlir.InvalidNode {
		return false
	}

	subEnd := a.Nodes[qID].SubtreeEnd
	for _, ref := range a.Scope().ColumnRefs(sqlir.InvalidNode) {
		if ref.Node <= qID || ref.Node >= subEnd {
			continue
		}

		if isCorrelatedColumnRef(a, qID, ref) {
			return true
		}
	}

	return false
}

func isCorrelatedColumnRef(a *sqlir.FlatAST, qID uint32, ref sqlir.ColRefEntry) bool {
	if len(ref.Parts) == 0 {
		return false
	}

	parent := a.Nodes[ref.Node].Parent
	if parent != sqlir.InvalidNode &&
		(a.Kind(parent) == googlesql.ASTNodeKindAstFunctionCall || a.Kind(parent) == googlesql.ASTNodeKindAstTvf) &&
		a.Nodes[parent].FirstChild == ref.Node {
		return false
	}

	isQual := ref.IsQualified || (parent != sqlir.InvalidNode &&
		a.Kind(parent) == googlesql.ASTNodeKindAstDotIdentifier &&
		a.Nodes[parent].FirstChild == ref.Node)

	name := ref.Parts[0]
	if isBoundByLambdaOrWithInSubtree(a, ref.Node, qID, name) {
		return false
	}

	if hasLocalSelectAliasInSubtree(a, qID, ref.Node, name) {
		return false
	}

	if !isQual {
		if _, ok := a.Scope().LookupDeclaredVar(name, ref.Node); ok {
			return false
		}

		if qualBoundInQuerySubtree(a, qID, ref.Node, name) {
			return false
		}

		return !hasInnerBindingForRef(a, qID, ref.Node, name, false)
	}

	if qualBoundInQuerySubtree(a, qID, ref.Node, name) {
		return false
	}

	if hasInnerBindingForRef(a, qID, ref.Node, name, true) {
		return false
	}

	return outerScopeHasTableAlias(a, qID, name) || !hasInnerBindingForRef(a, qID, ref.Node, name, false)
}

func isBoundByLambdaOrWithInSubtree(a *sqlir.FlatAST, refNode, stopAnc uint32, name string) bool {
	lower := strings.ToLower(name)
	for cur := a.Nodes[refNode].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstLambda:
			argList := a.Nodes[cur].FirstChild
			if argList != sqlir.InvalidNode && argList != refNode && !a.Contains(argList, refNode) {
				if subtreeHasIdent(a, argList, lower) {
					return true
				}
			}
		case googlesql.ASTNodeKindAstWithExpression:
			if withExprBindsBeforeRef(a, cur, refNode, lower) {
				return true
			}
		default:
		}
		if cur == stopAnc {
			break
		}
	}

	return false
}

func subtreeHasIdent(a *sqlir.FlatAST, rootID uint32, lowerName string) bool {
	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < subEnd; i++ {
		if a.Kind(i) == googlesql.ASTNodeKindAstIdentifier && strings.EqualFold(identValue(a, i), lowerName) {
			return true
		}
	}

	return false
}

func withExprBindsBeforeRef(a *sqlir.FlatAST, withID, refNode uint32, lowerName string) bool {
	varList := a.Nodes[withID].FirstChild
	if varList == sqlir.InvalidNode {
		return false
	}

	for entry := a.Nodes[varList].FirstChild; entry != sqlir.InvalidNode; entry = a.Nodes[entry].NextSibling {
		if entry >= refNode || a.Contains(entry, refNode) {
			break
		}
		if strings.EqualFold(extractNodeAlias(a, entry), lowerName) {
			return true
		}
	}

	return false
}

func hasLocalSelectAliasInSubtree(a *sqlir.FlatAST, qID, refNode uint32, name string) bool {
	lower := strings.ToLower(name)
	inConsumer := false
	for cur := a.Nodes[refNode].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		ck := a.Kind(cur)
		switch {
		case isLocalAliasConsumerKind(ck):
			inConsumer = true
		case ck == googlesql.ASTNodeKindAstSelect:
			if inConsumer && selectAliasesContainBefore(a, a.Scope().SelectAliases(cur), refNode, lower) {
				return true
			}
			inConsumer = false
		case ck == googlesql.ASTNodeKindAstQuery:
			if inConsumer && querySelectAliasesContainBefore(a, cur, refNode, lower) {
				return true
			}
			inConsumer = false
		case isLocalAliasBoundaryKind(ck):
			inConsumer = false
		}
		if cur == qID {
			break
		}
	}

	return false
}

func isLocalAliasConsumerKind(ck googlesql.ASTNodeKind) bool {
	switch ck {
	case googlesql.ASTNodeKindAstGroupBy,
		googlesql.ASTNodeKindAstHaving,
		googlesql.ASTNodeKindAstQualify,
		googlesql.ASTNodeKindAstOrderBy:
		return true
	default:
		return false
	}
}

func isLocalAliasBoundaryKind(ck googlesql.ASTNodeKind) bool {
	if isPipeStageKind(ck) {
		return true
	}

	switch ck {
	case googlesql.ASTNodeKindAstSelectList,
		googlesql.ASTNodeKindAstWindowSpecification,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstInExpression,
		googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
		return true
	default:
		return false
	}
}

func querySelectAliasesContainBefore(a *sqlir.FlatAST, queryID, refNode uint32, lowerName string) bool {
	selID := a.ChildByKind(queryID, googlesql.ASTNodeKindAstSelect)

	return selID != sqlir.InvalidNode && selectAliasesContainBefore(a, a.Scope().SelectAliases(selID), refNode, lowerName)
}

func selectAliasesContainBefore(a *sqlir.FlatAST, aliases []sqlir.SelectAliasEntry, refNode uint32, lowerName string) bool {
	for _, sa := range aliases {
		if sa.LowerAlias == lowerName && sa.ColumnNode < refNode && !a.Contains(sa.ColumnNode, refNode) {
			return true
		}
	}

	return false
}

type bindingTarget uint8

const (
	bindColumn bindingTarget = iota
	bindRangeVar
)

type colBindingQuery struct {
	visited        nodeVisitedSet
	target         bindingTarget
	strictExplicit bool
}

func (q *colBindingQuery) opaqueDefault() bool {
	return q == nil || !q.strictExplicit
}

func hasInnerBindingForRef(a *sqlir.FlatAST, qID, refNode uint32, name string, strictExplicit bool) bool {
	q := colBindingQuery{
		target:         bindColumn,
		strictExplicit: strictExplicit,
	}

	return bindingInAncestorChain(a, refNode, qID, refNode, sqlir.InvalidNode, name, &q)
}

func qualBoundInQuerySubtree(a *sqlir.FlatAST, qID, refNode uint32, qual string) bool {
	q := colBindingQuery{target: bindRangeVar}

	return bindingInAncestorChain(a, refNode, qID, refNode, sqlir.InvalidNode, qual, &q)
}

func outerScopeHasTableAlias(a *sqlir.FlatAST, qID uint32, qual string) bool {
	if a == nil || qID == sqlir.InvalidNode {
		return false
	}

	q := colBindingQuery{target: bindRangeVar}

	return bindingInAncestorChain(a, a.Nodes[qID].Parent, sqlir.InvalidNode, qID, qID, qual, &q)
}

func bindingInAncestorChain(
	a *sqlir.FlatAST,
	startNode, stopAnc, effectiveRef, prev uint32,
	name string,
	q *colBindingQuery,
) bool {
	skippingTableSubquery := false
	for cur := startNode; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstTablePathExpression,
			googlesql.ASTNodeKindAstTvf:
			if q.target == bindColumn && !skippingTableSubquery && postfixOperatorInputBindsColumn(a, cur, prev, name, q) {
				return true
			}

			if a.Kind(cur) == googlesql.ASTNodeKindAstTableSubquery {
				skippingTableSubquery = true
			}
		case googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstInExpression,
			googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
			if skippingTableSubquery && isExprSubqueryQueryChild(a, cur, prev) {
				skippingTableSubquery = false
				effectiveRef = cur
			}
		default:
			if !skippingTableSubquery && nodeBindsForRef(a, cur, effectiveRef, name, q) {
				return true
			}
		}

		if cur == stopAnc {
			break
		}

		prev = cur
	}

	return false
}

func postfixOperatorInputBindsColumn(
	a *sqlir.FlatAST,
	tableExprID, prev uint32,
	name string,
	q *colBindingQuery,
) bool {
	if prev == sqlir.InvalidNode || !isPostfixTableOperatorKind(a.Kind(prev)) {
		return false
	}

	if a.Kind(tableExprID) == googlesql.ASTNodeKindAstTableSubquery {
		qChild := a.ChildByKind(tableExprID, googlesql.ASTNodeKindAstQuery)

		return qChild != sqlir.InvalidNode && queryExposesAST(a, qChild, name, q)
	}

	return tableExprBaseExposesColumnAST(a, tableExprID, name, q)
}

func isPostfixTableOperatorKind(ck googlesql.ASTNodeKind) bool {
	switch ck {
	case googlesql.ASTNodeKindAstPivotClause,
		googlesql.ASTNodeKindAstUnpivotClause,
		googlesql.ASTNodeKindAstMatchRecognizeClause,
		googlesql.ASTNodeKindAstSampleClause:
		return true
	default:
		return false
	}
}

func tableExprBaseExposesColumnAST(a *sqlir.FlatAST, nodeID uint32, name string, q *colBindingQuery) bool {
	if a.Kind(nodeID) == googlesql.ASTNodeKindAstTablePathExpression {
		if pathID := a.ChildByKind(nodeID, googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
			parts := a.PathParts(pathID)
			if len(parts) == 1 {
				if cte, ok := a.Scope().LookupCTE(parts[0], nodeID); ok && cte.QueryNode != sqlir.InvalidNode {
					return aliasedQueryExposesColumnAST(a, cte, name, q)
				}
			}
		}
	}

	return q.opaqueDefault()
}

func isExprSubqueryQueryChild(a *sqlir.FlatAST, wrapperID, prev uint32) bool {
	qChild := a.ChildByKind(wrapperID, googlesql.ASTNodeKindAstQuery)

	return qChild != sqlir.InvalidNode && (prev == qChild || a.Contains(qChild, prev))
}

func nodeBindsForRef(a *sqlir.FlatAST, cur, refNode uint32, name string, q *colBindingQuery) bool {
	switch a.Kind(cur) {
	case googlesql.ASTNodeKindAstSelect:
		if parent := a.Nodes[cur].Parent; parent != sqlir.InvalidNode && isPipeStageNode(a, parent) {
			return false
		}

		fromID := a.ChildByKind(cur, googlesql.ASTNodeKindAstFromClause)
		if fromID == sqlir.InvalidNode {
			return false
		}

		return fromClauseOrJoinBindsForRef(a, cur, fromID, refNode, name, q)

	case googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(cur, googlesql.ASTNodeKindAstFromClause)
		if fromID == sqlir.InvalidNode {
			return false
		}

		return fromClauseOrJoinBindsForRef(a, cur, fromID, refNode, name, q)

	case googlesql.ASTNodeKindAstTableClause:
		return q.target == bindColumn && tableClauseExposesColumnAST(a, cur, name, q)

	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
		return pipeContainerBindsRefAST(a, cur, refNode, name, q)

	case googlesql.ASTNodeKindAstForInStatement, googlesql.ASTNodeKindAstGqlFor:
		return q.target == bindRangeVar && forLoopExposesAliasForRef(a, cur, refNode, name)

	case googlesql.ASTNodeKindAstGraphTableQuery:
		if q.target != bindRangeVar {
			return false
		}

		_, ok := collectGraphElementVars(a, cur)[strings.ToLower(name)]

		return ok

	case googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstUpdateStatement,
		googlesql.ASTNodeKindAstMergeStatement:
		if q.target != bindRangeVar {
			return false
		}

		_, ok := a.Scope().LookupTableAlias(name, cur)

		return ok

	default:
		return false
	}
}

func fromClauseOrJoinBindsForRef(
	a *sqlir.FlatAST,
	scopeID, fromOrJoinID, refNode uint32,
	name string,
	q *colBindingQuery,
) bool {
	if fromSourcesBindForRef(a, scopeID, collectFromSources(a, fromOrJoinID), refNode, name, q) {
		return true
	}

	return q.target == bindColumn && usingClausesBindColumnForRef(a, scopeID, fromOrJoinID, refNode, name)
}

func usingClausesBindColumnForRef(
	a *sqlir.FlatAST,
	scopeID, rootID, refNode uint32,
	name string,
) bool {
	if a == nil || rootID == sqlir.InvalidNode || name == "" {
		return false
	}

	onJoin := sqlir.InvalidNode
	refInsideRoot := false
	if refNode != sqlir.InvalidNode {
		onJoin = enclosingJoinOfOnClause(a, scopeID, refNode)
		refInsideRoot = rootID == refNode || a.Contains(rootID, refNode)
	}

	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < subEnd; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstUsingClause:
			if usingClauseVisibleToRef(a, i, refNode, onJoin, refInsideRoot) && usingClauseHasColumn(a, i, name) {
				return true
			}
			i = a.Nodes[i].SubtreeEnd

		case googlesql.ASTNodeKindAstTablePathExpression,
			googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
			googlesql.ASTNodeKindAstUnnestExpression,
			googlesql.ASTNodeKindAstGraphTableQuery,
			googlesql.ASTNodeKindAstTvf,
			googlesql.ASTNodeKindAstOnClause,
			googlesql.ASTNodeKindAstQuery:
			if i == rootID {
				i++
				continue
			}
			i = a.Nodes[i].SubtreeEnd

		default:
			i++
		}
	}

	return false
}

func usingClauseVisibleToRef(a *sqlir.FlatAST, usingID, refNode, onJoin uint32, refInsideRoot bool) bool {
	if refNode == sqlir.InvalidNode {
		return true
	}
	if usingID == refNode || a.Contains(usingID, refNode) {
		return false
	}
	if onJoin != sqlir.InvalidNode {
		return a.Contains(onJoin, usingID)
	}
	if refInsideRoot {
		joinParent := a.Nodes[usingID].Parent
		return joinParent != sqlir.InvalidNode && !a.Contains(joinParent, refNode) && usingID < refNode
	}

	return true
}

func usingClauseHasColumn(a *sqlir.FlatAST, usingID uint32, name string) bool {
	for ch := a.Nodes[usingID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) == googlesql.ASTNodeKindAstIdentifier && strings.EqualFold(identValue(a, ch), name) {
			return true
		}
	}

	return false
}

func fromSourcesBindForRef(
	a *sqlir.FlatAST,
	scopeID uint32,
	sources []fromSourceInfo,
	refNode uint32,
	name string,
	q *colBindingQuery,
) bool {
	onJoin := enclosingJoinOfOnClause(a, scopeID, refNode)
	for _, src := range sources {
		if refNode != sqlir.InvalidNode && (src.nodeID == refNode || a.Contains(src.nodeID, refNode)) {
			// A FROM item cannot bind references inside its own input expression
			// (e.g. UNNEST(arr)), nor can subsequent FROM items.
			return false
		}

		if onJoin != sqlir.InvalidNode && !a.Contains(onJoin, src.nodeID) {
			continue
		}

		if q.target == bindRangeVar {
			if fromSourceExposesAlias(a, src, name, q) {
				return true
			}
		} else if fromSourceExposesColumnAST(a, scopeID, src, name, q) {
			return true
		}
	}

	return false
}

func fromSourceExposesColumnAST(
	a *sqlir.FlatAST,
	scopeID uint32,
	src fromSourceInfo,
	name string,
	q *colBindingQuery,
) bool {
	switch src.kind {
	case fromSourceTable:
		baseExposes := q.opaqueDefault()
		if len(src.parts) == 1 {
			if cte, ok := a.Scope().LookupCTE(src.parts[0], scopeID); ok && cte.QueryNode != sqlir.InvalidNode {
				baseExposes = aliasedQueryExposesColumnAST(a, cte, name, q)
			}
		}

		return applyPostfixModifiersExposesColumnAST(a, src.nodeID, baseExposes, name, q)

	case fromSourceSubquery:
		qID := a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstQuery)
		baseExposes := queryExposesAST(a, qID, name, q)

		return applyPostfixModifiersExposesColumnAST(a, src.nodeID, baseExposes, name, q)

	case fromSourceUnnest:
		return unnestExposesColumnAST(a, src.nodeID, name, q)

	default:
		return applyPostfixModifiersExposesColumnAST(a, src.nodeID, q.opaqueDefault(), name, q)
	}
}

func aliasedQueryExposesColumnAST(a *sqlir.FlatAST, cte sqlir.CTEEntry, name string, q *colBindingQuery) bool {
	if cte.QueryNode == sqlir.InvalidNode {
		return false
	}
	if parent := a.Nodes[cte.QueryNode].Parent; parent != sqlir.InvalidNode && a.Kind(parent) == googlesql.ASTNodeKindAstAliasedQuery {
		if mods := a.ChildByKind(parent, googlesql.ASTNodeKindAstAliasedQueryModifiers); mods != sqlir.InvalidNode {
			if depthMod := a.ChildByKind(mods, googlesql.ASTNodeKindAstRecursionDepthModifier); depthMod != sqlir.InvalidNode {
				depthName := extractNodeAlias(a, depthMod)
				if depthName == "" {
					depthName = "depth"
				}
				if strings.EqualFold(depthName, name) {
					return true
				}
			}
		}
	}

	return queryExposesAST(a, cte.QueryNode, name, q)
}

func applyPostfixModifiersExposesColumnAST(
	a *sqlir.FlatAST,
	nodeID uint32,
	exposes bool,
	name string,
	q *colBindingQuery,
) bool {
	for c := a.Nodes[nodeID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstPivotClause:
			exposes = pivotClauseExposesColumnAST(a, c, exposes, name)
		case googlesql.ASTNodeKindAstUnpivotClause:
			exposes = unpivotClauseExposesColumnAST(a, c, exposes, name)
		case googlesql.ASTNodeKindAstMatchRecognizeClause:
			exposes = matchRecognizeClauseExposesColumnAST(a, c, exposes, name, q)
		default:
		}
	}

	return exposes
}

func pivotClauseExposesColumnAST(a *sqlir.FlatAST, pivotID uint32, inputExposes bool, name string) bool {
	if pivotID == sqlir.InvalidNode {
		return inputExposes
	}

	if pivotGeneratedColumnsExpose(a, pivotID, name) {
		return true
	}

	return inputExposes && !pivotClauseReferencesColumnAST(a, pivotID, name)
}

func pivotGeneratedColumnsExpose(a *sqlir.FlatAST, pivotID uint32, name string) bool {
	exprListID := a.ChildByKind(pivotID, googlesql.ASTNodeKindAstPivotExpressionList)
	valListID := a.ChildByKind(pivotID, googlesql.ASTNodeKindAstPivotValueList)
	if exprListID == sqlir.InvalidNode || valListID == sqlir.InvalidNode {
		return false
	}

	var exprs []uint32
	for pe := a.Nodes[exprListID].FirstChild; pe != sqlir.InvalidNode; pe = a.Nodes[pe].NextSibling {
		if a.Kind(pe) == googlesql.ASTNodeKindAstPivotExpression {
			exprs = append(exprs, pe)
		}
	}

	isSingleExpr := len(exprs) == 1
	for _, pe := range exprs {
		prefix, ok := pivotExprPrefix(a, pe, isSingleExpr)
		if !ok {
			continue
		}
		if pivotValueListMatchesPrefix(a, valListID, prefix, name) {
			return true
		}
	}

	return false
}

func pivotExprPrefix(a *sqlir.FlatAST, pe uint32, isSingleExpr bool) (string, bool) {
	if exprAlias := extractNodeAlias(a, pe); exprAlias != "" {
		return exprAlias + "_", true
	}
	if isSingleExpr {
		return "", true
	}

	return "", false
}

func pivotValueListMatchesPrefix(a *sqlir.FlatAST, valListID uint32, prefix, name string) bool {
	for pv := a.Nodes[valListID].FirstChild; pv != sqlir.InvalidNode; pv = a.Nodes[pv].NextSibling {
		if a.Kind(pv) != googlesql.ASTNodeKindAstPivotValue {
			continue
		}
		if valName := pivotValueColumnSuffix(a, pv); valName != "" && strings.EqualFold(prefix+valName, name) {
			return true
		}
	}

	return false
}

func pivotValueColumnSuffix(a *sqlir.FlatAST, pv uint32) string {
	if alias := extractNodeAlias(a, pv); alias != "" {
		return alias
	}
	valID := a.Nodes[pv].FirstChild
	if valID == sqlir.InvalidNode || a.Kind(valID) != googlesql.ASTNodeKindAstStringLiteral {
		return ""
	}
	comp := a.Nodes[valID].FirstChild
	if comp == sqlir.InvalidNode || a.Nodes[comp].NextSibling != sqlir.InvalidNode ||
		a.Kind(comp) != googlesql.ASTNodeKindAstStringLiteralComponent {
		return ""
	}
	raw := a.Text(comp)
	if len(raw) < 2 || (raw[0] != '\'' && raw[0] != '"') || raw[len(raw)-1] != raw[0] || strings.ContainsRune(raw, '\\') {
		return ""
	}
	inner := raw[1 : len(raw)-1]
	if inner == "" {
		return "empty_string_value"
	}

	return inner
}

func pivotClauseReferencesColumnAST(a *sqlir.FlatAST, pivotID uint32, name string) bool {
	valListID := a.ChildByKind(pivotID, googlesql.ASTNodeKindAstPivotValueList)
	aliasID := a.ChildByKind(pivotID, googlesql.ASTNodeKindAstAlias)
	for ch := a.Nodes[pivotID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if ch == valListID || ch == aliasID {
			continue
		}
		if subtreeReferencesTopColumnIdent(a, ch, name) {
			return true
		}
	}

	return false
}

func subtreeReferencesTopColumnIdent(a *sqlir.FlatAST, rootID uint32, name string) bool {
	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < subEnd; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstAlias:
			i = a.Nodes[i].SubtreeEnd
		case googlesql.ASTNodeKindAstFunctionCall, googlesql.ASTNodeKindAstTvf:
			if fc := a.Nodes[i].FirstChild; fc != sqlir.InvalidNode {
				i = a.Nodes[fc].SubtreeEnd
			} else {
				i++
			}
		case googlesql.ASTNodeKindAstDotIdentifier:
			if fc := a.Nodes[i].FirstChild; fc != sqlir.InvalidNode && subtreeReferencesTopColumnIdent(a, fc, name) {
				return true
			}
			i = a.Nodes[i].SubtreeEnd
		case googlesql.ASTNodeKindAstIdentifier:
			if strings.EqualFold(identValue(a, i), name) {
				return true
			}
			i = a.Nodes[i].SubtreeEnd
		case googlesql.ASTNodeKindAstPathExpression:
			if parts := a.PathParts(i); len(parts) > 0 && strings.EqualFold(parts[0], name) {
				return true
			}
			i = a.Nodes[i].SubtreeEnd
		default:
			i++
		}
	}

	return false
}

func unpivotClauseExposesColumnAST(a *sqlir.FlatAST, unpivotID uint32, inputExposes bool, name string) bool {
	if unpivotID == sqlir.InvalidNode {
		return inputExposes
	}

	if valColsID := a.ChildByKind(unpivotID, googlesql.ASTNodeKindAstPathExpressionList); valColsID != sqlir.InvalidNode {
		for ch := a.Nodes[valColsID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
			if a.Kind(ch) == googlesql.ASTNodeKindAstPathExpression {
				parts := a.PathParts(ch)
				if len(parts) == 1 && strings.EqualFold(parts[0], name) {
					return true
				}
			}
		}
	}

	if nameColID := a.ChildByKind(unpivotID, googlesql.ASTNodeKindAstPathExpression); nameColID != sqlir.InvalidNode {
		parts := a.PathParts(nameColID)
		if len(parts) == 1 && strings.EqualFold(parts[0], name) {
			return true
		}
	}

	if inputExposes && !unpivotClauseConsumesColumnAST(a, unpivotID, name) {
		return true
	}

	return false
}

func unpivotClauseConsumesColumnAST(a *sqlir.FlatAST, unpivotID uint32, name string) bool {
	inListID := a.ChildByKind(unpivotID, googlesql.ASTNodeKindAstUnpivotInItemList)
	if inListID == sqlir.InvalidNode {
		return false
	}

	for item := a.Nodes[inListID].FirstChild; item != sqlir.InvalidNode; item = a.Nodes[item].NextSibling {
		if a.Kind(item) != googlesql.ASTNodeKindAstUnpivotInItem {
			continue
		}
		pathListID := a.ChildByKind(item, googlesql.ASTNodeKindAstPathExpressionList)
		if pathListID == sqlir.InvalidNode {
			continue
		}
		for ch := a.Nodes[pathListID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
			if a.Kind(ch) == googlesql.ASTNodeKindAstPathExpression {
				parts := a.PathParts(ch)
				if len(parts) > 0 && strings.EqualFold(parts[0], name) {
					return true
				}
			}
		}
	}

	return false
}

func matchRecognizeClauseExposesColumnAST(
	a *sqlir.FlatAST,
	mrID uint32,
	inputExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if mrID == sqlir.InvalidNode {
		return inputExposes
	}

	if matchRecognizePartitionByExposes(a, mrID, name) || matchRecognizeMeasuresExpose(a, mrID, name, q) {
		return true
	}

	return inputExposes && matchRecognizeIsAllRowsPerMatch(a, mrID)
}

func matchRecognizePartitionByExposes(a *sqlir.FlatAST, mrID uint32, name string) bool {
	partByID := a.ChildByKind(mrID, googlesql.ASTNodeKindAstPartitionBy)
	if partByID == sqlir.InvalidNode {
		return false
	}
	for ch := a.Nodes[partByID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstHint && exprImplicitAliasEquals(a, ch, name) {
			return true
		}
	}

	return false
}

func matchRecognizeMeasuresExpose(a *sqlir.FlatAST, mrID uint32, name string, q *colBindingQuery) bool {
	// ASTMatchRecognizeClause has optional `measures` (ASTSelectList) before
	// required `pattern_variable_definition_list` (ASTSelectList).
	var selectLists []uint32
	for ch := a.Nodes[mrID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) == googlesql.ASTNodeKindAstSelectList {
			selectLists = append(selectLists, ch)
		}
	}
	if len(selectLists) < 2 {
		return false
	}

	measuresID := selectLists[0]
	for col := a.Nodes[measuresID].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
		if a.Kind(col) == googlesql.ASTNodeKindAstSelectColumn &&
			selectColumnExposesName(a, mrID, col, false, name, q) {
			return true
		}
	}

	return false
}

func matchRecognizeIsAllRowsPerMatch(a *sqlir.FlatAST, mrID uint32) bool {
	optsID := a.ChildByKind(mrID, googlesql.ASTNodeKindAstOptionsList)
	if optsID == sqlir.InvalidNode {
		return false
	}
	raw := strings.ToUpper(a.Text(optsID))

	return strings.Contains(raw, "ALL") && strings.Contains(raw, "ROWS")
}

func tableClauseExposesColumnAST(a *sqlir.FlatAST, tcID uint32, name string, q *colBindingQuery) bool {
	if pathID := a.ChildByKind(tcID, googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
		parts := a.PathParts(pathID)
		if len(parts) == 1 {
			if cte, ok := a.Scope().LookupCTE(parts[0], tcID); ok && cte.QueryNode != sqlir.InvalidNode {
				return aliasedQueryExposesColumnAST(a, cte, name, q)
			}
		}
	}

	return q.opaqueDefault()
}

func pipeContainerBindsRefAST(a *sqlir.FlatAST, containerID, refNode uint32, name string, q *colBindingQuery) bool {
	exposes := false
	if a.Kind(containerID) == googlesql.ASTNodeKindAstSubpipeline {
		exposes = subpipelineInitialExposesAST(a, containerID, name, q)
	}

	prevQueryExpr := sqlir.InvalidNode
	for c := a.Nodes[containerID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if c == refNode || a.Contains(c, refNode) {
			return refInContainerChildIsBound(a, c, prevQueryExpr, refNode, exposes, name, q)
		}
		if isQueryExprKind(a.Kind(c)) {
			prevQueryExpr = c
		}
		exposes = stepPipeExposesAST(a, c, exposes, name, q)
	}

	return false
}

func refInContainerChildIsBound(
	a *sqlir.FlatAST,
	childID, prevQueryExpr, refNode uint32,
	incomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	switch a.Kind(childID) {
	case googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(childID, googlesql.ASTNodeKindAstFromClause)
		return fromID != sqlir.InvalidNode && fromClauseOrJoinBindsForRef(a, childID, fromID, refNode, name, q)

	case googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstTableClause, googlesql.ASTNodeKindAstSubpipeline:
		return false

	case googlesql.ASTNodeKindAstOrderBy:
		if incomingExposes {
			return true
		}
		if prevQueryExpr != sqlir.InvalidNode &&
			a.Kind(prevQueryExpr) == googlesql.ASTNodeKindAstSelect &&
			(a.Nodes[prevQueryExpr].Flags&sqlir.FlagDistinct) == 0 {
			fromID := a.ChildByKind(prevQueryExpr, googlesql.ASTNodeKindAstFromClause)
			return fromID != sqlir.InvalidNode && fromClauseOrJoinBindsForRef(a, prevQueryExpr, fromID, refNode, name, q)
		}

		return false

	case googlesql.ASTNodeKindAstLimitOffset,
		googlesql.ASTNodeKindAstPipeLimitOffset,
		googlesql.ASTNodeKindAstPipeCall,
		googlesql.ASTNodeKindAstPipeFork,
		googlesql.ASTNodeKindAstPipeTee,
		googlesql.ASTNodeKindAstPipeLog,
		googlesql.ASTNodeKindAstPipeSetOperation,
		googlesql.ASTNodeKindAstPipeRecursiveUnion,
		googlesql.ASTNodeKindAstSetOperation,
		googlesql.ASTNodeKindAstAliasedQueryExpression:
		return false

	case googlesql.ASTNodeKindAstPipeIf:
		if pipeIfContainsInBranchSubpipeline(a, childID, refNode) {
			return false
		}

		return incomingExposes

	case googlesql.ASTNodeKindAstPipeJoin:
		if incomingExposes {
			return true
		}
		joinID := a.ChildByKind(childID, googlesql.ASTNodeKindAstJoin)

		return joinID != sqlir.InvalidNode && fromClauseOrJoinBindsForRef(a, childID, joinID, refNode, name, q)

	default:
		return incomingExposes
	}
}

func pipeIfContainsInBranchSubpipeline(a *sqlir.FlatAST, pipeIfID, targetNode uint32) bool {
	for ch := a.Nodes[pipeIfID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstPipeIfCase:
			subID := a.ChildByKind(ch, googlesql.ASTNodeKindAstSubpipeline)
			if subID != sqlir.InvalidNode && (subID == targetNode || a.Contains(subID, targetNode)) {
				return true
			}
		case googlesql.ASTNodeKindAstSubpipeline:
			if ch == targetNode || a.Contains(ch, targetNode) {
				return true
			}
		default:
		}
	}

	return false
}

func subpipelineInitialExposesAST(a *sqlir.FlatAST, subID uint32, name string, q *colBindingQuery) bool {
	if q.target == bindRangeVar {
		if cp := a.Nodes[subID].Parent; cp != sqlir.InvalidNode && a.Kind(cp) == googlesql.ASTNodeKindAstPipeRecursiveUnion {
			if alias := extractNodeAlias(a, cp); alias != "" {
				return strings.EqualFold(alias, name)
			}
		}
	}

	targetStage := subpipelineParentTargetStage(a, subID)
	if targetStage == sqlir.InvalidNode {
		return false
	}

	return pipeStageIncomingExposesAST(a, targetStage, name, q)
}

func pipeStageIncomingExposesAST(a *sqlir.FlatAST, stageID uint32, name string, q *colBindingQuery) bool {
	if stageID == sqlir.InvalidNode {
		return false
	}

	container := a.Nodes[stageID].Parent
	if container == sqlir.InvalidNode {
		return false
	}

	exposes := false
	if a.Kind(container) == googlesql.ASTNodeKindAstSubpipeline {
		exposes = subpipelineInitialExposesAST(a, container, name, q)
	}

	for c := a.Nodes[container].FirstChild; c != sqlir.InvalidNode && c != stageID; c = a.Nodes[c].NextSibling {
		exposes = stepPipeExposesAST(a, c, exposes, name, q)
	}

	return exposes
}

func stepPipeExposesAST(
	a *sqlir.FlatAST,
	c uint32,
	prevExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	ck := a.Kind(c)
	switch ck {
	case googlesql.ASTNodeKindAstSubpipeline:
		exposes := prevExposes
		for sc := a.Nodes[c].FirstChild; sc != sqlir.InvalidNode; sc = a.Nodes[sc].NextSibling {
			exposes = stepPipeExposesAST(a, sc, exposes, name, q)
		}

		return exposes
	case googlesql.ASTNodeKindAstPipeJoin:
		if prevExposes {
			return true
		}

		joinID := a.ChildByKind(c, googlesql.ASTNodeKindAstJoin)

		return joinID != sqlir.InvalidNode && fromClauseOrJoinBindsForRef(a, c, joinID, sqlir.InvalidNode, name, q)
	case googlesql.ASTNodeKindAstPipeDrop:
		return prevExposes && !pipeDropDropsColumnAST(a, c, name)
	case googlesql.ASTNodeKindAstPipeIf:
		return stepPipeIfExposesAST(a, c, prevExposes, name, q)
	default:
	}

	if q.target == bindRangeVar {
		return stepPipeExposesRangeVarStage(a, c, ck, prevExposes, name, q)
	}

	return stepPipeExposesColumnStage(a, c, ck, prevExposes, name, q)
}

func stepPipeExposesRangeVarStage(
	a *sqlir.FlatAST,
	c uint32,
	ck googlesql.ASTNodeKind,
	prevExposes bool,
	qual string,
	q *colBindingQuery,
) bool {
	switch {
	case ck == googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(c, googlesql.ASTNodeKindAstFromClause)

		return fromID != sqlir.InvalidNode && fromClauseOrJoinBindsForRef(a, c, fromID, sqlir.InvalidNode, qual, q)
	case ck == googlesql.ASTNodeKindAstQuery:
		return queryExposesAST(a, c, qual, q)
	case ck == googlesql.ASTNodeKindAstAliasedQueryExpression:
		return queryExposesAST(a, a.ChildByKind(c, googlesql.ASTNodeKindAstQuery), qual, q)
	case ck == googlesql.ASTNodeKindAstPipeAs:
		return strings.EqualFold(extractNodeAlias(a, c), qual)
	case ck == googlesql.ASTNodeKindAstPipeSet:
		return prevExposes && !pipeSetSetsColumnAST(a, c, qual)
	case pipeStageResetsAliasScope(ck):
		return pipeStageOutputAliasMatches(a, c, qual)
	default:
		return prevExposes
	}
}

func stepPipeExposesColumnStage(
	a *sqlir.FlatAST,
	c uint32,
	ck googlesql.ASTNodeKind,
	prevExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	switch {
	case isQueryExprKind(ck):
		return queryExprExposesColumnAST(a, c, name, q)
	case ck == googlesql.ASTNodeKindAstPipeSelect:
		selID := a.ChildByKind(c, googlesql.ASTNodeKindAstSelect)

		return selectExposesColumnAST(a, selID, prevExposes, name, q)
	case ck == googlesql.ASTNodeKindAstPipeAggregate:
		selID := a.ChildByKind(c, googlesql.ASTNodeKindAstSelect)

		return selectExposesColumnAST(a, selID, prevExposes, name, q) ||
			pipeAggregateGroupByExposesColumnAST(a, selID, name)
	case ck == googlesql.ASTNodeKindAstPipeExtend || ck == googlesql.ASTNodeKindAstPipeWindow:
		if prevExposes {
			return true
		}

		selID := a.ChildByKind(c, googlesql.ASTNodeKindAstSelect)

		return selectExposesColumnAST(a, selID, false, name, q)
	case ck == googlesql.ASTNodeKindAstPipeRename:
		return pipeRenameExposesColumnAST(a, c, prevExposes, name, q)
	case ck == googlesql.ASTNodeKindAstPipeSet:
		if pipeSetSetsColumnAST(a, c, name) {
			return true
		}

		return prevExposes
	case ck == googlesql.ASTNodeKindAstPipeAs:
		if !q.strictExplicit &&
			strings.EqualFold(extractNodeAlias(a, c), name) &&
			pipeAsInputIsScalarValueTable(a, c, q) {
			return true
		}

		return prevExposes
	case ck == googlesql.ASTNodeKindAstPipeRecursiveUnion:
		return prevExposes || pipeRecursiveUnionDepthExposesColumnAST(a, c, name)
	case ck == googlesql.ASTNodeKindAstPipePivot:
		return pivotClauseExposesColumnAST(a, a.ChildByKind(c, googlesql.ASTNodeKindAstPivotClause), prevExposes, name)
	case ck == googlesql.ASTNodeKindAstPipeUnpivot:
		return unpivotClauseExposesColumnAST(a, a.ChildByKind(c, googlesql.ASTNodeKindAstUnpivotClause), prevExposes, name)
	case ck == googlesql.ASTNodeKindAstPipeMatchRecognize:
		return matchRecognizeClauseExposesColumnAST(a, a.ChildByKind(c, googlesql.ASTNodeKindAstMatchRecognizeClause), prevExposes, name, q)
	case ck == googlesql.ASTNodeKindAstPipeCall:
		return q.opaqueDefault()
	default:
		return prevExposes
	}
}

func pipeSetSetsColumnAST(a *sqlir.FlatAST, setID uint32, name string) bool {
	for item := a.Nodes[setID].FirstChild; item != sqlir.InvalidNode; item = a.Nodes[item].NextSibling {
		if a.Kind(item) != googlesql.ASTNodeKindAstPipeSetItem {
			continue
		}
		colNode := a.Nodes[item].FirstChild
		if colNode != sqlir.InvalidNode && a.Kind(colNode) == googlesql.ASTNodeKindAstIdentifier &&
			strings.EqualFold(identValue(a, colNode), name) {
			return true
		}
	}

	return false
}

func pipeAsInputIsScalarValueTable(a *sqlir.FlatAST, pipeAsID uint32, q *colBindingQuery) bool {
	srcs := pipeFromSources(a, pipeAsID)
	if len(srcs) != 1 || srcs[0].schemaModified {
		return false
	}

	switch srcs[0].kind {
	case fromSourceUnnest:
		unnestExprID := srcs[0].nodeID
		if a.Kind(unnestExprID) != googlesql.ASTNodeKindAstUnnestExpression {
			unnestExprID = a.ChildByKind(unnestExprID, googlesql.ASTNodeKindAstUnnestExpression)
		}
		if unnestExprID == sqlir.InvalidNode {
			return false
		}
		firstArg := a.ChildByKind(unnestExprID, googlesql.ASTNodeKindAstExpressionWithOptAlias)
		if firstArg == sqlir.InvalidNode {
			return false
		}
		for sib := a.Nodes[firstArg].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
			if a.Kind(sib) == googlesql.ASTNodeKindAstExpressionWithOptAlias {
				return false
			}
		}
		exprID := a.Nodes[firstArg].FirstChild
		if exprID == sqlir.InvalidNode || a.Kind(exprID) == googlesql.ASTNodeKindAstAlias {
			return false
		}
		switch unnestArrayExprIsScalarValue(a, exprID) {
		case unnestElemScalar:
			return true
		case unnestElemStruct:
			return false
		default:
			return q.opaqueDefault()
		}

	case fromSourceSubquery:
		qID := a.ChildByKind(srcs[0].nodeID, googlesql.ASTNodeKindAstQuery)
		return queryIsScalarValueTable(a, qID, q)

	default:
		return false
	}
}

func queryIsScalarValueTable(a *sqlir.FlatAST, qID uint32, q *colBindingQuery) bool {
	if a == nil || qID == sqlir.InvalidNode {
		return false
	}
	selID := sqlir.InvalidNode
	for ch := a.Nodes[qID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstSelect || selID != sqlir.InvalidNode {
			return false
		}
		selID = ch
	}
	if selID == sqlir.InvalidNode {
		return false
	}
	selAsID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs)
	if selAsID == sqlir.InvalidNode || a.Payload(selAsID) != "as_mode=VALUE" {
		return false
	}
	selListID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if selListID == sqlir.InvalidNode {
		return false
	}
	firstCol := a.ChildByKind(selListID, googlesql.ASTNodeKindAstSelectColumn)
	if firstCol == sqlir.InvalidNode {
		return false
	}
	exprID := selectColExprNode(a, firstCol)
	if exprID == sqlir.InvalidNode {
		return false
	}
	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstStructConstructorWithKeyword,
		googlesql.ASTNodeKindAstStructConstructorWithParens:
		return false
	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBignumericLiteral,
		googlesql.ASTNodeKindAstStringLiteral,
		googlesql.ASTNodeKindAstBytesLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNullLiteral,
		googlesql.ASTNodeKindAstDateOrTimeLiteral,
		googlesql.ASTNodeKindAstIntervalExpr,
		googlesql.ASTNodeKindAstRangeLiteral,
		googlesql.ASTNodeKindAstUnaryExpression,
		googlesql.ASTNodeKindAstBinaryExpression,
		googlesql.ASTNodeKindAstAndExpr,
		googlesql.ASTNodeKindAstOrExpr,
		googlesql.ASTNodeKindAstConcatExpr,
		googlesql.ASTNodeKindAstBetweenExpression,
		googlesql.ASTNodeKindAstInExpression,
		googlesql.ASTNodeKindAstLikeExpression,
		googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
		return true
	default:
		return q.opaqueDefault()
	}
}

func pipeRecursiveUnionDepthExposesColumnAST(a *sqlir.FlatAST, recID uint32, name string) bool {
	modID := a.ChildByKind(recID, googlesql.ASTNodeKindAstRecursionDepthModifier)
	if modID == sqlir.InvalidNode {
		return false
	}

	depthName := extractNodeAlias(a, modID)
	if depthName == "" {
		depthName = "depth"
	}

	return strings.EqualFold(depthName, name)
}

func stepPipeIfExposesAST(
	a *sqlir.FlatAST,
	pipeIfID uint32,
	prevExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	hasBranch := false
	hasElse := false

	for ch := a.Nodes[pipeIfID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstPipeIfCase:
			subID := a.ChildByKind(ch, googlesql.ASTNodeKindAstSubpipeline)
			if subID == sqlir.InvalidNode {
				continue
			}

			hasBranch = true
			if !stepPipeExposesAST(a, subID, prevExposes, name, q) {
				return false
			}
		case googlesql.ASTNodeKindAstSubpipeline:
			hasElse = true
			hasBranch = true
			if !stepPipeExposesAST(a, ch, prevExposes, name, q) {
				return false
			}
		default:
		}
	}

	if !hasBranch {
		return prevExposes
	}

	if !hasElse && !prevExposes {
		return false
	}

	return true
}

func pipeDropDropsColumnAST(a *sqlir.FlatAST, dropID uint32, name string) bool {
	idList := a.ChildByKind(dropID, googlesql.ASTNodeKindAstIdentifierList)
	if idList == sqlir.InvalidNode {
		return false
	}

	for ch := a.Nodes[idList].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) == googlesql.ASTNodeKindAstIdentifier && strings.EqualFold(identValue(a, ch), name) {
			return true
		}
	}

	return false
}

func pipeAggregateGroupByExposesColumnAST(a *sqlir.FlatAST, selID uint32, name string) bool {
	if a == nil || selID == sqlir.InvalidNode {
		return false
	}

	gbID := a.ChildByKind(selID, googlesql.ASTNodeKindAstGroupBy)
	if gbID == sqlir.InvalidNode {
		return false
	}

	for item := a.Nodes[gbID].FirstChild; item != sqlir.InvalidNode; item = a.Nodes[item].NextSibling {
		if a.Kind(item) == googlesql.ASTNodeKindAstGroupingItem && groupingItemExposesColumnAST(a, item, name) {
			return true
		}
	}

	return false
}

func groupingItemExposesColumnAST(a *sqlir.FlatAST, item uint32, name string) bool {
	if alias := extractNodeAlias(a, item); alias != "" {
		return strings.EqualFold(alias, name)
	}

	exprID := selectColExprNode(a, item)
	if exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstRollup, googlesql.ASTNodeKindAstCube:
		return childrenImplicitAliasEqual(a, exprID, name)
	case googlesql.ASTNodeKindAstGroupingSetList:
		return groupingSetListExposesColumnAST(a, exprID, name)
	default:
		return exprImplicitAliasEquals(a, exprID, name)
	}
}

func groupingSetListExposesColumnAST(a *sqlir.FlatAST, listID uint32, name string) bool {
	for gs := a.Nodes[listID].FirstChild; gs != sqlir.InvalidNode; gs = a.Nodes[gs].NextSibling {
		if a.Kind(gs) != googlesql.ASTNodeKindAstGroupingSet {
			continue
		}
		ch := a.Nodes[gs].FirstChild
		if ch == sqlir.InvalidNode {
			continue
		}
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstRollup,
			googlesql.ASTNodeKindAstCube,
			googlesql.ASTNodeKindAstStructConstructorWithParens:
			if childrenImplicitAliasEqual(a, ch, name) {
				return true
			}
		default:
			if exprImplicitAliasEquals(a, ch, name) {
				return true
			}
		}
	}

	return false
}

func childrenImplicitAliasEqual(a *sqlir.FlatAST, parentID uint32, name string) bool {
	for ch := a.Nodes[parentID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if exprImplicitAliasEquals(a, ch, name) {
			return true
		}
	}

	return false
}

func pipeRenameExposesColumnAST(
	a *sqlir.FlatAST,
	renameID uint32,
	prevExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	renamedAway := false
	for c := a.Nodes[renameID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstPipeRenameItem {
			continue
		}
		// ASTPipeRenameItem has old_name, new_name identifiers.
		oldNode := a.Nodes[c].FirstChild
		if oldNode == sqlir.InvalidNode {
			continue
		}
		newNode := a.Nodes[oldNode].NextSibling
		if newNode == sqlir.InvalidNode {
			continue
		}

		oldName := identValue(a, oldNode)
		newName := identValue(a, newNode)
		if strings.EqualFold(newName, name) && renameItemSourceExposes(a, renameID, oldName, prevExposes, name, q) {
			return true
		}
		if strings.EqualFold(oldName, name) {
			renamedAway = true
		}
	}

	if renamedAway {
		return false
	}

	return prevExposes
}

func renameItemSourceExposes(
	a *sqlir.FlatAST,
	renameID uint32,
	oldName string,
	prevExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if strings.EqualFold(oldName, name) {
		return prevExposes
	}

	return pipeStageIncomingExposesAST(a, renameID, oldName, q)
}

func queryExposesAST(a *sqlir.FlatAST, qID uint32, name string, q *colBindingQuery) bool {
	if a == nil || qID == sqlir.InvalidNode || name == "" {
		return false
	}

	if q == nil {
		var local colBindingQuery
		q = &local
	}

	if !q.visited.enter(qID) {
		return false
	}
	defer q.visited.leave(qID)

	exposes := false
	for c := a.Nodes[qID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		exposes = stepPipeExposesAST(a, c, exposes, name, q)
	}

	return exposes
}

func forLoopExposesAliasForRef(a *sqlir.FlatAST, cur, effectiveRef uint32, qual string) bool {
	if a.Kind(cur) == googlesql.ASTNodeKindAstForInStatement {
		bodyID := a.ChildByKind(cur, googlesql.ASTNodeKindAstStatementList)
		if bodyID == sqlir.InvalidNode || (effectiveRef != bodyID && !a.Contains(bodyID, effectiveRef)) {
			return false
		}

		varID := a.ChildByKind(cur, googlesql.ASTNodeKindAstIdentifier)

		return varID != sqlir.InvalidNode && strings.EqualFold(identValue(a, varID), qual)
	}

	varID := a.Nodes[cur].FirstChild
	if varID == sqlir.InvalidNode {
		return false
	}

	exprID := a.Nodes[varID].NextSibling
	if exprID != sqlir.InvalidNode && (effectiveRef == exprID || a.Contains(exprID, effectiveRef)) {
		return false
	}

	return strings.EqualFold(identValue(a, varID), qual)
}

func enclosingJoinOfOnClause(a *sqlir.FlatAST, scopeID, ref uint32) uint32 {
	for cur := ref; cur != sqlir.InvalidNode && cur != scopeID; cur = a.Nodes[cur].Parent {
		ck := a.Kind(cur)
		if ck == googlesql.ASTNodeKindAstOnClause {
			parent := a.Nodes[cur].Parent
			if parent != sqlir.InvalidNode && a.Kind(parent) == googlesql.ASTNodeKindAstJoin {
				return parent
			}

			return sqlir.InvalidNode
		}

		if ck == googlesql.ASTNodeKindAstSelect || ck == googlesql.ASTNodeKindAstFromQuery {
			return sqlir.InvalidNode
		}
	}

	return sqlir.InvalidNode
}

func fromSourceExposesAlias(a *sqlir.FlatAST, src fromSourceInfo, qual string, q *colBindingQuery) bool {
	if postAlias, hasModifier := postfixSchemaModifierAlias(a, src.nodeID); hasModifier {
		return postAlias != "" && strings.EqualFold(postAlias, qual)
	}

	if src.alias != "" && strings.EqualFold(src.alias, qual) {
		return true
	}

	switch src.kind {
	case fromSourceSubquery:
		if src.alias != "" {
			return false
		}

		return queryExposesAST(a, a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstQuery), qual, q)

	case fromSourceUnnest:
		return unnestSourceExposesAlias(a, src.nodeID, qual)

	default:
		return false
	}
}

func postfixSchemaModifierAlias(a *sqlir.FlatAST, nodeID uint32) (string, bool) {
	for c := a.Nodes[nodeID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstPivotClause,
			googlesql.ASTNodeKindAstUnpivotClause,
			googlesql.ASTNodeKindAstMatchRecognizeClause:
			return extractNodeAlias(a, c), true
		default:
		}
	}

	return "", false
}

func unnestSourceExposesAlias(a *sqlir.FlatAST, unnestNode uint32, qual string) bool {
	if withOffID := a.ChildByKind(unnestNode, googlesql.ASTNodeKindAstWithOffset); withOffID != sqlir.InvalidNode {
		offAlias := extractNodeAlias(a, withOffID)
		if offAlias == "" {
			offAlias = "offset"
		}

		if strings.EqualFold(offAlias, qual) {
			return true
		}
	}

	unnestExprID := unnestNode
	if a.Kind(unnestNode) != googlesql.ASTNodeKindAstUnnestExpression {
		unnestExprID = a.ChildByKind(unnestNode, googlesql.ASTNodeKindAstUnnestExpression)
	}

	if unnestExprID == sqlir.InvalidNode {
		return false
	}

	hasOuterAlias := a.ChildByKind(unnestNode, googlesql.ASTNodeKindAstAlias) != sqlir.InvalidNode
	for c := a.Nodes[unnestExprID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstExpressionWithOptAlias {
			continue
		}

		if innerAlias := extractNodeAlias(a, c); innerAlias != "" {
			if strings.EqualFold(innerAlias, qual) {
				return true
			}

			continue
		}

		if !hasOuterAlias && exprImplicitAliasEquals(a, a.Nodes[c].FirstChild, qual) {
			return true
		}
	}

	return false
}

func pipeStageResetsAliasScope(ck googlesql.ASTNodeKind) bool {
	switch ck {
	case googlesql.ASTNodeKindAstSelect,
		googlesql.ASTNodeKindAstTableClause,
		googlesql.ASTNodeKindAstSetOperation,
		googlesql.ASTNodeKindAstPipeSelect,
		googlesql.ASTNodeKindAstPipeAggregate,
		googlesql.ASTNodeKindAstPipeSetOperation,
		googlesql.ASTNodeKindAstPipeRecursiveUnion,
		googlesql.ASTNodeKindAstPipeCall,
		googlesql.ASTNodeKindAstPipePivot,
		googlesql.ASTNodeKindAstPipeUnpivot,
		googlesql.ASTNodeKindAstPipeMatchRecognize:
		return true
	default:
		return false
	}
}

func pipeStageOutputAliasMatches(a *sqlir.FlatAST, stageID uint32, qual string) bool {
	var target uint32
	switch a.Kind(stageID) {
	case googlesql.ASTNodeKindAstPipeRecursiveUnion:
		target = stageID
	case googlesql.ASTNodeKindAstPipeCall:
		target = a.ChildByKind(stageID, googlesql.ASTNodeKindAstTvf)
	case googlesql.ASTNodeKindAstPipePivot:
		target = a.ChildByKind(stageID, googlesql.ASTNodeKindAstPivotClause)
	case googlesql.ASTNodeKindAstPipeUnpivot:
		target = a.ChildByKind(stageID, googlesql.ASTNodeKindAstUnpivotClause)
	case googlesql.ASTNodeKindAstPipeMatchRecognize:
		target = a.ChildByKind(stageID, googlesql.ASTNodeKindAstMatchRecognizeClause)
	default:
		return false
	}

	return target != sqlir.InvalidNode && strings.EqualFold(extractNodeAlias(a, target), qual)
}
