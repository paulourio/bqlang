package rules

import (
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

func bqMLRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code:           "BQM001",
			RequiredTokens: syntax.MaskHasModel | syntax.MaskHasML,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstTransformClause},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQM001Node(ctx, nodeIdx)
			},
		},
		{
			Code:      "BQM002",
			CheckStmt: checkBQM002,
		},
	}
}

// --- BQM001: ML scaler/encoder missing OVER () in TRANSFORM ---

func checkBQM001Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	subEnd := a.Nodes[nodeIdx].SubtreeEnd
	for i := nodeIdx + 1; i < subEnd; i++ {
		if a.Kind(i) != googlesql.ASTNodeKindAstFunctionCall {
			continue
		}

		parent := a.Nodes[i].Parent
		if parent != sqlir.InvalidNode &&
			a.Kind(parent) == googlesql.ASTNodeKindAstAnalyticFunctionCall &&
			a.Nodes[parent].FirstChild == i {
			continue
		}

		fnName, _ := functionCallNameAndArgs(a, i)
		if !isWindowedMLTransformCall(fnName) {
			continue
		}

		sp := nodeSpan(a, i)
		overText := " " + formatter.FormatKeyword("OVER", ctx.PrintOpts) + " ()"

		ctx.Report(Finding{
			Code:    "BQM001",
			Span:    sp,
			Message: fnName + " inside CREATE MODEL ... TRANSFORM requires an analytic OVER () window specification",
			Fixes: []FixSpec{
				{
					Description:   "Insert OVER () window specification",
					Applicability: ApplicabilitySafe,
					Edits: []EditSpec{
						{
							Start:   sp.End,
							End:     sp.End,
							NewText: overText,
						},
					},
				},
			},
		})
	}
}

func isWindowedMLTransformCall(upperFullName string) bool {
	switch upperFullName {
	case "ML.STANDARD_SCALER",
		"ML.MIN_MAX_SCALER",
		"ML.MAX_ABS_SCALER",
		"ML.ROBUST_SCALER",
		"ML.QUANTILE_BUCKETIZE",
		"ML.ONE_HOT_ENCODER",
		"ML.LABEL_ENCODER",
		"ML.MULTI_HOT_ENCODER",
		"ML.IMPUTER",
		"ML.TF_IDF",
		"ML.BAG_OF_WORDS":
		return true
	default:
		return false
	}
}

// --- BQM002: Unbounded AI/ML inference (TierHybrid) ---

func checkBQM002(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if !a.TriggerMask.HasAny(syntax.MaskHasAI | syntax.MaskHasML) {
		return
	}

	hasFn := a.HasKind(googlesql.ASTNodeKindAstFunctionCall)
	hasTVF := a.HasKind(googlesql.ASTNodeKindAstTvf)
	if !hasFn && !hasTVF {
		return
	}

	for i := range a.Nodes {
		id := uint32(i)
		switch a.Kind(id) {
		case googlesql.ASTNodeKindAstFunctionCall:
			checkBQM002FuncCall(ctx, a, id)
		case googlesql.ASTNodeKindAstTvf:
			checkBQM002TVF(ctx, a, id)
		default:
		}
	}
}

func checkBQM002FuncCall(ctx *StmtContext, a *sqlir.FlatAST, id uint32) {
	if enclosingTempCreateTable(a, id) {
		return
	}

	fnName, _ := functionCallNameAndArgs(a, id)
	if !isTargetAIScalarInference(fnName) || scalarInferenceIsBoundedAST(a, ctx.ScriptTempTables, id) || inferenceSuppressedByResolved(ctx, id) {
		return
	}

	ctx.Report(Finding{
		Code:    "BQM002",
		Span:    nodeSpan(a, id),
		Message: fnName + " is invoked over an unfiltered table; add a WHERE, QUALIFY, or LIMIT bound (or materialize a filtered temp table) to prevent unbounded inference spend",
	})
}

func checkBQM002TVF(ctx *StmtContext, a *sqlir.FlatAST, id uint32) {
	if enclosingTempCreateTable(a, id) {
		return
	}

	tvfName := tvfCallName(a, id)
	if !isTargetAITVFInference(tvfName) || tvfInferenceIsBoundedAST(a, ctx.ScriptTempTables, id) || inferenceSuppressedByResolved(ctx, id) {
		return
	}

	ctx.Report(Finding{
		Code:    "BQM002",
		Span:    nodeSpan(a, id),
		Message: tvfName + " is invoked over an unfiltered table input; filter the input query or table with WHERE or LIMIT to prevent unbounded inference spend",
	})
}

