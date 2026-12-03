package rules

import (
	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
)

func isSubqueryBoundaryKind(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstQuery,
		googlesql.ASTNodeKindAstSelect,
		googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstFromQuery,
		googlesql.ASTNodeKindAstSetOperation,
		googlesql.ASTNodeKindAstSubpipeline,
		googlesql.ASTNodeKindAstTableClause,
		googlesql.ASTNodeKindAstAliasedQueryExpression:
		return true
	default:
		return false
	}
}

func whereClauseHasIndependentBound(
	a *sqlir.FlatAST,
	clauseID, targetNode uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) bool {
	if a == nil || clauseID == sqlir.InvalidNode {
		return false
	}

	if targetNode == sqlir.InvalidNode || (targetNode != clauseID && !a.Contains(clauseID, targetNode)) {
		return true
	}

	pred := a.Nodes[clauseID].FirstChild

	return exprHasIndependentConjunct(a, pred, targetNode, isDirectAICall)
}

func exprHasIndependentConjunct(
	a *sqlir.FlatAST,
	exprID, targetNode uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) bool {
	if exprID == sqlir.InvalidNode {
		return false
	}

	if a.Kind(exprID) == googlesql.ASTNodeKindAstAndExpr {
		for c := a.Nodes[exprID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			if exprHasIndependentConjunct(a, c, targetNode, isDirectAICall) {
				return true
			}
		}

		return false
	}

	if exprID == targetNode || a.Contains(exprID, targetNode) {
		return false
	}

	subEnd := a.Nodes[exprID].SubtreeEnd
	for i := exprID; i < subEnd; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstSelect:
			if subqueryBlocksIndependentConjunct(a, i, isDirectAICall) {
				return false
			}
			i = a.Nodes[i].SubtreeEnd

			continue
		default:
		}

		if isDirectAICall != nil && isDirectAICall(a, i) {
			return false
		}
		i++
	}

	return true
}

func subtreeHasDirectAICall(
	a *sqlir.FlatAST,
	rootID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) bool {
	if a == nil || rootID == sqlir.InvalidNode || isDirectAICall == nil {
		return false
	}

	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < subEnd; i++ {
		if isDirectAICall(a, i) {
			return true
		}
	}

	return false
}

type nonAIBoundState struct {
	hasNonAIBound  bool
	hasUnboundedAI bool
}

func subqueryBlocksIndependentConjunct(
	a *sqlir.FlatAST,
	subqID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) bool {
	return subqueryBlocksWithVisited(a, subqID, isDirectAICall, nil)
}

func subqueryBlocksWithVisited(
	a *sqlir.FlatAST,
	subqID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) bool {
	st := subqueryNonAIBoundState(a, subqID, isDirectAICall, visited)
	if st.hasNonAIBound {
		return false
	}

	return st.hasUnboundedAI || subtreeHasDirectAICall(a, subqID, isDirectAICall)
}

func subqueryNonAIBoundState(
	a *sqlir.FlatAST,
	subqID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) nonAIBoundState {
	if a == nil || subqID == sqlir.InvalidNode {
		return nonAIBoundState{}
	}

	switch a.Kind(subqID) {
	case googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstAliasedQueryExpression:
		return subqueryNonAIBoundState(a, a.ChildByKind(subqID, googlesql.ASTNodeKindAstQuery), isDirectAICall, visited)

	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
		return queryContainerNonAIBoundState(a, subqID, isDirectAICall, visited)

	case googlesql.ASTNodeKindAstSelect:
		return selectNonAIBoundState(a, subqID, isDirectAICall, visited)

	case googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(subqID, googlesql.ASTNodeKindAstFromClause)
		if fromNodeIntroducesUnboundedAI(a, subqID, fromID, isDirectAICall, visited) {
			return nonAIBoundState{hasUnboundedAI: true}
		}

		return nonAIBoundState{}

	case googlesql.ASTNodeKindAstTableClause:
		return tableClauseNonAIBoundState(a, subqID, isDirectAICall, visited)

	case googlesql.ASTNodeKindAstPipeWhere:
		if clauseOwnerHasNonAIBound(a, subqID, isDirectAICall) {
			return nonAIBoundState{hasNonAIBound: true}
		}

		return nonAIBoundState{hasUnboundedAI: subtreeHasDirectAICall(a, subqID, isDirectAICall)}

	case googlesql.ASTNodeKindAstSetOperation:
		return setOpBranchesNonAIBoundState(a, subqID, isDirectAICall, visited)

	default:
		return nonAIBoundState{}
	}
}

