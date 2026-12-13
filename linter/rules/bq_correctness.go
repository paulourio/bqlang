package rules

import (
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

func bqCorrectnessRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code:           "BQC001",
			RequiredTokens: syntax.MaskHasNotIn,
			CheckStmt:      checkBQC001,
		},
		{
			Code:           "BQC002",
			RequiredTokens: syntax.MaskHasUnnest | syntax.MaskHasComma,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstJoin},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQC002Node(ctx, nodeIdx)
			},
		},
		{
			Code:           "BQC003",
			RequiredTokens: syntax.MaskHasMerge,
			CheckStmt:      checkBQC003,
		},
		{
			Code:           "BQC004",
			RequiredTokens: syntax.MaskHasRollback,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstRollbackStatement},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQC004Node(ctx, nodeIdx)
			},
		},
		{
			Code:           "BQC010",
			RequiredTokens: syntax.MaskHasNotIn | syntax.MaskHasNull,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstInExpression},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQC010Node(ctx, nodeIdx)
			},
		},
	}
}

// --- BQC001: NOT IN nullable subquery (TierHybrid) ---

func checkBQC001(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil || !ctx.FlatAST.HasKind(googlesql.ASTNodeKindAstInExpression) {
		return
	}

	a := ctx.FlatAST
	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) != googlesql.ASTNodeKindAstInExpression {
			continue
		}

		if (a.Nodes[id].Flags & sqlir.FlagIsNot) == 0 {
			continue
		}

		queryID := a.ChildByKind(id, googlesql.ASTNodeKindAstQuery)
		if queryID == sqlir.InvalidNode {
			continue
		}

		if isNotInSubquerySafeAST(a, queryID) {
			continue
		}

		// TierHybrid monotonicity: resolved mode may only suppress if output column is non-nullable.
		if isNotInSubqueryNonNullableResolved(a, ctx.Resolved, id, queryID) {
			continue
		}

		var fixes []FixSpec
		if fx, ok := buildNotInToNotExistsFix(ctx, id, queryID); ok {
			fixes = []FixSpec{fx}
		}

		ctx.Report(Finding{
			Code:    "BQC001",
			Span:    nodeSpan(a, id),
			Message: "NOT IN with a nullable subquery evaluates to UNKNOWN and returns zero rows if any subquery value is NULL; use NOT EXISTS or filter IS NOT NULL",
			Fixes:   fixes,
		})
	}
}

func selectColumnExpr(a *sqlir.FlatAST, colID uint32) uint32 {
	for c := a.Nodes[colID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		ck := a.Kind(c)
		if ck != googlesql.ASTNodeKindAstAlias && ck != googlesql.ASTNodeKindAstGroupingItemOrder {
			return c
		}
	}

	return sqlir.InvalidNode
}

func columnRefParts(a *sqlir.FlatAST, exprID uint32) ([]string, bool) {
	if a == nil || exprID == sqlir.InvalidNode {
		return nil, false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstIdentifier:
		if v := identValue(a, exprID); v != "" {
			return []string{v}, true
		}
	case googlesql.ASTNodeKindAstPathExpression:
		if parts := splitQualifiedParts(a.PathParts(exprID)); len(parts) > 0 {
			return parts, true
		}
	case googlesql.ASTNodeKindAstDotIdentifier:
		base := a.Nodes[exprID].FirstChild
		if base == sqlir.InvalidNode {
			return nil, false
		}

		field := a.Nodes[base].NextSibling
		if field == sqlir.InvalidNode || a.Kind(field) != googlesql.ASTNodeKindAstIdentifier {
			return nil, false
		}

		baseParts, ok := columnRefParts(a, base)
		if !ok {
			return nil, false
		}

		if fName := identValue(a, field); fName != "" {
			return append(baseParts, fName), true
		}
	default:
	}

	return nil, false
}

func isNotInSubqueryNonNullableResolved(a *sqlir.FlatAST, resolved []*sqlir.FlatResolved, inNodeID, queryID uint32) bool {
	if len(resolved) == 0 || a == nil ||
		int(inNodeID) >= len(a.Nodes) || int(queryID) >= len(a.Nodes) {
		return false
	}

	inNode := a.Nodes[inNodeID]
	queryNode := a.Nodes[queryID]
	if queryNode.Start >= queryNode.End {
		return false
	}

	for _, fr := range resolved {
		if resolvedSubqueryMatchesNonNullableIn(fr, inNode, queryNode) {
			return true
		}
	}

	return false
}

func resolvedSubqueryMatchesNonNullableIn(fr *sqlir.FlatResolved, inNode, queryNode sqlir.FlatASTNode) bool {
	if fr == nil {
		return false
	}

	for _, sub := range fr.Subqueries {
		if sub.SubqueryType != googlesql.ResolvedSubqueryExprEnums_SubqueryTypeIn {
			continue
		}

		if sub.Start >= sub.End || len(sub.OutputColIDs) != 1 {
			continue
		}

		if sub.Start >= inNode.Start && sub.End <= inNode.End &&
			sub.Start <= queryNode.Start && sub.End >= queryNode.End &&
			!fr.IsColumnNullable(sub.OutputColIDs[0]) {
			return true
		}
	}

	return false
}