func isTargetAIScalarInference(upperFullName string) bool {
	switch upperFullName {
	case "AI.GENERATE",
		"AI.GENERATE_BOOL",
		"AI.GENERATE_INT",
		"AI.GENERATE_DOUBLE",
		"AI.EMBED":
		return true
	default:
		return false
	}
}

func isTargetAIScalarNode(a *sqlir.FlatAST, nodeID uint32) bool {
	if a == nil || a.Kind(nodeID) != googlesql.ASTNodeKindAstFunctionCall {
		return false
	}

	fnName, _ := functionCallNameAndArgs(a, nodeID)

	return isTargetAIScalarInference(fnName)
}

func isTargetAITVFInference(upperFullName string) bool {
	switch upperFullName {
	case "AI.GENERATE_TEXT",
		"AI.GENERATE_EMBEDDING",
		"AI.GENERATE_TABLE",
		"ML.GENERATE_TEXT",
		"ML.GENERATE_EMBEDDING":
		return true
	default:
		return false
	}
}

func tvfCallName(a *sqlir.FlatAST, tvfID uint32) string {
	first := a.Nodes[tvfID].FirstChild
	if first == sqlir.InvalidNode {
		return ""
	}

	switch a.Kind(first) {
	case googlesql.ASTNodeKindAstPathExpression:
		return strings.ToUpper(strings.Join(a.PathParts(first), "."))
	case googlesql.ASTNodeKindAstIdentifier:
		return strings.ToUpper(identValue(a, first))
	default:
		return ""
	}
}

func scalarInferenceIsBoundedAST(a *sqlir.FlatAST, scriptTemps map[string]struct{}, fnID uint32) bool {
	targetInScope := fnID
	prev := fnID
	for cur := a.Nodes[fnID].Parent; cur != sqlir.InvalidNode; {
		nextCur, nextPrev, nextTarget, done, bounded := stepScalarInferenceScope(a, scriptTemps, cur, prev, targetInScope)
		if done {
			return bounded
		}

		cur, prev, targetInScope = nextCur, nextPrev, nextTarget
	}

	return true
}

func stepScalarInferenceScope(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	cur, prev, targetInScope uint32,
) (nextCur, nextPrev, nextTarget uint32, done, bounded bool) {
	kind := a.Kind(cur)
	switch {
	case kind == googlesql.ASTNodeKindAstSelect:
		if parent := a.Nodes[cur].Parent; parent != sqlir.InvalidNode && isPipeStageNode(a, parent) {
			return parent, cur, targetInScope, false, false
		}

		localBounded, hasSources := selectIsBoundedForTarget(a, scriptTemps, cur, targetInScope, nil)
		if hasSources && !localBounded {
			return 0, 0, 0, true, false
		}

		return advanceOrFinishCorrelatedScope(a, cur, targetInScope)

	case kind == googlesql.ASTNodeKindAstFromQuery:
		if !fromQueryIsBounded(a, scriptTemps, cur, nil) {
			return 0, 0, 0, true, false
		}

		return advanceOrFinishCorrelatedScope(a, cur, targetInScope)

	case kind == googlesql.ASTNodeKindAstTableClause:
		if !tableClauseIsBoundedForTarget(a, scriptTemps, cur, targetInScope, nil) {
			return 0, 0, 0, true, false
		}

		return advanceOrFinishCorrelatedScope(a, cur, targetInScope)

	case isPipeStageNode(a, cur):
		if !pipeStageIsBoundedForTarget(a, scriptTemps, cur, targetInScope, nil) {
			return 0, 0, 0, true, false
		}

		return advanceOrFinishCorrelatedScope(a, cur, targetInScope)

	case kind == googlesql.ASTNodeKindAstTableSubquery:
		return stepScalarTableSubquery(a, cur)

	case kind == googlesql.ASTNodeKindAstDeleteStatement,
		kind == googlesql.ASTNodeKindAstTruncateStatement,
		kind == googlesql.ASTNodeKindAstUpdateStatement:
		if p := a.Nodes[cur].Parent; p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstUpdateItem {
			return p, cur, targetInScope, false, false
		}

		if dmlStatementIsBoundedForTarget(a, scriptTemps, cur, targetInScope) {
			return 0, 0, 0, true, true
		}

		return 0, 0, 0, true, false

	case kind == googlesql.ASTNodeKindAstMergeStatement:
		if mergeStatementIsBoundedForTarget(a, scriptTemps, cur, prev, targetInScope) {
			return 0, 0, 0, true, true
		}

		return 0, 0, 0, true, false

	case isScalarWalkBoundaryKind(kind):
		return 0, 0, 0, true, true

	case kind == googlesql.ASTNodeKindAstExpressionSubquery,
		kind == googlesql.ASTNodeKindAstInExpression,
		kind == googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
		return stepScalarInferenceSubquery(a, cur, prev, targetInScope)
	}

	return a.Nodes[cur].Parent, cur, targetInScope, false, false
}