func selectNonAIBoundState(
	a *sqlir.FlatAST,
	selID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) nonAIBoundState {
	if selectFromIntroducesUnboundedAI(a, selID, isDirectAICall, visited) {
		return nonAIBoundState{hasUnboundedAI: true}
	}

	if clauseOwnerHasNonAIBound(a, selID, isDirectAICall) {
		return nonAIBoundState{hasNonAIBound: true}
	}

	return nonAIBoundState{hasUnboundedAI: subtreeHasDirectAICall(a, selID, isDirectAICall)}
}

func selectFromIntroducesUnboundedAI(
	a *sqlir.FlatAST,
	selID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) bool {
	if fromID := a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause); fromID != sqlir.InvalidNode {
		return fromNodeIntroducesUnboundedAI(a, selID, fromID, isDirectAICall, visited)
	}

	return fromSourcesIntroduceUnboundedAI(a, selID, selectFromSources(a, selID), isDirectAICall, visited)
}

func tableClauseNonAIBoundState(
	a *sqlir.FlatAST,
	tcID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) nonAIBoundState {
	if tableClauseIntroducesUnboundedAI(a, tcID, isDirectAICall, visited) {
		return nonAIBoundState{hasUnboundedAI: true}
	}

	if clauseOwnerHasNonAIBound(a, tcID, isDirectAICall) {
		return nonAIBoundState{hasNonAIBound: true}
	}

	return nonAIBoundState{hasUnboundedAI: subtreeHasDirectAICall(a, tcID, isDirectAICall)}
}

func tableClauseIntroducesUnboundedAI(
	a *sqlir.FlatAST,
	tcID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) bool {
	if pathID := a.ChildByKind(tcID, googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
		parts := a.PathParts(pathID)
		if len(parts) == 1 {
			if cte, ok := a.Scope().LookupCTE(parts[0], tcID); ok && cte.QueryNode != sqlir.InvalidNode {
				return cteIntroducesUnboundedAI(a, cte.QueryNode, isDirectAICall, visited)
			}
		}

		return false
	}

	if tvfID := a.ChildByKind(tcID, googlesql.ASTNodeKindAstTvf); tvfID != sqlir.InvalidNode {
		return subtreeHasDirectAICall(a, tvfID, isDirectAICall)
	}

	return false
}

func fromNodeIntroducesUnboundedAI(
	a *sqlir.FlatAST,
	scopeID, fromOrJoinID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) bool {
	if fromOrJoinID == sqlir.InvalidNode {
		return false
	}

	return fromSourcesIntroduceUnboundedAI(a, scopeID, collectFromSources(a, fromOrJoinID), isDirectAICall, visited) ||
		joinOnClausesHaveUnboundedAI(a, fromOrJoinID, isDirectAICall, visited)
}

func joinOnClausesHaveUnboundedAI(
	a *sqlir.FlatAST,
	rootID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) bool {
	if a == nil || rootID == sqlir.InvalidNode || isDirectAICall == nil || !a.HasKind(googlesql.ASTNodeKindAstOnClause) {
		return false
	}

	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID + 1; i < subEnd; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstOnClause:
			if exprContainsUnboundedAI(a, a.Nodes[i].FirstChild, isDirectAICall, visited) {
				return true
			}
			i = a.Nodes[i].SubtreeEnd

		case googlesql.ASTNodeKindAstTablePathExpression,
			googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
			googlesql.ASTNodeKindAstUnnestExpression,
			googlesql.ASTNodeKindAstGraphTableQuery,
			googlesql.ASTNodeKindAstTvf,
			googlesql.ASTNodeKindAstUsingClause,
			googlesql.ASTNodeKindAstQuery:
			i = a.Nodes[i].SubtreeEnd

		default:
			i++
		}
	}

	return false
}