func buildNotInToNotExistsFix(ctx *StmtContext, inNodeID, queryID uint32) (FixSpec, bool) {
	a := ctx.FlatAST
	lhsID := a.Nodes[inNodeID].FirstChild
	if lhsID == sqlir.InvalidNode || lhsID == queryID {
		return FixSpec{}, false
	}

	if isNullOrCastNull(a, lhsID) || containsAnalyticOrAggregate(a, lhsID) {
		return FixSpec{}, false
	}

	selID, fromID, projExpr, ok := simpleSingleSelectParts(a, queryID)
	if !ok {
		return FixSpec{}, false
	}

	refs, ok := collectNotInLHSColumnRefs(a, inNodeID, lhsID)
	if !ok {
		return FixSpec{}, false
	}

	if sqlir.EqualSubtree(a, lhsID, projExpr) {
		return FixSpec{}, false
	}

	p1, ok1 := columnRefParts(a, lhsID)
	p2, ok2 := columnRefParts(a, projExpr)
	if ok1 && ok2 && slices.EqualFunc(p1, p2, strings.EqualFold) {
		return FixSpec{}, false
	}

	for _, refParts := range refs {
		if innerFromExposesRef(a, selID, fromID, refParts) {
			return FixSpec{}, false
		}
	}

	lhsSQL, ok := formatExprForEquality(a, lhsID)
	if !ok {
		return FixSpec{}, false
	}

	projSQL, ok := formatExprForEquality(a, projExpr)
	if !ok {
		return FixSpec{}, false
	}

	fromSQL := strings.TrimSpace(a.Text(fromID))
	if fromSQL == "" {
		return FixSpec{}, false
	}

	rewrite := formatNotExistsRewrite(ctx, a, selID, fromSQL, projSQL, lhsSQL)
	sp := nodeSpan(a, inNodeID)
	if (a.Nodes[lhsID].Flags & sqlir.FlagParenthesized) != 0 {
		lhsStart, _ := expandParenSpanWithBounds(
			a,
			int(a.Nodes[lhsID].Start),
			int(a.Nodes[lhsID].End),
			0,
			int(a.Nodes[queryID].Start),
		)
		sp.Start = min(sp.Start, lhsStart)
	}

	return FixSpec{
		Description:   "Rewrite NOT IN subquery using NOT EXISTS",
		Applicability: ApplicabilityUnsafe,
		Edits: []EditSpec{
			{
				Start:   sp.Start,
				End:     sp.End,
				NewText: rewrite,
			},
		},
	}, true
}

func simpleSingleSelectParts(a *sqlir.FlatAST, queryID uint32) (selID, fromID, projExpr uint32, ok bool) {
	selID = sqlir.InvalidNode
	validQuery := true
	a.ForEachChild(queryID, func(cid uint32) bool {
		if a.Kind(cid) != googlesql.ASTNodeKindAstSelect || selID != sqlir.InvalidNode {
			validQuery = false

			return false
		}
		selID = cid

		return true
	})
	if !validQuery || selID == sqlir.InvalidNode {
		return 0, 0, 0, false
	}

	var listID uint32
	listID = sqlir.InvalidNode
	fromID = sqlir.InvalidNode
	validSel := true
	a.ForEachChild(selID, func(cid uint32) bool {
		switch a.Kind(cid) {
		case googlesql.ASTNodeKindAstSelectList:
			listID = cid
		case googlesql.ASTNodeKindAstFromClause:
			fromID = cid
		case googlesql.ASTNodeKindAstWhereClause:
		default:
			validSel = false

			return false
		}

		return true
	})
	if !validSel || fromID == sqlir.InvalidNode || listID == sqlir.InvalidNode {
		return 0, 0, 0, false
	}

	colCount := 0
	a.ForEachChild(listID, func(cid uint32) bool {
		if a.Kind(cid) == googlesql.ASTNodeKindAstSelectColumn {
			colCount++
			projExpr = selectColumnExpr(a, cid)
		}

		return true
	})

	if colCount != 1 || projExpr == sqlir.InvalidNode {
		return 0, 0, 0, false
	}

	switch a.Kind(projExpr) {
	case googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstStarWithModifiers,
		googlesql.ASTNodeKindAstDotStar,
		googlesql.ASTNodeKindAstDotStarWithModifiers:
		return 0, 0, 0, false
	default:
	}

	if containsAnalyticOrAggregate(a, projExpr) || containsSubquery(a, projExpr) {
		return 0, 0, 0, false
	}

	return selID, fromID, projExpr, true
}

func containsSubquery(a *sqlir.FlatAST, rootID uint32) bool {
	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < subEnd; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstSelect:
			return true
		default:
		}
	}

	return false
}

func collectNotInLHSColumnRefs(a *sqlir.FlatAST, inNodeID, lhsID uint32) ([][]string, bool) {
	boundVars := make(map[string]int)
	var refs [][]string
	if !walkExprColRefs(a, inNodeID, lhsID, boundVars, &refs, 0) {
		return nil, false
	}

	return refs, true
}

const maxExprColRefDepth = 512

func walkExprColRefs(a *sqlir.FlatAST, inNodeID, id uint32, boundVars map[string]int, refs *[][]string, depth int) bool {
	if a == nil || id == sqlir.InvalidNode {
		return true
	}

	if depth >= maxExprColRefDepth {
		return false
	}

	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstAnalyticFunctionCall,
		googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstQuery,
		googlesql.ASTNodeKindAstSelect,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstStarWithModifiers,
		googlesql.ASTNodeKindAstDotStar,
		googlesql.ASTNodeKindAstDotStarWithModifiers:
		return false

	case googlesql.ASTNodeKindAstDotIdentifier:
		return walkDotIdentColRefs(a, inNodeID, id, boundVars, refs, depth+1)

	case googlesql.ASTNodeKindAstDotGeneralizedField,
		googlesql.ASTNodeKindAstIntervalExpr,
		googlesql.ASTNodeKindAstStructConstructorArg,
		googlesql.ASTNodeKindAstNewConstructorArg:
		return walkExprColRefs(a, inNodeID, a.Nodes[id].FirstChild, boundVars, refs, depth+1)

	case googlesql.ASTNodeKindAstPathExpression:
		return walkPathExprColRefs(a, inNodeID, id, boundVars, refs)

	case googlesql.ASTNodeKindAstIdentifier:
		name := identValue(a, id)
		return name == "" || boundVars[strings.ToLower(name)] > 0

	case googlesql.ASTNodeKindAstFunctionCall:
		return walkFuncCallColRefs(a, inNodeID, id, boundVars, refs, depth+1)

	case googlesql.ASTNodeKindAstCastExpression:
		first := a.Nodes[id].FirstChild
		if !walkExprColRefs(a, inNodeID, first, boundVars, refs, depth+1) {
			return false
		}
		if first == sqlir.InvalidNode {
			return true
		}
		typeNode := a.Nodes[first].NextSibling
		if typeNode == sqlir.InvalidNode {
			return true
		}

		return walkChildrenColRefs(a, inNodeID, a.Nodes[typeNode].NextSibling, boundVars, refs, depth+1)

	case googlesql.ASTNodeKindAstNamedArgument,
		googlesql.ASTNodeKindAstExtractExpression,
		googlesql.ASTNodeKindAstNewConstructor:
		first := a.Nodes[id].FirstChild
		if first == sqlir.InvalidNode {
			return true
		}

		return walkChildrenColRefs(a, inNodeID, a.Nodes[first].NextSibling, boundVars, refs, depth+1)

	case googlesql.ASTNodeKindAstLambda:
		return walkLambdaColRefs(a, inNodeID, id, boundVars, refs, depth+1)

	case googlesql.ASTNodeKindAstWithExpression:
		return walkWithExprColRefs(a, inNodeID, id, boundVars, refs, depth+1)

	case googlesql.ASTNodeKindAstBracedConstructorLhs,
		googlesql.ASTNodeKindAstSystemVariableExpr,
		googlesql.ASTNodeKindAstParameterExpr,
		googlesql.ASTNodeKindAstHint,
		googlesql.ASTNodeKindAstLocation,
		googlesql.ASTNodeKindAstAlias,
		googlesql.ASTNodeKindAstSimpleType,
		googlesql.ASTNodeKindAstArrayType,
		googlesql.ASTNodeKindAstStructType,
		googlesql.ASTNodeKindAstMapType,
		googlesql.ASTNodeKindAstRangeType,
		googlesql.ASTNodeKindAstFunctionType:
		return true

	default:
		return walkChildrenColRefs(a, inNodeID, a.Nodes[id].FirstChild, boundVars, refs, depth+1)
	}
}