func dmlStatementIsBoundedForTarget(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	stmtID, targetInScope uint32,
) bool {
	if dmlTargetIsBoundedTemp(a, scriptTemps, stmtID) {
		return true
	}

	whereID := dmlWhereExpr(a, stmtID)

	return exprHasIndependentConjunct(a, whereID, targetInScope, isTargetAIScalarNode)
}

func dmlTargetIsBoundedTemp(a *sqlir.FlatAST, scriptTemps map[string]struct{}, stmtID uint32) bool {
	targetPath := a.Nodes[stmtID].FirstChild
	if targetPath == sqlir.InvalidNode || a.Kind(targetPath) != googlesql.ASTNodeKindAstPathExpression {
		return false
	}

	if !isTempTableRef(a, scriptTemps, a.PathParts(targetPath)) {
		return false
	}

	if a.Kind(stmtID) == googlesql.ASTNodeKindAstUpdateStatement {
		if fromID := a.ChildByKind(stmtID, googlesql.ASTNodeKindAstFromClause); fromID != sqlir.InvalidNode {
			return fromSourcesAreBounded(a, scriptTemps, stmtID, collectFromSources(a, fromID), nil)
		}
	}

	return true
}

func mergeStatementIsBoundedForTarget(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	mergeID, prev, targetInScope uint32,
) bool {
	mergeCondID := mergeConditionExpr(a, mergeID)
	whenList := a.ChildByKind(mergeID, googlesql.ASTNodeKindAstMergeWhenClauseList)

	if whenList != sqlir.InvalidNode && (prev == whenList || a.Contains(whenList, prev)) {
		whenID := findDirectChildContaining(a, whenList, targetInScope)
		if whenID != sqlir.InvalidNode && a.Kind(whenID) == googlesql.ASTNodeKindAstMergeWhenClause {
			if bounded, decided := mergeWhenClauseIsBoundedForTarget(a, scriptTemps, mergeID, whenID, targetInScope); decided {
				return bounded
			}
		}
	}

	if mergeTargetAndSourceAreBounded(a, scriptTemps, mergeID) {
		return true
	}

	return exprHasIndependentConjunct(a, mergeCondID, targetInScope, isTargetAIScalarNode)
}

func mergeWhenClauseIsBoundedForTarget(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	mergeID, whenID, targetInScope uint32,
) (bounded, decided bool) {
	payload := a.Payload(whenID)
	searchCondID := mergeWhenSearchConditionExpr(a, whenID)
	if strings.Contains(payload, "NOT_MATCHED_BY_SOURCE") || strings.Contains(payload, "NOT MATCHED BY SOURCE") {
		if mergeTargetIsTemp(a, scriptTemps, mergeID) {
			return true, true
		}

		return exprHasIndependentConjunct(a, searchCondID, targetInScope, isTargetAIScalarNode), true
	}

	if strings.Contains(payload, "NOT_MATCHED_BY_TARGET") || strings.Contains(payload, "NOT MATCHED BY TARGET") {
		if mergeSourceIsBounded(a, scriptTemps, mergeID, mergeSourceNode(a, mergeID)) {
			return true, true
		}

		return exprHasIndependentConjunct(a, searchCondID, targetInScope, isTargetAIScalarNode), true
	}

	if exprHasIndependentConjunct(a, searchCondID, targetInScope, isTargetAIScalarNode) {
		return true, true
	}

	return false, false
}

func findDirectChildContaining(a *sqlir.FlatAST, parent, target uint32) uint32 {
	if a == nil || parent == sqlir.InvalidNode || target == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	for c := a.Nodes[parent].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if c == target || a.Contains(c, target) {
			return c
		}
	}

	return sqlir.InvalidNode
}