func exprContainsUnboundedAI(
	a *sqlir.FlatAST,
	exprID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) bool {
	if a == nil || exprID == sqlir.InvalidNode || isDirectAICall == nil {
		return false
	}

	subEnd := a.Nodes[exprID].SubtreeEnd
	for i := exprID; i < subEnd; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstSelect:
			if subqueryBlocksWithVisited(a, i, isDirectAICall, visited) {
				return true
			}
			i = a.Nodes[i].SubtreeEnd

		default:
			if isDirectAICall(a, i) {
				return true
			}
			i++
		}
	}

	return false
}

func fromSourcesIntroduceUnboundedAI(
	a *sqlir.FlatAST,
	scopeID uint32,
	sources []fromSourceInfo,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) bool {
	for _, src := range sources {
		if fromSourceIntroducesUnboundedAI(a, scopeID, src, isDirectAICall, visited) {
			return true
		}
	}

	return false
}

func fromSourceIntroducesUnboundedAI(
	a *sqlir.FlatAST,
	scopeID uint32,
	src fromSourceInfo,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) bool {
	switch src.kind {
	case fromSourceSubquery:
		qID := a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstQuery)
		st := subqueryNonAIBoundState(a, qID, isDirectAICall, visited)

		return st.hasUnboundedAI && !st.hasNonAIBound

	case fromSourceUnnest, fromSourceTVF, fromSourceGraph:
		return subtreeHasDirectAICall(a, src.nodeID, isDirectAICall)

	case fromSourceTable:
		if len(src.parts) != 1 {
			return false
		}
		cte, ok := a.Scope().LookupCTE(src.parts[0], scopeID)

		return ok && cte.QueryNode != sqlir.InvalidNode && cteIntroducesUnboundedAI(a, cte.QueryNode, isDirectAICall, visited)

	default:
		return false
	}
}

func cteIntroducesUnboundedAI(
	a *sqlir.FlatAST,
	queryID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) bool {
	if visited == nil {
		var local nodeVisitedSet
		visited = &local
	}

	if !visited.enter(queryID) {
		return false
	}
	defer visited.leave(queryID)

	st := subqueryNonAIBoundState(a, queryID, isDirectAICall, visited)

	return st.hasUnboundedAI && !st.hasNonAIBound
}

func queryContainerNonAIBoundState(
	a *sqlir.FlatAST,
	containerID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) nonAIBoundState {
	var st nonAIBoundState
	for c := a.Nodes[containerID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		st = stepContainerNonAIBoundState(a, c, st, isDirectAICall, visited)
	}

	return st
}

func stepContainerNonAIBoundState(
	a *sqlir.FlatAST,
	c uint32,
	st nonAIBoundState,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) nonAIBoundState {
	ck := a.Kind(c)
	switch {
	case isQueryExprKind(ck), ck == googlesql.ASTNodeKindAstSubpipeline:
		return subqueryNonAIBoundState(a, c, isDirectAICall, visited)
	case ck == googlesql.ASTNodeKindAstPipeWhere:
		if !st.hasUnboundedAI && clauseOwnerHasNonAIBound(a, c, isDirectAICall) {
			st.hasNonAIBound = true
		} else if !st.hasNonAIBound && subtreeHasDirectAICall(a, c, isDirectAICall) {
			st.hasUnboundedAI = true
		}
	case ck == googlesql.ASTNodeKindAstPipeJoin:
		joinID := a.ChildByKind(c, googlesql.ASTNodeKindAstJoin)
		if fromNodeIntroducesUnboundedAI(a, c, joinID, isDirectAICall, visited) {
			return nonAIBoundState{hasUnboundedAI: true}
		}
	case ck == googlesql.ASTNodeKindAstPipeSetOperation || ck == googlesql.ASTNodeKindAstPipeRecursiveUnion:
		if pipeSetOpBranchesHaveUnboundedAI(a, c, isDirectAICall, visited) {
			return nonAIBoundState{hasUnboundedAI: true}
		}
	case ck == googlesql.ASTNodeKindAstPipeIf:
		return pipeIfNonAIBoundState(a, c, st, isDirectAICall, visited)
	case isPipeStageKind(ck):
		if !st.hasNonAIBound && subtreeHasDirectAICall(a, c, isDirectAICall) {
			st.hasUnboundedAI = true
		}
	}

	return st
}