func walkChildrenColRefs(a *sqlir.FlatAST, inNodeID, startChild uint32, boundVars map[string]int, refs *[][]string, depth int) bool {
	for c := startChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if !walkExprColRefs(a, inNodeID, c, boundVars, refs, depth) {
			return false
		}
	}

	return true
}

func walkDotIdentColRefs(a *sqlir.FlatAST, inNodeID, id uint32, boundVars map[string]int, refs *[][]string, depth int) bool {
	if parts, ok := columnRefParts(a, id); ok {
		if boundVars[strings.ToLower(parts[0])] > 0 {
			return true
		}
		if len(parts) < 2 || !enclosingScopesExposeParts(a, inNodeID, parts) {
			return false
		}
		*refs = append(*refs, parts)

		return true
	}

	return walkExprColRefs(a, inNodeID, a.Nodes[id].FirstChild, boundVars, refs, depth)
}

func walkPathExprColRefs(a *sqlir.FlatAST, inNodeID, id uint32, boundVars map[string]int, refs *[][]string) bool {
	parts := splitQualifiedParts(a.PathParts(id))
	if len(parts) == 0 {
		return true
	}
	if boundVars[strings.ToLower(parts[0])] > 0 {
		return true
	}
	if len(parts) == 1 || !enclosingScopesExposeParts(a, inNodeID, parts) {
		return false
	}
	*refs = append(*refs, parts)

	return true
}

func walkFuncCallColRefs(a *sqlir.FlatAST, inNodeID, id uint32, boundVars map[string]int, refs *[][]string, depth int) bool {
	if fnName, _ := functionCallNameAndArgs(a, id); isAggregateFunctionName(fnName) {
		return false
	}

	first := a.Nodes[id].FirstChild
	if first == sqlir.InvalidNode {
		return true
	}

	return walkChildrenColRefs(a, inNodeID, a.Nodes[first].NextSibling, boundVars, refs, depth)
}

func walkLambdaColRefs(a *sqlir.FlatAST, inNodeID, id uint32, boundVars map[string]int, refs *[][]string, depth int) bool {
	argList := a.Nodes[id].FirstChild
	if argList == sqlir.InvalidNode {
		return true
	}

	var added []string
	subEnd := a.Nodes[argList].SubtreeEnd
	for i := argList; i < subEnd; i++ {
		if a.Kind(i) == googlesql.ASTNodeKindAstIdentifier {
			if name := identValue(a, i); name != "" {
				lower := strings.ToLower(name)
				boundVars[lower]++
				added = append(added, lower)
			}
		}
	}
	defer func() {
		for _, k := range added {
			boundVars[k]--
		}
	}()

	body := a.Nodes[argList].NextSibling

	return walkExprColRefs(a, inNodeID, body, boundVars, refs, depth)
}

func walkWithExprColRefs(a *sqlir.FlatAST, inNodeID, id uint32, boundVars map[string]int, refs *[][]string, depth int) bool {
	varList := a.Nodes[id].FirstChild
	if varList == sqlir.InvalidNode {
		return true
	}

	var added []string
	defer func() {
		for _, k := range added {
			boundVars[k]--
		}
	}()

	for entry := a.Nodes[varList].FirstChild; entry != sqlir.InvalidNode; entry = a.Nodes[entry].NextSibling {
		for c := a.Nodes[entry].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			if a.Kind(c) == googlesql.ASTNodeKindAstAlias {
				continue
			}
			if !walkExprColRefs(a, inNodeID, c, boundVars, refs, depth) {
				return false
			}
		}

		if alias := extractNodeAlias(a, entry); alias != "" {
			lower := strings.ToLower(alias)
			boundVars[lower]++
			added = append(added, lower)
		}
	}

	body := a.Nodes[varList].NextSibling

	return walkExprColRefs(a, inNodeID, body, boundVars, refs, depth)
}

func enclosingScopesExposeParts(a *sqlir.FlatAST, fromNode uint32, parts []string) bool {
	if a == nil || len(parts) < 2 {
		return false
	}

	inStart := a.Nodes[fromNode].Start
	for cur := a.Nodes[fromNode].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		if scopeNodeExposesParts(a, cur, parts, inStart) {
			return true
		}
	}

	return false
}

func scopeNodeExposesParts(a *sqlir.FlatAST, cur uint32, parts []string, beforeStart uint32) bool {
	if fromTablesMatchRef(a.Scope().FromTables(cur), parts) {
		return true
	}

	switch a.Kind(cur) {
	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
		for c := a.Nodes[cur].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			switch a.Kind(c) {
			case googlesql.ASTNodeKindAstFromQuery, googlesql.ASTNodeKindAstSelect:
				if fromTablesMatchRef(a.Scope().FromTables(c), parts) {
					return true
				}
			case googlesql.ASTNodeKindAstPipeAs:
				if a.Nodes[c].End <= beforeStart && strings.EqualFold(extractNodeAlias(a, c), parts[0]) {
					return true
				}
			default:
			}
		}
	case googlesql.ASTNodeKindAstForInStatement, googlesql.ASTNodeKindAstGqlFor:
		return strings.EqualFold(identValue(a, a.Nodes[cur].FirstChild), parts[0])
	case googlesql.ASTNodeKindAstGraphTableQuery:
		_, ok := collectGraphElementVars(a, cur)[strings.ToLower(parts[0])]
		return ok
	default:
	}

	return false
}