func mergeTargetIsTemp(a *sqlir.FlatAST, scriptTemps map[string]struct{}, mergeID uint32) bool {
	targetPath := a.Nodes[mergeID].FirstChild
	if targetPath == sqlir.InvalidNode || a.Kind(targetPath) != googlesql.ASTNodeKindAstPathExpression {
		return false
	}

	return isTempTableRef(a, scriptTemps, a.PathParts(targetPath))
}

func mergeTargetAndSourceAreBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, mergeID uint32) bool {
	if !mergeTargetIsTemp(a, scriptTemps, mergeID) {
		return false
	}

	srcID := mergeSourceNode(a, mergeID)

	return mergeSourceIsBounded(a, scriptTemps, mergeID, srcID)
}

func mergeSourceNode(a *sqlir.FlatAST, mergeID uint32) uint32 {
	first := a.Nodes[mergeID].FirstChild
	if first == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	c := a.Nodes[first].NextSibling
	if c != sqlir.InvalidNode && a.Kind(c) == googlesql.ASTNodeKindAstAlias {
		c = a.Nodes[c].NextSibling
	}

	return c
}

func mergeSourceIsBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, mergeID, srcID uint32) bool {
	if srcID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(srcID) {
	case googlesql.ASTNodeKindAstUnnestExpression,
		googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset:
		return true
	case googlesql.ASTNodeKindAstTableSubquery:
		return queryIsBounded(a, scriptTemps, a.ChildByKind(srcID, googlesql.ASTNodeKindAstQuery), nil)
	case googlesql.ASTNodeKindAstTablePathExpression:
		if a.ChildByKind(srcID, googlesql.ASTNodeKindAstUnnestExpression) != sqlir.InvalidNode {
			return true
		}

		pathID := a.ChildByKind(srcID, googlesql.ASTNodeKindAstPathExpression)
		if pathID == sqlir.InvalidNode {
			return false
		}

		parts := a.PathParts(pathID)
		if isTempTableRef(a, scriptTemps, parts) {
			return true
		}

		if len(parts) == 1 {
			if cte, ok := a.Scope().LookupCTE(parts[0], mergeID); ok && cte.QueryNode != sqlir.InvalidNode {
				return queryIsBounded(a, scriptTemps, cte.QueryNode, nil)
			}
		}

		return false
	default:
		return false
	}
}

func stepScalarInferenceSubquery(
	a *sqlir.FlatAST,
	cur, prev, targetInScope uint32,
) (nextCur, nextPrev, nextTarget uint32, done, bounded bool) {
	qID := a.ChildByKind(cur, googlesql.ASTNodeKindAstQuery)
	if a.Kind(cur) == googlesql.ASTNodeKindAstExpressionSubquery {
		if qID == sqlir.InvalidNode || !subqueryIsCorrelatedAST(a, qID) {
			return 0, 0, 0, true, true
		}

		return a.Nodes[cur].Parent, cur, cur, false, false
	}

	if qID != sqlir.InvalidNode && (prev == qID || a.Contains(qID, prev)) {
		if !subqueryIsCorrelatedAST(a, qID) {
			return 0, 0, 0, true, true
		}
		targetInScope = cur
	}

	return a.Nodes[cur].Parent, cur, targetInScope, false, false
}

func advanceOrFinishCorrelatedScope(
	a *sqlir.FlatAST,
	cur, targetInScope uint32,
) (nextCur, nextPrev, nextTarget uint32, done, bounded bool) {
	if wrapperID, qID, ok := enclosingSubqueryWrapper(a, cur); ok && subqueryIsCorrelatedAST(a, qID) {
		return a.Nodes[wrapperID].Parent, wrapperID, wrapperID, false, false
	}

	_ = targetInScope

	return 0, 0, 0, true, true
}

func stepScalarTableSubquery(
	a *sqlir.FlatAST,
	cur uint32,
) (nextCur, nextPrev, nextTarget uint32, done, bounded bool) {
	qID := a.ChildByKind(cur, googlesql.ASTNodeKindAstQuery)
	if qID != sqlir.InvalidNode && subqueryIsCorrelatedAST(a, qID) && hasEnclosingSubqueryWrapper(a, cur) {
		return a.Nodes[cur].Parent, cur, cur, false, false
	}

	return 0, 0, 0, true, true
}

func isScalarWalkBoundaryKind(kind googlesql.ASTNodeKind) bool {
	switch kind {
	case googlesql.ASTNodeKindAstWithClauseEntry,
		googlesql.ASTNodeKindAstAliasedQuery,
		googlesql.ASTNodeKindAstQueryStatement,
		googlesql.ASTNodeKindAstSubpipelineStatement:
		return true
	default:
		return false
	}
}