func pipeIfNonAIBoundState(
	a *sqlir.FlatAST,
	pipeIfID uint32,
	st nonAIBoundState,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) nonAIBoundState {
	if st.hasUnboundedAI {
		return st
	}

	hasBranch := false
	hasElse := false
	allBounded := true
	anyUnboundedAI := false

	for ch := a.Nodes[pipeIfID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		subID, isBranch, isElse, condHasAI := pipeIfChildSubpipeline(a, ch, isDirectAICall)
		if condHasAI {
			return nonAIBoundState{hasUnboundedAI: true}
		}
		if !isBranch {
			continue
		}

		hasBranch = true
		hasElse = hasElse || isElse
		bst := subqueryNonAIBoundState(a, subID, isDirectAICall, visited)
		if !bst.hasNonAIBound {
			allBounded = false
		}
		if bst.hasUnboundedAI && !bst.hasNonAIBound {
			anyUnboundedAI = true
		}
	}

	if anyUnboundedAI {
		return nonAIBoundState{hasUnboundedAI: true}
	}

	if st.hasNonAIBound || (hasBranch && hasElse && allBounded) {
		return nonAIBoundState{hasNonAIBound: true}
	}

	return nonAIBoundState{}
}

func pipeIfChildSubpipeline(
	a *sqlir.FlatAST,
	ch uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) (subID uint32, isBranch, isElse, condHasAI bool) {
	switch a.Kind(ch) {
	case googlesql.ASTNodeKindAstPipeIfCase:
		if pipeIfCaseCondHasAICall(a, ch, isDirectAICall) {
			return sqlir.InvalidNode, false, false, true
		}

		sub := a.ChildByKind(ch, googlesql.ASTNodeKindAstSubpipeline)

		return sub, sub != sqlir.InvalidNode, false, false
	case googlesql.ASTNodeKindAstSubpipeline:
		return ch, true, true, false
	default:
		return sqlir.InvalidNode, false, false, false
	}
}

func pipeIfCaseCondHasAICall(
	a *sqlir.FlatAST,
	ifCaseID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) bool {
	for ch := a.Nodes[ifCaseID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstSubpipeline && subtreeHasDirectAICall(a, ch, isDirectAICall) {
			return true
		}
	}

	return false
}

func pipeSetOpBranchesHaveUnboundedAI(
	a *sqlir.FlatAST,
	setOpID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) bool {
	for c := a.Nodes[setOpID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		ck := a.Kind(c)
		if !isQueryExprKind(ck) && ck != googlesql.ASTNodeKindAstSubpipeline {
			continue
		}
		st := subqueryNonAIBoundState(a, c, isDirectAICall, visited)
		if st.hasUnboundedAI && !st.hasNonAIBound {
			return true
		}
	}

	return false
}

func clauseOwnerHasNonAIBound(
	a *sqlir.FlatAST,
	nodeID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) bool {
	if whereID := a.ChildByKind(nodeID, googlesql.ASTNodeKindAstWhereClause); whereID != sqlir.InvalidNode {
		if whereClauseHasIndependentBound(a, whereID, whereID, isDirectAICall) {
			return true
		}
	}
	if qualID := a.ChildByKind(nodeID, googlesql.ASTNodeKindAstQualify); qualID != sqlir.InvalidNode {
		if whereClauseHasIndependentBound(a, qualID, qualID, isDirectAICall) {
			return true
		}
	}

	return false
}