func fromTablesMatchRef(tables []sqlir.FromTableEntry, parts []string) bool {
	if len(parts) < 2 {
		return false
	}

	for _, ft := range tables {
		if ft.Alias != "" && strings.EqualFold(ft.Alias, parts[0]) {
			return true
		}
		if ft.HasExplicitAlias || len(parts) <= 2 {
			continue
		}

		ftParts := splitQualifiedParts(ft.Parts)
		if len(ftParts) <= 1 {
			continue
		}

		maxK := min(len(ftParts), len(parts)-1)
		for k := 2; k <= maxK; k++ {
			if slices.EqualFunc(ftParts[len(ftParts)-k:], parts[:k], strings.EqualFold) {
				return true
			}
		}
	}

	return false
}

func innerFromExposesRef(a *sqlir.FlatAST, selID, fromID uint32, parts []string) bool {
	if a == nil || len(parts) < 2 {
		return false
	}

	for _, src := range collectFromSources(a, fromID) {
		if src.alias != "" && strings.EqualFold(src.alias, parts[0]) {
			return true
		}
	}

	return fromTablesMatchRef(a.Scope().FromTables(selID), parts)
}

func formatExprForEquality(a *sqlir.FlatAST, id uint32) (string, bool) {
	txt := strings.TrimSpace(a.Text(id))
	if txt == "" {
		return "", false
	}

	if (a.Nodes[id].Flags&sqlir.FlagParenthesized) != 0 || exprNeedsParensForEquality(a, id) {
		return "(" + txt + ")", true
	}

	return txt, true
}

func exprNeedsParensForEquality(a *sqlir.FlatAST, id uint32) bool {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstOrExpr,
		googlesql.ASTNodeKindAstAndExpr,
		googlesql.ASTNodeKindAstInExpression,
		googlesql.ASTNodeKindAstBetweenExpression,
		googlesql.ASTNodeKindAstLikeExpression,
		googlesql.ASTNodeKindAstQuantifiedComparisonExpression,
		googlesql.ASTNodeKindAstGraphIsLabeledPredicate:
		return true

	case googlesql.ASTNodeKindAstUnaryExpression:
		switch a.Payload(id) {
		case "NOT", "IS UNKNOWN", "IS NOT UNKNOWN", "<UNKNOWN OPERATOR>":
			return true
		default:
			return false
		}

	case googlesql.ASTNodeKindAstBinaryExpression:
		switch a.Payload(id) {
		case "+", "-", "*", "/", "||", "&", "^", "|":
			return false
		default:
			return true
		}

	default:
		return false
	}
}

func containsAnalyticOrAggregate(a *sqlir.FlatAST, rootID uint32) bool {
	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < subEnd; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstExpressionSubquery, googlesql.ASTNodeKindAstQuery:
			i = a.Nodes[i].SubtreeEnd

			continue
		case googlesql.ASTNodeKindAstAnalyticFunctionCall:
			return true
		case googlesql.ASTNodeKindAstFunctionCall:
			fnName, _ := functionCallNameAndArgs(a, i)
			if isAggregateFunctionName(fnName) {
				return true
			}
		default:
		}

		i++
	}

	return false
}

func isAggregateFunctionName(upperName string) bool {
	switch upperName {
	case "ANY_VALUE",
		"ARRAY_AGG",
		"ARRAY_CONCAT_AGG",
		"AVG",
		"BIT_AND",
		"BIT_OR",
		"BIT_XOR",
		"CORR",
		"COUNT",
		"COUNTIF",
		"COVAR_POP",
		"COVAR_SAMP",
		"GROUPING",
		"LOGICAL_AND",
		"LOGICAL_OR",
		"MAX",
		"MAX_BY",
		"MIN",
		"MIN_BY",
		"ST_CENTROID_AGG",
		"ST_EXTENT",
		"ST_UNION_AGG",
		"STDDEV",
		"STDDEV_POP",
		"STDDEV_SAMP",
		"STRING_AGG",
		"SUM",
		"VAR_POP",
		"VAR_SAMP",
		"VARIANCE",
		"AI.AGG":
		return true
	default:
		return strings.HasPrefix(upperName, "APPROX_") ||
			strings.HasPrefix(upperName, "BIT_") ||
			strings.HasPrefix(upperName, "HLL_COUNT.") ||
			strings.HasPrefix(upperName, "KLL_QUANTILES.")
	}
}

func formatNotExistsRewrite(ctx *StmtContext, a *sqlir.FlatAST, selID uint32, fromSQL, projSQL, lhsSQL string) string {
	kwNotExists := formatter.FormatKeyword("NOT EXISTS", ctx.PrintOpts)
	kwSelect := formatter.FormatKeyword("SELECT", ctx.PrintOpts)
	kwWhere := formatter.FormatKeyword("WHERE", ctx.PrintOpts)
	kwAnd := formatter.FormatKeyword("AND", ctx.PrintOpts)

	var b strings.Builder
	b.WriteString(kwNotExists)
	b.WriteString(" (")
	b.WriteString(kwSelect)
	b.WriteString(" 1 ")
	b.WriteString(fromSQL)
	b.WriteByte(' ')
	b.WriteString(kwWhere)
	b.WriteByte(' ')

	if whereID := a.ChildByKind(selID, googlesql.ASTNodeKindAstWhereClause); whereID != sqlir.InvalidNode {
		if pred := a.Nodes[whereID].FirstChild; pred != sqlir.InvalidNode {
			if predSQL := strings.TrimSpace(a.Text(pred)); predSQL != "" {
				b.WriteByte('(')
				b.WriteString(predSQL)
				b.WriteString(") ")
				b.WriteString(kwAnd)
				b.WriteByte(' ')
			}
		}
	}

	b.WriteString(projSQL)
	b.WriteString(" = ")
	b.WriteString(lhsSQL)
	b.WriteByte(')')

	return b.String()
}

// --- BQC002: Comma UNNEST drops parent rows ---