func tvfInferenceIsBoundedAST(a *sqlir.FlatAST, scriptTemps map[string]struct{}, tvfID uint32) bool {
	if parent := a.Nodes[tvfID].Parent; parent != sqlir.InvalidNode &&
		a.Kind(parent) == googlesql.ASTNodeKindAstPipeCall &&
		!pipeStageIsBoundedForTarget(a, scriptTemps, parent, tvfID, nil) {
		return false
	}

	for c := a.Nodes[tvfID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstTvfArgument {
			continue
		}

		for arg := a.Nodes[c].FirstChild; arg != sqlir.InvalidNode; arg = a.Nodes[arg].NextSibling {
			if !tvfArgNodeIsBounded(a, scriptTemps, arg) {
				return false
			}
		}
	}

	if wrapperID, qID, ok := enclosingSubqueryWrapper(a, tvfID); ok && subqueryIsCorrelatedAST(a, qID) {
		return scalarInferenceIsBoundedAST(a, scriptTemps, wrapperID)
	}

	return true
}

func tvfArgNodeIsBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, arg uint32) bool {
	switch a.Kind(arg) {
	case googlesql.ASTNodeKindAstTableClause:
		return tableClauseIsBoundedForTarget(a, scriptTemps, arg, sqlir.InvalidNode, nil)

	case googlesql.ASTNodeKindAstTableSubquery:
		qID := a.ChildByKind(arg, googlesql.ASTNodeKindAstQuery)

		return queryIsBounded(a, scriptTemps, qID, nil)

	case googlesql.ASTNodeKindAstExpressionSubquery:
		if qID := a.ChildByKind(arg, googlesql.ASTNodeKindAstQuery); qID != sqlir.InvalidNode {
			if tc := a.ChildByKind(qID, googlesql.ASTNodeKindAstTableClause); tc != sqlir.InvalidNode {
				return tableClauseIsBoundedForTarget(a, scriptTemps, tc, sqlir.InvalidNode, nil)
			}

			return queryIsBounded(a, scriptTemps, qID, nil)
		}

		return true

	case googlesql.ASTNodeKindAstQuery:
		return queryIsBounded(a, scriptTemps, arg, nil)

	case googlesql.ASTNodeKindAstNamedArgument:
		for nc := a.Nodes[arg].FirstChild; nc != sqlir.InvalidNode; nc = a.Nodes[nc].NextSibling {
			if !tvfArgNodeIsBounded(a, scriptTemps, nc) {
				return false
			}
		}

		return true

	default:
		return true
	}
}

func findInferenceScopeSpan(a *sqlir.FlatAST, nodeID uint32) sqlir.FlatASTNode {
	span := findEnclosingStmtOrQuerySpan(a, nodeID)
	cur := nodeID
	for cur != sqlir.InvalidNode {
		wrapperID, qID, ok := enclosingSubqueryWrapper(a, cur)
		if !ok || !subqueryIsCorrelatedAST(a, qID) {
			break
		}

		span = findEnclosingStmtOrQuerySpan(a, wrapperID)
		cur = wrapperID
	}

	return span
}

func inferenceSuppressedByResolved(ctx *StmtContext, nodeID uint32) bool {
	if len(ctx.Resolved) == 0 {
		return false
	}

	scopeNode := findInferenceScopeSpan(ctx.FlatAST, nodeID)
	for _, fr := range ctx.Resolved {
		if fr != nil && resolvedScopeScansAreBounded(ctx, fr, scopeNode) {
			return true
		}
	}

	return false
}

func resolvedScopeScansAreBounded(ctx *StmtContext, fr *sqlir.FlatResolved, scopeNode sqlir.FlatASTNode) bool {
	if fr == nil || len(fr.TableScans) == 0 {
		return false
	}

	_, states := ctx.ScanTargets(fr)
	relevant := 0
	for _, sc := range fr.TableScans {
		if !sc.IsDataReadScan() {
			continue
		}
		if sc.HasResolvedSpan && (sc.Start < scopeNode.Start || sc.End > scopeNode.End) {
			continue
		}

		relevant++
		st := states[sc.ScanID]
		if !sc.IsTemp && !sc.PartitionSargable && (st == nil || !st.PartSargable) {
			return false
		}
	}

	return relevant > 0
}