func setOpBranchesNonAIBoundState(
	a *sqlir.FlatAST,
	setOpID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited *nodeVisitedSet,
) nonAIBoundState {
	hasBranch := false
	allBounded := true
	anyUnboundedAI := false
	for c := a.Nodes[setOpID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstSetOperationMetadataList, googlesql.ASTNodeKindAstHint:
			continue
		default:
		}
		hasBranch = true
		bst := subqueryNonAIBoundState(a, c, isDirectAICall, visited)
		if !bst.hasNonAIBound {
			allBounded = false
		}
		if bst.hasUnboundedAI && !bst.hasNonAIBound {
			anyUnboundedAI = true
		}
	}

	if hasBranch && allBounded {
		return nonAIBoundState{hasNonAIBound: true}
	}

	return nonAIBoundState{hasUnboundedAI: anyUnboundedAI}
}

func queryIsBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, queryID uint32, visited *nodeVisitedSet) bool {
	if a == nil || queryID == sqlir.InvalidNode {
		return false
	}

	if visited == nil {
		var local nodeVisitedSet
		visited = &local
	}

	if !visited.enter(queryID) {
		return false
	}
	defer visited.leave(queryID)

	return pipelineStateIsBounded(a, scriptTemps, queryID, sqlir.InvalidNode, sqlir.InvalidNode, visited)
}

func queryExprIsBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, exprID uint32, visited *nodeVisitedSet) bool {
	if a == nil || exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstQuery:
		return queryIsBounded(a, scriptTemps, exprID, visited)
	case googlesql.ASTNodeKindAstSelect:
		bounded, _ := selectIsBoundedForTarget(a, scriptTemps, exprID, sqlir.InvalidNode, visited)
		return bounded
	case googlesql.ASTNodeKindAstFromQuery:
		return fromQueryIsBounded(a, scriptTemps, exprID, visited)
	case googlesql.ASTNodeKindAstTableClause:
		return tableClauseIsBoundedForTarget(a, scriptTemps, exprID, sqlir.InvalidNode, visited)
	case googlesql.ASTNodeKindAstSetOperation:
		return setOperationIsBounded(a, scriptTemps, exprID, visited)
	case googlesql.ASTNodeKindAstAliasedQueryExpression:
		qID := a.ChildByKind(exprID, googlesql.ASTNodeKindAstQuery)
		return queryIsBounded(a, scriptTemps, qID, visited)
	default:
		return false
	}
}

func isQueryExprKind(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstQuery,
		googlesql.ASTNodeKindAstSelect,
		googlesql.ASTNodeKindAstFromQuery,
		googlesql.ASTNodeKindAstTableClause,
		googlesql.ASTNodeKindAstSetOperation,
		googlesql.ASTNodeKindAstAliasedQueryExpression,
		googlesql.ASTNodeKindAstGqlQuery,
		googlesql.ASTNodeKindAstGqlGraphPatternQuery,
		googlesql.ASTNodeKindAstGqlLinearOpsQuery:
		return true
	default:
		return false
	}
}

func setOperationIsBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, setOpID uint32, visited *nodeVisitedSet) bool {
	hasInput := false
	for c := a.Nodes[setOpID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstSetOperationMetadataList, googlesql.ASTNodeKindAstHint:
			continue
		default:
		}

		hasInput = true
		if !queryExprIsBounded(a, scriptTemps, c, visited) {
			return false
		}
	}

	return hasInput
}

func fromQueryIsBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, fqID uint32, visited *nodeVisitedSet) bool {
	fromID := a.ChildByKind(fqID, googlesql.ASTNodeKindAstFromClause)
	if fromID == sqlir.InvalidNode {
		return true
	}

	return fromSourcesAreBounded(a, scriptTemps, fqID, collectFromSources(a, fromID), visited)
}