func checkBQC002Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if a.Payload(nodeIdx) != "COMMA" {
		return
	}

	lhs := a.Nodes[nodeIdx].FirstChild
	if lhs == sqlir.InvalidNode {
		return
	}

	if a.Kind(lhs) == googlesql.ASTNodeKindAstPipeJoinLhsPlaceholder {
		lhs = a.Nodes[lhs].NextSibling
		if lhs == sqlir.InvalidNode {
			return
		}
	}

	rhs := findJoinRHSNode(a, lhs)
	if rhs == sqlir.InvalidNode || !isUnnestJoinRHS(a, rhs) {
		return
	}

	commaTok, found := findCommaTokenBetween(a.Tokens, ctx.StmtSQL, int(a.Nodes[lhs].End), int(a.Nodes[rhs].Start))
	spanStart := int(a.Nodes[lhs].End)
	if found {
		spanStart = int(commaTok.Start)
	}

	var fixes []FixSpec
	if found {
		fixes = buildCommaUnnestFixes(ctx, commaTok)
	}

	ctx.Report(Finding{
		Code:    "BQC002",
		Span:    syntax.ByteSpan{Start: spanStart, End: int(a.Nodes[rhs].End)},
		Message: "comma join with UNNEST acts as CROSS JOIN and silently drops parent rows with empty or NULL arrays; use LEFT JOIN UNNEST or explicit CROSS JOIN UNNEST",
		Fixes:   fixes,
	})
}

func findJoinRHSNode(a *sqlir.FlatAST, lhs uint32) uint32 {
	for c := a.Nodes[lhs].NextSibling; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstLocation, googlesql.ASTNodeKindAstHint:
			continue
		default:
			return c
		}
	}

	return sqlir.InvalidNode
}

func isUnnestJoinRHS(a *sqlir.FlatAST, rhs uint32) bool {
	switch a.Kind(rhs) {
	case googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
		googlesql.ASTNodeKindAstUnnestExpression:
		return true
	case googlesql.ASTNodeKindAstTablePathExpression:
		return a.ChildByKind(rhs, googlesql.ASTNodeKindAstUnnestExpression) != sqlir.InvalidNode ||
			a.ChildByKind(rhs, googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset) != sqlir.InvalidNode
	default:
		return false
	}
}

func findCommaTokenBetween(tokens []syntax.Token, sql string, start, end int) (syntax.Token, bool) {
	_, idx, _ := syntax.TokenAt(tokens, start)
	for i := idx; i < len(tokens); i++ {
		tok := tokens[i]
		if int(tok.Start) >= end {
			break
		}

		if int(tok.Start) >= start && tok.Mode == syntax.ModeSQL && tok.Kind == syntax.TokenPunct && tok.Text(sql) == "," {
			return tok, true
		}
	}

	return syntax.Token{}, false
}

func buildCommaUnnestFixes(ctx *ASTContext, commaTok syntax.Token) []FixSpec {
	prefix := " "
	if int(commaTok.Start) > 0 {
		prev := ctx.StmtSQL[int(commaTok.Start)-1]
		if prev == ' ' || prev == '\t' || prev == '\n' || prev == '\r' {
			prefix = ""
		}
	}

	suffix := ""
	if int(commaTok.End) < len(ctx.StmtSQL) {
		next := ctx.StmtSQL[commaTok.End]
		if next != ' ' && next != '\t' && next != '\n' && next != '\r' {
			suffix = " "
		}
	}

	leftJoin := prefix + formatter.FormatKeyword("LEFT JOIN", ctx.PrintOpts) + suffix
	crossJoin := prefix + formatter.FormatKeyword("CROSS JOIN", ctx.PrintOpts) + suffix

	return []FixSpec{
		{
			Description:   "Replace comma UNNEST with LEFT JOIN UNNEST to preserve parent rows",
			Applicability: ApplicabilityUnsafe,
			Edits: []EditSpec{
				{
					Start:   int(commaTok.Start),
					End:     int(commaTok.End),
					NewText: leftJoin,
				},
			},
		},
		{
			Description:   "Replace comma UNNEST with explicit CROSS JOIN UNNEST",
			Applicability: ApplicabilityUnsafe,
			Edits: []EditSpec{
				{
					Start:   int(commaTok.Start),
					End:     int(commaTok.End),
					NewText: crossJoin,
				},
			},
		},
	}
}

// --- BQC003: MERGE partition purge trap (TierHybrid) ---

func checkBQC003(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil || !ctx.FlatAST.HasKind(googlesql.ASTNodeKindAstMergeStatement) {
		return
	}

	a := ctx.FlatAST
	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) != googlesql.ASTNodeKindAstMergeStatement {
			continue
		}

		unguardedDeleteWhen := findUnguardedNotMatchedBySourceDelete(a, id)
		if unguardedDeleteWhen == sqlir.InvalidNode {
			continue
		}

		targetNames, sourceNames, mergeCondID := extractMergeQualifiersAndCondition(a, id)
		if mergeCondID == sqlir.InvalidNode || !hasTargetOnlyFilterConjunct(a, mergeCondID, targetNames, sourceNames) {
			continue
		}

		// TierHybrid monotonicity: suppress if Resolved proves no unguarded NOT MATCHED BY SOURCE DELETE.
		if isMergePurgeSuppressedByResolved(a, ctx.Resolved, id) {
			continue
		}

		ctx.Report(Finding{
			Code:    "BQC003",
			Span:    nodeSpan(a, unguardedDeleteWhen),
			Message: "MERGE places a target filter in ON alongside an unguarded WHEN NOT MATCHED BY SOURCE THEN DELETE, which deletes unmatched historical rows; move the target guard into WHEN NOT MATCHED BY SOURCE AND ...",
			Fixes: []FixSpec{
				{
					Description:   "Move target partition/scope filter from ON into WHEN NOT MATCHED BY SOURCE AND <guard> THEN DELETE",
					Applicability: ApplicabilityDisplayOnly,
				},
			},
		})
	}
}