func tableClauseIsBoundedForTarget(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	tcID, targetNode uint32,
	visited *nodeVisitedSet,
) bool {
	if a == nil || tcID == sqlir.InvalidNode {
		return false
	}

	whereID := a.ChildByKind(tcID, googlesql.ASTNodeKindAstWhereClause)
	if whereClauseHasIndependentBound(a, whereID, targetNode, isTargetAIScalarNode) {
		return true
	}

	pathID := a.ChildByKind(tcID, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return false
	}

	parts := a.PathParts(pathID)
	if isTempTableRef(a, scriptTemps, parts) {
		return true
	}

	if len(parts) == 1 {
		if cte, ok := a.Scope().LookupCTE(parts[0], tcID); ok && cte.QueryNode != sqlir.InvalidNode {
			return queryIsBounded(a, scriptTemps, cte.QueryNode, visited)
		}
	}

	return false
}

func selectIsBoundedForTarget(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	selID, targetNode uint32,
	visited *nodeVisitedSet,
) (locallyBounded, hasSources bool) {
	if a == nil || selID == sqlir.InvalidNode {
		return false, false
	}

	if parent := a.Nodes[selID].Parent; parent != sqlir.InvalidNode && isPipeStageNode(a, parent) {
		return pipeStageIsBoundedForTarget(a, scriptTemps, parent, targetNode, visited), true
	}

	sources := selectFromSources(a, selID)
	if len(sources) == 0 {
		return true, false
	}

	if fromSourcesAreBounded(a, scriptTemps, selID, sources, visited) || enclosingQueryHasDirectLimit(a, selID) {
		return true, true
	}

	whereID := a.ChildByKind(selID, googlesql.ASTNodeKindAstWhereClause)
	if whereClauseHasIndependentBound(a, whereID, targetNode, isTargetAIScalarNode) {
		return true, true
	}

	inWhere := whereID != sqlir.InvalidNode && targetNode != sqlir.InvalidNode && (targetNode == whereID || a.Contains(whereID, targetNode))
	if !inWhere {
		qualID := a.ChildByKind(selID, googlesql.ASTNodeKindAstQualify)
		if whereClauseHasIndependentBound(a, qualID, targetNode, isTargetAIScalarNode) {
			return true, true
		}
	}

	return false, true
}

func enclosingQueryHasDirectLimit(a *sqlir.FlatAST, exprID uint32) bool {
	cur := exprID
	for cur != sqlir.InvalidNode {
		parent := a.Nodes[cur].Parent
		if parent == sqlir.InvalidNode || a.Kind(parent) != googlesql.ASTNodeKindAstQuery {
			return false
		}

		if a.ChildByKind(parent, googlesql.ASTNodeKindAstLimitOffset) != sqlir.InvalidNode ||
			immediatePipeLimitFollows(a, parent, cur) {
			return true
		}

		if queryHasPipeOperator(a, parent) {
			return false
		}

		cur = parent
	}

	return false
}

func immediatePipeLimitFollows(a *sqlir.FlatAST, queryID, exprID uint32) bool {
	if a == nil || queryID == sqlir.InvalidNode || exprID == sqlir.InvalidNode {
		return false
	}

	for sib := a.Nodes[exprID].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
		sk := a.Kind(sib)
		switch sk {
		case googlesql.ASTNodeKindAstOrderBy, googlesql.ASTNodeKindAstLockMode:
			continue
		case googlesql.ASTNodeKindAstLimitOffset, googlesql.ASTNodeKindAstPipeLimitOffset:
			return true
		default:
			if isPipeStageKind(sk) || sk == googlesql.ASTNodeKindAstSubpipeline {
				return false
			}
		}
	}

	return false
}

func queryHasPipeOperator(a *sqlir.FlatAST, queryID uint32) bool {
	for c := a.Nodes[queryID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		ck := a.Kind(c)
		if isPipeStageKind(ck) || ck == googlesql.ASTNodeKindAstSubpipeline {
			return true
		}
	}

	return false
}

func pipeStageIsBoundedForTarget(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	stageID, targetNode uint32,
	visited *nodeVisitedSet,
) bool {
	if a == nil || stageID == sqlir.InvalidNode {
		return false
	}

	container := a.Nodes[stageID].Parent
	if container == sqlir.InvalidNode {
		return false
	}

	return pipelineStateIsBounded(a, scriptTemps, container, stageID, targetNode, visited)
}

func pipelineStateIsBounded(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	containerID, stopBeforeStageID, targetInStopStage uint32,
	visited *nodeVisitedSet,
) bool {
	if a == nil || containerID == sqlir.InvalidNode {
		return false
	}

	bounded := false
	if a.Kind(containerID) == googlesql.ASTNodeKindAstSubpipeline {
		bounded = subpipelineInitialBounded(a, scriptTemps, containerID, visited)
	}

	for c := a.Nodes[containerID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if c == stopBeforeStageID {
			return stageEntryBoundedness(a, scriptTemps, c, targetInStopStage, bounded, visited)
		}

		ck := a.Kind(c)
		switch {
		case ck == googlesql.ASTNodeKindAstLimitOffset:
			bounded = true
		case isQueryExprKind(ck):
			bounded = queryExprIsBounded(a, scriptTemps, c, visited)
		case isPipeStageKind(ck):
			bounded = stepPipeBoundedness(a, scriptTemps, c, bounded, visited)
		case ck == googlesql.ASTNodeKindAstSubpipeline && stopBeforeStageID == sqlir.InvalidNode:
			bounded = pipelineStateIsBounded(a, scriptTemps, c, sqlir.InvalidNode, sqlir.InvalidNode, visited)
		}
	}

	return bounded
}

func subpipelineInitialBounded(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	subID uint32,
	visited *nodeVisitedSet,
) bool {
	targetStage := subpipelineParentTargetStage(a, subID)
	if targetStage == sqlir.InvalidNode {
		return false
	}

	return pipeStageIsBoundedForTarget(a, scriptTemps, targetStage, sqlir.InvalidNode, visited)
}

func stageEntryBoundedness(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	stageID, targetInStopStage uint32,
	prevBounded bool,
	visited *nodeVisitedSet,
) bool {
	switch a.Kind(stageID) {
	case googlesql.ASTNodeKindAstPipeWhere:
		if prevBounded {
			return true
		}
		whereID := a.ChildByKind(stageID, googlesql.ASTNodeKindAstWhereClause)

		return whereClauseHasIndependentBound(a, whereID, targetInStopStage, isTargetAIScalarNode)

	case googlesql.ASTNodeKindAstPipeJoin:
		return prevBounded && joinNodeRHSIsBounded(a, scriptTemps, a.ChildByKind(stageID, googlesql.ASTNodeKindAstJoin), visited)

	case googlesql.ASTNodeKindAstPipeSetOperation:
		return prevBounded && pipeSetOpInputsAreBounded(a, scriptTemps, stageID, visited)

	case googlesql.ASTNodeKindAstPipeRecursiveUnion:
		return prevBounded && pipeRecursiveUnionInputsAreBounded(a, scriptTemps, stageID, prevBounded, visited)

	default:
		return prevBounded
	}
}

func stepPipeBoundedness(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	stageID uint32,
	prevBounded bool,
	visited *nodeVisitedSet,
) bool {
	switch a.Kind(stageID) {
	case googlesql.ASTNodeKindAstPipeWhere, googlesql.ASTNodeKindAstPipeLimitOffset:
		return true
	case googlesql.ASTNodeKindAstPipeJoin:
		return prevBounded && joinNodeRHSIsBounded(a, scriptTemps, a.ChildByKind(stageID, googlesql.ASTNodeKindAstJoin), visited)
	case googlesql.ASTNodeKindAstPipeSetOperation:
		return prevBounded && pipeSetOpInputsAreBounded(a, scriptTemps, stageID, visited)
	case googlesql.ASTNodeKindAstPipeRecursiveUnion:
		return prevBounded && pipeRecursiveUnionInputsAreBounded(a, scriptTemps, stageID, prevBounded, visited)
	case googlesql.ASTNodeKindAstPipeIf:
		return stepPipeIfBoundedness(a, scriptTemps, stageID, prevBounded, visited)
	default:
		return prevBounded
	}
}