func findUnguardedNotMatchedBySourceDelete(a *sqlir.FlatAST, mergeID uint32) uint32 {
	whenList := a.ChildByKind(mergeID, googlesql.ASTNodeKindAstMergeWhenClauseList)
	if whenList == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	for w := a.Nodes[whenList].FirstChild; w != sqlir.InvalidNode; w = a.Nodes[w].NextSibling {
		if a.Kind(w) != googlesql.ASTNodeKindAstMergeWhenClause {
			continue
		}

		payload := a.Payload(w)
		if !strings.Contains(payload, "NOT_MATCHED_BY_SOURCE") && !strings.Contains(payload, "NOT MATCHED BY SOURCE") {
			continue
		}

		// ASTMergeWhenClause children: [optional search_condition, ASTMergeAction].
		first := a.Nodes[w].FirstChild
		if first == sqlir.InvalidNode || a.Kind(first) != googlesql.ASTNodeKindAstMergeAction {
			// Has a search_condition guard before ASTMergeAction.
			continue
		}

		if a.Payload(first) == "DELETE" {
			return w
		}
	}

	return sqlir.InvalidNode
}

func extractMergeQualifiersAndCondition(
	a *sqlir.FlatAST,
	mergeID uint32,
) (targetNames, sourceNames map[string]struct{}, mergeCondID uint32) {
	targetNames = make(map[string]struct{}, 2)
	sourceNames = make(map[string]struct{}, 2)

	whenList := a.ChildByKind(mergeID, googlesql.ASTNodeKindAstMergeWhenClauseList)
	prevExpr := sqlir.InvalidNode

	for c := a.Nodes[mergeID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if c == whenList {
			mergeCondID = prevExpr

			break
		}

		recordMergeQualifier(a, mergeID, c, prevExpr, targetNames, sourceNames)
		prevExpr = c
	}

	return targetNames, sourceNames, mergeCondID
}

func recordMergeQualifier(
	a *sqlir.FlatAST,
	mergeID, c, prevExpr uint32,
	targetNames, sourceNames map[string]struct{},
) {
	switch a.Kind(c) {
	case googlesql.ASTNodeKindAstPathExpression:
		if c == a.Nodes[mergeID].FirstChild {
			addLowerQualifier(targetNames, pathTail(a.PathParts(c)))
		}
	case googlesql.ASTNodeKindAstAlias:
		if len(sourceNames) == 0 && prevExpr != sqlir.InvalidNode && a.Kind(prevExpr) == googlesql.ASTNodeKindAstPathExpression {
			addLowerQualifier(targetNames, identValue(a, a.ChildByKind(c, googlesql.ASTNodeKindAstIdentifier)))
		}
	case googlesql.ASTNodeKindAstTablePathExpression:
		if alias := extractNodeAlias(a, c); alias != "" {
			addLowerQualifier(sourceNames, alias)
		} else {
			addLowerQualifier(sourceNames, pathTail(a.PathParts(a.ChildByKind(c, googlesql.ASTNodeKindAstPathExpression))))
		}
	case googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstJoin,
		googlesql.ASTNodeKindAstTvf:
		addLowerQualifier(sourceNames, extractNodeAlias(a, c))
	default:
	}
}

func addLowerQualifier(dst map[string]struct{}, name string) {
	if name != "" {
		dst[strings.ToLower(name)] = struct{}{}
	}
}

func hasTargetOnlyFilterConjunct(
	a *sqlir.FlatAST,
	exprID uint32,
	targetNames, sourceNames map[string]struct{},
) bool {
	if exprID == sqlir.InvalidNode {
		return false
	}

	if a.Kind(exprID) == googlesql.ASTNodeKindAstAndExpr {
		for c := a.Nodes[exprID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			if hasTargetOnlyFilterConjunct(a, c, targetNames, sourceNames) {
				return true
			}
		}

		return false
	}

	hasTarget, hasSource := scanQualifiersInSubtree(a, exprID, targetNames, sourceNames)

	return hasTarget && !hasSource
}

func scanQualifiersInSubtree(
	a *sqlir.FlatAST,
	rootID uint32,
	targetNames, sourceNames map[string]struct{},
) (hasTarget, hasSource bool) {
	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < subEnd; i++ {
		if a.Kind(i) != googlesql.ASTNodeKindAstPathExpression {
			continue
		}

		p := a.Nodes[i].Parent
		if p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstFunctionCall && a.Nodes[p].FirstChild == i {
			continue
		}

		parts := a.PathParts(i)
		if len(parts) < 2 {
			continue
		}

		qual := strings.ToLower(parts[0])
		if _, ok := targetNames[qual]; ok {
			hasTarget = true
		}
		if _, ok := sourceNames[qual]; ok {
			hasSource = true
		}
	}

	return hasTarget, hasSource
}

func isMergePurgeSuppressedByResolved(a *sqlir.FlatAST, resolved []*sqlir.FlatResolved, mergeID uint32) bool {
	if len(resolved) == 0 {
		return false
	}

	mNode := a.Nodes[mergeID]
	totalASTMerges := 0
	for i := range a.Nodes {
		if a.Kind(uint32(i)) == googlesql.ASTNodeKindAstMergeStatement {
			totalASTMerges++
		}
	}

	for _, fr := range resolved {
		if fr == nil {
			continue
		}

		for _, ms := range fr.MergeStmts {
			if mergeStmtMatchesASTNode(fr, ms, mNode, totalASTMerges, len(resolved)) {
				return !ms.HasUnguardedNotMatchedBySourceDelete
			}
		}
	}

	return false
}

func mergeStmtMatchesASTNode(
	fr *sqlir.FlatResolved,
	ms sqlir.MergeStmtInfo,
	mNode sqlir.FlatASTNode,
	totalASTMerges, totalResolved int,
) bool {
	if int(ms.NodeIdx) >= len(fr.Exprs) {
		return false
	}

	e := fr.Exprs[ms.NodeIdx]
	if e.Start < e.End {
		return e.Start <= mNode.End && e.End >= mNode.Start
	}

	// ResolvedMergeStmt nodes often report 0..0 locations; fall back to
	// target scan or inner expression spans inside the merge subtree.
	if ms.TargetScanID > 0 && int(ms.TargetScanID-1) < len(fr.TableScans) {
		sc := fr.TableScans[ms.TargetScanID-1]
		if sc.HasResolvedSpan {
			return sc.Start >= mNode.Start && sc.End <= mNode.End
		}
	}

	for k := ms.NodeIdx + 1; k < e.SubtreeEnd && int(k) < len(fr.Exprs); k++ {
		fe := fr.Exprs[k]
		if fe.Start < fe.End {
			return fe.Start >= mNode.Start && fe.End <= mNode.End
		}
	}

	return len(fr.MergeStmts) == 1 && totalASTMerges == 1 && totalResolved == 1
}