func stepPipeIfBoundedness(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	pipeIfID uint32,
	prevBounded bool,
	visited *nodeVisitedSet,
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
			if !stepSubpipelineBoundedness(a, scriptTemps, subID, prevBounded, visited) {
				return false
			}
		case googlesql.ASTNodeKindAstSubpipeline:
			hasElse = true
			hasBranch = true
			if !stepSubpipelineBoundedness(a, scriptTemps, ch, prevBounded, visited) {
				return false
			}
		default:
		}
	}

	if !hasBranch {
		return prevBounded
	}

	return hasElse || prevBounded
}

func stepSubpipelineBoundedness(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	subID uint32,
	bounded bool,
	visited *nodeVisitedSet,
) bool {
	for c := a.Nodes[subID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		ck := a.Kind(c)
		switch {
		case ck == googlesql.ASTNodeKindAstLimitOffset:
			bounded = true
		case isQueryExprKind(ck):
			bounded = queryExprIsBounded(a, scriptTemps, c, visited)
		case isPipeStageKind(ck):
			bounded = stepPipeBoundedness(a, scriptTemps, c, bounded, visited)
		case ck == googlesql.ASTNodeKindAstSubpipeline:
			bounded = stepSubpipelineBoundedness(a, scriptTemps, c, bounded, visited)
		}
	}

	return bounded
}

func joinNodeRHSIsBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, joinID uint32, visited *nodeVisitedSet) bool {
	if joinID == sqlir.InvalidNode {
		return false
	}

	sources := collectFromSources(a, joinID)

	return len(sources) > 0 && fromSourcesAreBounded(a, scriptTemps, joinID, sources, visited)
}

func pipeSetOpInputsAreBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, setOpID uint32, visited *nodeVisitedSet) bool {
	for c := a.Nodes[setOpID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if isQueryExprKind(a.Kind(c)) && !queryExprIsBounded(a, scriptTemps, c, visited) {
			return false
		}
	}

	return true
}

func pipeRecursiveUnionInputsAreBounded(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	recID uint32,
	prevBounded bool,
	visited *nodeVisitedSet,
) bool {
	for c := a.Nodes[recID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		ck := a.Kind(c)
		switch {
		case isQueryExprKind(ck):
			if !queryExprIsBounded(a, scriptTemps, c, visited) {
				return false
			}
		case ck == googlesql.ASTNodeKindAstSubpipeline:
			if !stepSubpipelineBoundedness(a, scriptTemps, c, prevBounded, visited) {
				return false
			}
		}
	}

	return true
}

func fromSourcesAreBounded(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	scopeID uint32,
	sources []fromSourceInfo,
	visited *nodeVisitedSet,
) bool {
	for _, src := range sources {
		if !fromSourceIsBounded(a, scriptTemps, scopeID, src, visited) {
			return false
		}
	}

	return true
}

func fromSourceIsBounded(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	scopeID uint32,
	src fromSourceInfo,
	visited *nodeVisitedSet,
) bool {
	switch src.kind {
	case fromSourceUnnest:
		return true
	case fromSourceSubquery:
		return queryIsBounded(a, scriptTemps, a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstQuery), visited)
	case fromSourceTable:
		if isTempTableRef(a, scriptTemps, src.parts) {
			return true
		}

		if len(src.parts) != 1 {
			return false
		}

		cte, ok := a.Scope().LookupCTE(src.parts[0], scopeID)

		return ok && cte.QueryNode != sqlir.InvalidNode && queryIsBounded(a, scriptTemps, cte.QueryNode, visited)
	default:
		return false
	}
}