// --- BQC004: Unshielded ROLLBACK TRANSACTION inside EXCEPTION handler ---

// checkBQC004Node reports ROLLBACK TRANSACTION in an exception handler that
// can run while no transaction is active. BigQuery then fails the rollback
// with "There is no active transaction to rollback", and that error replaces
// the one the handler caught. Neither an inner BEGIN ... EXCEPTION block,
// which cannot catch that error, nor @@in_transaction, which BigQuery does
// not define, avoids it.
//
// A rollback is safe when either:
//   - the enclosing BEGIN ... EXCEPTION block starts with BEGIN TRANSACTION
//     (preceded only by infallible DECLARE statements) and never runs any
//     fallible statement after COMMIT TRANSACTION or ROLLBACK TRANSACTION, or
//   - a script variable guards the rollback (IF in_tx THEN ROLLBACK TRANSACTION).
//
// There is no autofix: the working rewrite either narrows the BEGIN ... EXCEPTION
// block around the transaction or declares and updates a BOOL variable far from
// the finding.
func checkBQC004Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if !isUnguardedRollbackInException(a, nodeIdx) {
		return
	}

	ctx.Report(Finding{
		Code: "BQC004",
		Span: nodeSpan(a, nodeIdx),
		Message: "ROLLBACK TRANSACTION in an exception handler fails when no transaction is active, " +
			"as after an error before BEGIN TRANSACTION or after COMMIT TRANSACTION, and its error replaces the original one; " +
			"wrap only the transaction in BEGIN ... EXCEPTION, or guard ROLLBACK with a BOOL variable set after BEGIN TRANSACTION and cleared after COMMIT TRANSACTION",
	})
}

func isUnguardedRollbackInException(a *sqlir.FlatAST, rbIdx uint32) bool {
	for cur := a.Nodes[rbIdx].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstStatementList:
			if isVariableGuardedBranch(a, cur) {
				return false
			}
		case googlesql.ASTNodeKindAstExceptionHandler:
			return !exceptionHandlerAlwaysHasActiveTx(a, cur)
		default:
		}
	}

	return false
}

// exceptionHandlerAlwaysHasActiveTx reports whether every fallible statement in
// the BEGIN ... EXCEPTION block owning handlerIdx executes with an active
// transaction: the body begins with BEGIN TRANSACTION (preceded only by
// infallible DECLARE statements) and no fallible statement can run after a
// COMMIT TRANSACTION or ROLLBACK TRANSACTION.
func exceptionHandlerAlwaysHasActiveTx(a *sqlir.FlatAST, handlerIdx uint32) bool {
	handlerList := a.Nodes[handlerIdx].Parent
	if handlerList == sqlir.InvalidNode || a.Kind(handlerList) != googlesql.ASTNodeKindAstExceptionHandlerList {
		return false
	}

	blockIdx := a.Nodes[handlerList].Parent
	if blockIdx == sqlir.InvalidNode || a.Kind(blockIdx) != googlesql.ASTNodeKindAstBeginEndBlock {
		return false
	}

	bodyList := a.ChildByKind(blockIdx, googlesql.ASTNodeKindAstStatementList)
	if bodyList == sqlir.InvalidNode {
		return false
	}

	stmt := a.Nodes[bodyList].FirstChild
	for stmt != sqlir.InvalidNode && isInfallibleDeclare(a, stmt) {
		stmt = a.Nodes[stmt].NextSibling
	}

	if stmt == sqlir.InvalidNode || a.Kind(stmt) != googlesql.ASTNodeKindAstBeginStatement {
		return false
	}

	return stmtListKeepsTxActive(a, a.Nodes[stmt].NextSibling, false)
}

func isInfallibleDeclare(a *sqlir.FlatAST, stmt uint32) bool {
	if a.Kind(stmt) != googlesql.ASTNodeKindAstVariableDeclaration {
		return false
	}

	for c := a.Nodes[stmt].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstIdentifierList,
			googlesql.ASTNodeKindAstSimpleType,
			googlesql.ASTNodeKindAstArrayType,
			googlesql.ASTNodeKindAstStructType,
			googlesql.ASTNodeKindAstRangeType,
			googlesql.ASTNodeKindAstMapType,
			googlesql.ASTNodeKindAstFunctionType:
		default:
			if !isInfallibleLiteralExpr(a, c) {
				return false
			}
		}
	}

	return true
}

func isInfallibleLiteralExpr(a *sqlir.FlatAST, exprID uint32) bool {
	if exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBignumericLiteral,
		googlesql.ASTNodeKindAstStringLiteral,
		googlesql.ASTNodeKindAstBytesLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNullLiteral,
		googlesql.ASTNodeKindAstDateOrTimeLiteral,
		googlesql.ASTNodeKindAstJsonLiteral,
		googlesql.ASTNodeKindAstRangeLiteral:
		return true
	case googlesql.ASTNodeKindAstUnaryExpression:
		return isInfallibleLiteralExpr(a, a.Nodes[exprID].FirstChild)
	case googlesql.ASTNodeKindAstArrayConstructor:
		for c := a.Nodes[exprID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			if a.Kind(c) == googlesql.ASTNodeKindAstArrayType {
				continue
			}

			if !isInfallibleLiteralExpr(a, c) {
				return false
			}
		}

		return true
	default:
		return false
	}
}

func subtreeHasTxControl(a *sqlir.FlatAST, root uint32) bool {
	end := a.Nodes[root].SubtreeEnd
	for i := root; i < end; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstBeginStatement,
			googlesql.ASTNodeKindAstCommitStatement,
			googlesql.ASTNodeKindAstRollbackStatement:
			return true
		default:
		}
	}

	return false
}

// stmtListKeepsTxActive reports whether every statement reachable from
// firstStmt (entered with an active transaction) runs while the transaction is
// still open. hasOuterContinuation is true when normal completion of this list
// continues into a following statement or loop iteration.
func stmtListKeepsTxActive(a *sqlir.FlatAST, firstStmt uint32, hasOuterContinuation bool) bool {
	for stmt := firstStmt; stmt != sqlir.InvalidNode; stmt = a.Nodes[stmt].NextSibling {
		next := a.Nodes[stmt].NextSibling
		hasFollowing := hasOuterContinuation
		if next != sqlir.InvalidNode {
			hasFollowing = a.Kind(next) != googlesql.ASTNodeKindAstReturnStatement
		}

		kind := a.Kind(stmt)
		if kind == googlesql.ASTNodeKindAstReturnStatement {
			return true
		}

		if kind == googlesql.ASTNodeKindAstCommitStatement || kind == googlesql.ASTNodeKindAstRollbackStatement {
			return !hasFollowing
		}

		if !stmtKeepsTxActive(a, stmt, kind, hasFollowing) {
			return false
		}
	}

	return true
}

func stmtKeepsTxActive(a *sqlir.FlatAST, stmt uint32, kind googlesql.ASTNodeKind, hasFollowing bool) bool {
	if kind == googlesql.ASTNodeKindAstBeginStatement {
		return false
	}

	if !subtreeHasTxControl(a, stmt) {
		return true
	}

	switch kind {
	case googlesql.ASTNodeKindAstIfStatement:
		return ifStmtKeepsTxActive(a, stmt, hasFollowing)
	case googlesql.ASTNodeKindAstCaseStatement:
		return caseStmtKeepsTxActive(a, stmt, hasFollowing)
	case googlesql.ASTNodeKindAstBeginEndBlock:
		if a.ChildByKind(stmt, googlesql.ASTNodeKindAstExceptionHandlerList) != sqlir.InvalidNode {
			return false
		}

		innerBody := a.ChildByKind(stmt, googlesql.ASTNodeKindAstStatementList)

		return innerBody != sqlir.InvalidNode && stmtListKeepsTxActive(a, a.Nodes[innerBody].FirstChild, hasFollowing)
	case googlesql.ASTNodeKindAstWhileStatement,
		googlesql.ASTNodeKindAstForInStatement,
		googlesql.ASTNodeKindAstRepeatStatement:
		loopBody := a.ChildByKind(stmt, googlesql.ASTNodeKindAstStatementList)

		return loopBody != sqlir.InvalidNode && stmtListKeepsTxActive(a, a.Nodes[loopBody].FirstChild, true)
	default:
		return false
	}
}

func ifStmtKeepsTxActive(a *sqlir.FlatAST, ifID uint32, hasFollowing bool) bool {
	for c := a.Nodes[ifID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstStatementList:
			if !stmtListKeepsTxActive(a, a.Nodes[c].FirstChild, hasFollowing) {
				return false
			}
		case googlesql.ASTNodeKindAstElseifClauseList:
			for ec := a.Nodes[c].FirstChild; ec != sqlir.InvalidNode; ec = a.Nodes[ec].NextSibling {
				if a.Kind(ec) != googlesql.ASTNodeKindAstElseifClause {
					continue
				}

				listID := a.ChildByKind(ec, googlesql.ASTNodeKindAstStatementList)
				if listID != sqlir.InvalidNode && !stmtListKeepsTxActive(a, a.Nodes[listID].FirstChild, hasFollowing) {
					return false
				}
			}
		default:
		}
	}

	return true
}

func caseStmtKeepsTxActive(a *sqlir.FlatAST, caseID uint32, hasFollowing bool) bool {
	for c := a.Nodes[caseID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstWhenThenClauseList:
			for wc := a.Nodes[c].FirstChild; wc != sqlir.InvalidNode; wc = a.Nodes[wc].NextSibling {
				if a.Kind(wc) != googlesql.ASTNodeKindAstWhenThenClause {
					continue
				}

				listID := a.ChildByKind(wc, googlesql.ASTNodeKindAstStatementList)
				if listID != sqlir.InvalidNode && !stmtListKeepsTxActive(a, a.Nodes[listID].FirstChild, hasFollowing) {
					return false
				}
			}
		case googlesql.ASTNodeKindAstStatementList:
			if !stmtListKeepsTxActive(a, a.Nodes[c].FirstChild, hasFollowing) {
				return false
			}
		default:
		}
	}

	return true
}

// isVariableGuardedBranch reports whether listID is the THEN branch of an IF
// or ELSEIF whose condition requires a script variable to be TRUE.
func isVariableGuardedBranch(a *sqlir.FlatAST, listID uint32) bool {
	owner := a.Nodes[listID].Parent
	if owner == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(owner) {
	case googlesql.ASTNodeKindAstIfStatement, googlesql.ASTNodeKindAstElseifClause:
	default:
		return false
	}

	cond := a.Nodes[owner].FirstChild
	if cond == sqlir.InvalidNode || a.Nodes[cond].NextSibling != listID {
		// listID is the ELSE branch (or the condition is missing).
		return false
	}

	return slices.ContainsFunc(andConjuncts(a, cond), func(c uint32) bool { return isVariableTrue(a, c) })
}

// isVariableTrue matches a bare script variable, v, and v = TRUE. In an IF
// condition a one-part name can only be a variable.
func isVariableTrue(a *sqlir.FlatAST, exprID uint32) bool {
	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstPathExpression:
		return len(a.PathParts(exprID)) == 1
	case googlesql.ASTNodeKindAstBinaryExpression:
		if a.Payload(exprID) != "=" {
			return false
		}

		lhs, rhs, ok := binaryOperands(a, exprID)
		if !ok {
			return false
		}

		return (isVariableTrue(a, lhs) && isBoolLiteral(a, rhs, true)) ||
			(isVariableTrue(a, rhs) && isBoolLiteral(a, lhs, true))
	default:
		return false
	}
}

// --- BQC010: NOT IN list containing NULL ---

func checkBQC010Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if (a.Nodes[nodeIdx].Flags & sqlir.FlagIsNot) == 0 {
		return
	}

	inList := a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstInList)
	if inList == sqlir.InvalidNode {
		return
	}

	for c := a.Nodes[inList].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if isNullOrCastNull(a, c) {
			ctx.Report(Finding{
				Code:    "BQC010",
				Span:    nodeSpan(a, nodeIdx),
				Message: "NOT IN list contains NULL, causing the predicate to evaluate to UNKNOWN and return zero rows",
			})

			return
		}
	}
}

func isNullOrCastNull(a *sqlir.FlatAST, exprID uint32) bool {
	cur := exprID
	for cur != sqlir.InvalidNode {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstNullLiteral:
			return true
		case googlesql.ASTNodeKindAstCastExpression:
			cur = a.Nodes[cur].FirstChild
		default:
			return false
		}
	}

	return false
}
