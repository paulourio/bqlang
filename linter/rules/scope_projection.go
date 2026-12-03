package rules

import (
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
)

func queryExprExposesColumnAST(a *sqlir.FlatAST, exprID uint32, name string, q *colBindingQuery) bool {
	if a == nil || exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstQuery:
		return queryExposesAST(a, exprID, name, q)
	case googlesql.ASTNodeKindAstSelect:
		return selectExposesColumnAST(a, exprID, false, name, q)
	case googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(exprID, googlesql.ASTNodeKindAstFromClause)
		return fromID != sqlir.InvalidNode && fromClauseOrJoinBindsForRef(a, exprID, fromID, sqlir.InvalidNode, name, q)
	case googlesql.ASTNodeKindAstTableClause:
		return tableClauseExposesColumnAST(a, exprID, name, q)
	case googlesql.ASTNodeKindAstSetOperation:
		for c := a.Nodes[exprID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			if isQueryExprKind(a.Kind(c)) {
				return queryExprExposesColumnAST(a, c, name, q)
			}
		}

		return q.opaqueDefault()
	case googlesql.ASTNodeKindAstAliasedQueryExpression:
		return queryExposesAST(a, a.ChildByKind(exprID, googlesql.ASTNodeKindAstQuery), name, q)
	default:
		return q.opaqueDefault()
	}
}

func selectExposesColumnAST(
	a *sqlir.FlatAST,
	selID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if a == nil || selID == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	if selAsID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs); selAsID != sqlir.InvalidNode {
		return selectAsExposesColumnAST(a, selID, selAsID, pipeIncomingExposes, name, q)
	}

	return selectListExposesColumnAST(a, selID, pipeIncomingExposes, name, q)
}

func selectListExposesColumnAST(
	a *sqlir.FlatAST,
	selID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	selListID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if selListID == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	for col := a.Nodes[selListID].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
		if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}
		if selectColumnExposesName(a, selID, col, pipeIncomingExposes, name, q) {
			return true
		}
	}

	return false
}

func selectAsExposesColumnAST(
	a *sqlir.FlatAST,
	selID, selAsID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if a.ChildByKind(selAsID, googlesql.ASTNodeKindAstPathExpression) != sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	switch a.Payload(selAsID) {
	case "as_mode=STRUCT":
		return selectListExposesColumnAST(a, selID, pipeIncomingExposes, name, q)
	case "as_mode=VALUE":
		selListID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
		if selListID == sqlir.InvalidNode {
			return q.opaqueDefault()
		}
		firstCol := a.ChildByKind(selListID, googlesql.ASTNodeKindAstSelectColumn)
		if firstCol == sqlir.InvalidNode {
			return q.opaqueDefault()
		}
		// SELECT AS VALUE discards any SQL column alias on firstCol (kValueColumnId).
		return valueExprCanExposeFieldAST(a, selID, selectColExprNode(a, firstCol), pipeIncomingExposes, name, q)
	default:
		return q.opaqueDefault()
	}
}

func valueExprCanExposeFieldAST(
	a *sqlir.FlatAST,
	selID, exprID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if exprID == sqlir.InvalidNode {
		return q.opaqueDefault()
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
		googlesql.ASTNodeKindAstQuantifiedComparisonExpression,
		googlesql.ASTNodeKindAstArrayConstructor,
		googlesql.ASTNodeKindAstStructConstructorWithParens:
		return false

	case googlesql.ASTNodeKindAstStructConstructorWithKeyword:
		return structConstructorHasField(a, exprID, name)

	case googlesql.ASTNodeKindAstCastExpression:
		return castExprCanExposeFieldAST(a, exprID, name, q)

	case googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstStarWithModifiers,
		googlesql.ASTNodeKindAstDotStar,
		googlesql.ASTNodeKindAstDotStarWithModifiers:
		return starOrDotStarExposesName(a, selID, exprID, pipeIncomingExposes, name, q)

	case googlesql.ASTNodeKindAstExpressionSubquery:
		return scalarSubqueryCanExposeFieldAST(a, exprID, name, q)

	default:
		return q.opaqueDefault()
	}
}

func castExprCanExposeFieldAST(a *sqlir.FlatAST, exprID uint32, name string, q *colBindingQuery) bool {
	if stID := a.ChildByKind(exprID, googlesql.ASTNodeKindAstStructType); stID != sqlir.InvalidNode {
		return structTypeHasField(a, stID, name)
	}

	for ch := a.Nodes[exprID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstArrayType,
			googlesql.ASTNodeKindAstMapType,
			googlesql.ASTNodeKindAstRangeType,
			googlesql.ASTNodeKindAstFunctionType:
			return false
		case googlesql.ASTNodeKindAstSimpleType:
			if isScalarBuiltinSimpleType(a, ch) {
				return false
			}

			return q.opaqueDefault()
		default:
		}
	}

	return q.opaqueDefault()
}

func isScalarBuiltinSimpleType(a *sqlir.FlatAST, simpleTypeID uint32) bool {
	pathID := a.ChildByKind(simpleTypeID, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return false
	}

	parts := a.PathParts(pathID)
	if len(parts) != 1 {
		return false
	}

	switch strings.ToUpper(parts[0]) {
	case "STRING", "BYTES", "INT64", "INT32", "UINT64", "UINT32",
		"FLOAT64", "FLOAT32", "NUMERIC", "DECIMAL", "BIGNUMERIC", "BIGDECIMAL",
		"BOOL", "BOOLEAN", "DATE", "DATETIME", "TIME", "TIMESTAMP",
		"GEOGRAPHY", "JSON", "INTERVAL", "TOKENLIST",
		"INT", "SMALLINT", "INTEGER", "BIGINT", "TINYINT", "BYTEINT", "FLOAT":
		return true
	default:
		return false
	}
}

func scalarSubqueryCanExposeFieldAST(a *sqlir.FlatAST, exprSubqID uint32, name string, q *colBindingQuery) bool {
	if a.Payload(exprSubqID) != "" {
		// ARRAY(...) or EXISTS(...) produces an array or bool, never a value-table struct field.
		return false
	}

	subQ := a.ChildByKind(exprSubqID, googlesql.ASTNodeKindAstQuery)
	if subQ == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	selID := sqlir.InvalidNode
	for ch := a.Nodes[subQ].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstSelect || selID != sqlir.InvalidNode {
			return q.opaqueDefault()
		}
		selID = ch
	}
	if selID == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	if a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs) != sqlir.InvalidNode {
		return queryExposesAST(a, subQ, name, q)
	}

	selListID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if selListID == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	firstCol := sqlir.InvalidNode
	for col := a.Nodes[selListID].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
		if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}
		if firstCol != sqlir.InvalidNode {
			return q.opaqueDefault()
		}
		firstCol = col
	}
	if firstCol == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	return valueExprCanExposeFieldAST(a, selID, selectColExprNode(a, firstCol), false, name, q)
}

func selectColumnExposesName(
	a *sqlir.FlatAST,
	selID, colID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if alias := extractNodeAlias(a, colID); alias != "" {
		return strings.EqualFold(alias, name)
	}

	exprID := selectColExprNode(a, colID)
	if exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstStarWithModifiers,
		googlesql.ASTNodeKindAstDotStar,
		googlesql.ASTNodeKindAstDotStarWithModifiers:
		return starOrDotStarExposesName(a, selID, exprID, pipeIncomingExposes, name, q)

	default:
		return exprImplicitAliasEquals(a, exprID, name)
	}
}

func starOrDotStarExposesName(
	a *sqlir.FlatAST,
	selID, exprID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstStar:
		return starSourceExposesColumnAST(a, selID, pipeIncomingExposes, name, q)

	case googlesql.ASTNodeKindAstStarWithModifiers:
		modID := a.ChildByKind(exprID, googlesql.ASTNodeKindAstStarModifiers)
		if starModifiersExcludeName(a, modID, name) {
			return false
		}
		if starModifiersReplaceName(a, modID, name) {
			return true
		}

		return starSourceExposesColumnAST(a, selID, pipeIncomingExposes, name, q)

	case googlesql.ASTNodeKindAstDotStar:
		return dotStarExposesColumnAST(a, selID, exprID, name, q)

	case googlesql.ASTNodeKindAstDotStarWithModifiers:
		modID := a.ChildByKind(exprID, googlesql.ASTNodeKindAstStarModifiers)
		if starModifiersExcludeName(a, modID, name) {
			return false
		}
		if starModifiersReplaceName(a, modID, name) {
			return true
		}

		return dotStarExposesColumnAST(a, selID, exprID, name, q)

	default:
		return q.opaqueDefault()
	}
}

func starModifiersReplaceName(a *sqlir.FlatAST, modID uint32, name string) bool {
	if modID == sqlir.InvalidNode {
		return false
	}

	for ch := a.Nodes[modID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstStarReplaceItem {
			continue
		}
		expr := a.Nodes[ch].FirstChild
		if expr == sqlir.InvalidNode {
			continue
		}
		alias := a.Nodes[expr].NextSibling
		if alias != sqlir.InvalidNode && a.Kind(alias) == googlesql.ASTNodeKindAstIdentifier &&
			strings.EqualFold(identValue(a, alias), name) {
			return true
		}
	}

	return false
}

func starModifiersExcludeName(a *sqlir.FlatAST, modID uint32, name string) bool {
	if modID == sqlir.InvalidNode {
		return false
	}

	exceptID := a.ChildByKind(modID, googlesql.ASTNodeKindAstStarExceptList)
	if exceptID == sqlir.InvalidNode {
		return false
	}

	for ch := a.Nodes[exceptID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) == googlesql.ASTNodeKindAstIdentifier && strings.EqualFold(identValue(a, ch), name) {
			return true
		}
	}

	return false
}

func starSourceExposesColumnAST(
	a *sqlir.FlatAST,
	selID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if fromID := a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause); fromID != sqlir.InvalidNode {
		return fromClauseOrJoinBindsForRef(a, selID, fromID, sqlir.InvalidNode, name, q)
	}
	if parent := a.Nodes[selID].Parent; parent != sqlir.InvalidNode && isPipeStageNode(a, parent) {
		return pipeIncomingExposes
	}

	return q.opaqueDefault()
}

func dotStarExposesColumnAST(
	a *sqlir.FlatAST,
	selID, exprID uint32,
	name string,
	q *colBindingQuery,
) bool {
	targetExpr := a.Nodes[exprID].FirstChild
	if targetExpr == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	switch a.Kind(targetExpr) {
	case googlesql.ASTNodeKindAstStructConstructorWithKeyword:
		return structConstructorHasField(a, targetExpr, name)
	case googlesql.ASTNodeKindAstStructConstructorWithParens:
		return false
	case googlesql.ASTNodeKindAstIdentifier:
		val := identValue(a, targetExpr)
		if val == "" {
			return q.opaqueDefault()
		}

		return pathDotStarExposesColumnAST(a, selID, val, name, q)
	case googlesql.ASTNodeKindAstPathExpression:
		parts := a.PathParts(targetExpr)
		if len(parts) != 1 {
			return q.opaqueDefault()
		}

		return pathDotStarExposesColumnAST(a, selID, parts[0], name, q)
	default:
		return q.opaqueDefault()
	}
}

func pathDotStarExposesColumnAST(
	a *sqlir.FlatAST,
	selID uint32,
	rangeVar, name string,
	q *colBindingQuery,
) bool {
	if fromID := a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause); fromID != sqlir.InvalidNode {
		for _, src := range collectFromSources(a, fromID) {
			if src.alias != "" && strings.EqualFold(src.alias, rangeVar) {
				return fromSourceColumnsExposeAST(a, selID, src, name, q)
			}
		}

		return q.opaqueDefault()
	}

	if parent := a.Nodes[selID].Parent; parent != sqlir.InvalidNode && isPipeStageNode(a, parent) {
		return pipeDotStarExposesColumnAST(a, selID, parent, rangeVar, name, q)
	}

	return q.opaqueDefault()
}

func pipeDotStarExposesColumnAST(
	a *sqlir.FlatAST,
	selID, stageID uint32,
	rangeVar, name string,
	q *colBindingQuery,
) bool {
	matched := false
	for _, src := range pipeFromSources(a, stageID) {
		if src.alias == "" || !strings.EqualFold(src.alias, rangeVar) {
			continue
		}

		matched = true
		if src.hasPipeAs {
			if !pipeStageIncomingExposesAST(a, src.pipeAsNode, name, q) {
				return false
			}

			continue
		}

		if !fromSourceColumnsExposeAST(a, selID, src, name, q) {
			return false
		}
	}

	if !matched {
		return q.opaqueDefault()
	}

	return true
}

func fromSourceColumnsExposeAST(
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
		if a.Kind(src.nodeID) == googlesql.ASTNodeKindAstPipePivot ||
			a.Kind(src.nodeID) == googlesql.ASTNodeKindAstPipeUnpivot ||
			a.Kind(src.nodeID) == googlesql.ASTNodeKindAstPipeMatchRecognize {
			prevExposes := pipeStageIncomingExposesAST(a, src.nodeID, name, q)

			return stepPipeExposesAST(a, src.nodeID, prevExposes, name, q)
		}
		qID := a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstQuery)
		baseExposes := queryExposesAST(a, qID, name, q)

		return applyPostfixModifiersExposesColumnAST(a, src.nodeID, baseExposes, name, q)

	case fromSourceUnnest:
		unnestExprID := src.nodeID
		if a.Kind(src.nodeID) != googlesql.ASTNodeKindAstUnnestExpression {
			unnestExprID = a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstUnnestExpression)
		}
		if unnestExprID == sqlir.InvalidNode {
			return false
		}

		return unnestExprFieldsExposeColumnAST(a, unnestExprID, name, q)

	default:
		return applyPostfixModifiersExposesColumnAST(a, src.nodeID, q.opaqueDefault(), name, q)
	}
}

func unnestExprFieldsExposeColumnAST(
	a *sqlir.FlatAST,
	unnestExprID uint32,
	name string,
	q *colBindingQuery,
) bool {
	for c := a.Nodes[unnestExprID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstExpressionWithOptAlias {
			continue
		}
		exprID := a.Nodes[c].FirstChild
		if exprID == sqlir.InvalidNode || a.Kind(exprID) == googlesql.ASTNodeKindAstAlias {
			continue
		}
		if unnestArrayExprCanExposeField(a, exprID, name, q) {
			return true
		}
	}

	return false
}

func selectColExprNode(a *sqlir.FlatAST, colID uint32) uint32 {
	for c := a.Nodes[colID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		ck := a.Kind(c)
		if ck != googlesql.ASTNodeKindAstAlias && ck != googlesql.ASTNodeKindAstGroupingItemOrder {
			return c
		}
	}

	return sqlir.InvalidNode
}

func exprImplicitAliasEquals(a *sqlir.FlatAST, exprID uint32, name string) bool {
	if exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstIdentifier:
		return strings.EqualFold(identValue(a, exprID), name)
	case googlesql.ASTNodeKindAstPathExpression:
		return strings.EqualFold(pathTail(a.PathParts(exprID)), name)
	case googlesql.ASTNodeKindAstDotIdentifier:
		return strings.EqualFold(dotIdentifierFieldName(a, exprID), name)
	default:
		return false
	}
}

func dotIdentifierFieldName(a *sqlir.FlatAST, dotID uint32) string {
	first := a.Nodes[dotID].FirstChild
	if first == sqlir.InvalidNode {
		return ""
	}
	field := a.Nodes[first].NextSibling
	if field == sqlir.InvalidNode || a.Kind(field) != googlesql.ASTNodeKindAstIdentifier {
		return ""
	}

	return identValue(a, field)
}

func unnestExposesColumnAST(a *sqlir.FlatAST, unnestNode uint32, name string, q *colBindingQuery) bool {
	if a == nil || unnestNode == sqlir.InvalidNode || name == "" {
		return false
	}

	if withOffID := a.ChildByKind(unnestNode, googlesql.ASTNodeKindAstWithOffset); withOffID != sqlir.InvalidNode {
		offAlias := extractNodeAlias(a, withOffID)
		if offAlias == "" {
			offAlias = "offset"
		}
		if strings.EqualFold(offAlias, name) {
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

	outerAlias := extractNodeAlias(a, unnestNode)

	return unnestExprChildrenExposeColumnAST(a, unnestExprID, outerAlias, name, q)
}

type unnestElemKind uint8

const (
	unnestElemUnknown unnestElemKind = iota
	unnestElemScalar
	unnestElemStruct
)

func unnestExprChildrenExposeColumnAST(
	a *sqlir.FlatAST,
	unnestExprID uint32,
	outerAlias, name string,
	q *colBindingQuery,
) bool {
	var args []uint32
	for c := a.Nodes[unnestExprID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) == googlesql.ASTNodeKindAstExpressionWithOptAlias {
			args = append(args, c)
		}
	}

	isSingleton := len(args) == 1
	for _, c := range args {
		innerAlias := extractNodeAlias(a, c)
		exprID := a.Nodes[c].FirstChild
		if exprID == sqlir.InvalidNode || a.Kind(exprID) == googlesql.ASTNodeKindAstAlias {
			continue
		}

		elemKind := unnestArrayExprIsScalarValue(a, exprID)
		var aliasMatches bool
		switch {
		case isSingleton && outerAlias != "":
			aliasMatches = strings.EqualFold(outerAlias, name)
		case innerAlias != "":
			aliasMatches = strings.EqualFold(innerAlias, name)
		default:
			aliasMatches = exprImplicitAliasEquals(a, exprID, name)
		}

		if aliasMatches && (elemKind == unnestElemScalar || (elemKind == unnestElemUnknown && q.opaqueDefault())) {
			return true
		}

		if unnestArrayExprCanExposeField(a, exprID, name, q) {
			return true
		}
	}

	return false
}

func unnestArrayExprIsScalarValue(a *sqlir.FlatAST, exprID uint32) unnestElemKind {
	if exprID == sqlir.InvalidNode {
		return unnestElemUnknown
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstArrayConstructor:
		if arrType := a.ChildByKind(exprID, googlesql.ASTNodeKindAstArrayType); arrType != sqlir.InvalidNode {
			return arrayTypeElemKind(a, arrType)
		}
		hasElem := false
		allScalar := true
		for el := a.Nodes[exprID].FirstChild; el != sqlir.InvalidNode; el = a.Nodes[el].NextSibling {
			hasElem = true
			k := exprElemKind(a, el)
			if k == unnestElemStruct {
				return unnestElemStruct
			}
			if k != unnestElemScalar {
				allScalar = false
			}
		}
		if hasElem && allScalar {
			return unnestElemScalar
		}

		return unnestElemUnknown

	case googlesql.ASTNodeKindAstCastExpression:
		if arrType := a.ChildByKind(exprID, googlesql.ASTNodeKindAstArrayType); arrType != sqlir.InvalidNode {
			return arrayTypeElemKind(a, arrType)
		}

		return unnestElemUnknown

	case googlesql.ASTNodeKindAstFunctionCall:
		fnName, _ := functionCallNameAndArgs(a, exprID)
		switch fnName {
		case "GENERATE_ARRAY",
			"GENERATE_DATE_ARRAY",
			"GENERATE_TIMESTAMP_ARRAY",
			"SPLIT",
			"REGEXP_EXTRACT_ALL":
			return unnestElemScalar
		default:
			return unnestElemUnknown
		}

	default:
		return unnestElemUnknown
	}
}

func arrayTypeElemKind(a *sqlir.FlatAST, arrTypeID uint32) unnestElemKind {
	elemType := a.Nodes[arrTypeID].FirstChild
	if elemType == sqlir.InvalidNode {
		return unnestElemUnknown
	}

	switch a.Kind(elemType) {
	case googlesql.ASTNodeKindAstStructType:
		return unnestElemStruct
	case googlesql.ASTNodeKindAstSimpleType:
		if isScalarBuiltinSimpleType(a, elemType) {
			return unnestElemScalar
		}

		return unnestElemUnknown
	case googlesql.ASTNodeKindAstArrayType,
		googlesql.ASTNodeKindAstMapType,
		googlesql.ASTNodeKindAstFunctionType,
		googlesql.ASTNodeKindAstRangeType:
		return unnestElemScalar
	default:
		return unnestElemUnknown
	}
}

func exprElemKind(a *sqlir.FlatAST, el uint32) unnestElemKind {
	switch a.Kind(el) {
	case googlesql.ASTNodeKindAstStructConstructorWithKeyword,
		googlesql.ASTNodeKindAstStructConstructorWithParens:
		return unnestElemStruct
	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBignumericLiteral,
		googlesql.ASTNodeKindAstStringLiteral,
		googlesql.ASTNodeKindAstBytesLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNullLiteral,
		googlesql.ASTNodeKindAstDateOrTimeLiteral,
		googlesql.ASTNodeKindAstRangeLiteral:
		return unnestElemScalar
	case googlesql.ASTNodeKindAstUnaryExpression:
		return exprElemKind(a, a.Nodes[el].FirstChild)
	default:
		return unnestElemUnknown
	}
}

func unnestArrayExprCanExposeField(a *sqlir.FlatAST, exprID uint32, name string, q *colBindingQuery) bool {
	if exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstArrayConstructor:
		arrType := a.ChildByKind(exprID, googlesql.ASTNodeKindAstArrayType)
		if arrType != sqlir.InvalidNode {
			return arrayTypeCanExposeField(a, arrType, name, q)
		}
		for el := a.Nodes[exprID].FirstChild; el != sqlir.InvalidNode; el = a.Nodes[el].NextSibling {
			if el != arrType && exprCanExposeStructField(a, el, name, q) {
				return true
			}
		}

		return false

	case googlesql.ASTNodeKindAstCastExpression:
		if arrType := a.ChildByKind(exprID, googlesql.ASTNodeKindAstArrayType); arrType != sqlir.InvalidNode {
			return arrayTypeCanExposeField(a, arrType, name, q)
		}

		return q.opaqueDefault()

	case googlesql.ASTNodeKindAstFunctionCall:
		fnName, _ := functionCallNameAndArgs(a, exprID)
		switch fnName {
		case "GENERATE_ARRAY",
			"GENERATE_DATE_ARRAY",
			"GENERATE_TIMESTAMP_ARRAY",
			"SPLIT",
			"REGEXP_EXTRACT_ALL":
			return false
		default:
			return q.opaqueDefault()
		}

	default:
		return q.opaqueDefault()
	}
}

func arrayTypeCanExposeField(a *sqlir.FlatAST, arrTypeID uint32, name string, q *colBindingQuery) bool {
	elemType := a.Nodes[arrTypeID].FirstChild
	if elemType == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(elemType) {
	case googlesql.ASTNodeKindAstStructType:
		return structTypeHasField(a, elemType, name)
	case googlesql.ASTNodeKindAstSimpleType,
		googlesql.ASTNodeKindAstArrayType,
		googlesql.ASTNodeKindAstMapType,
		googlesql.ASTNodeKindAstFunctionType,
		googlesql.ASTNodeKindAstRangeType:
		return false
	default:
		return q.opaqueDefault()
	}
}

func exprCanExposeStructField(a *sqlir.FlatAST, el uint32, name string, q *colBindingQuery) bool {
	switch a.Kind(el) {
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
		googlesql.ASTNodeKindAstStructConstructorWithParens:
		return false

	case googlesql.ASTNodeKindAstUnaryExpression:
		return exprCanExposeStructField(a, a.Nodes[el].FirstChild, name, q)

	case googlesql.ASTNodeKindAstStructConstructorWithKeyword:
		return structConstructorHasField(a, el, name)

	default:
		return q.opaqueDefault()
	}
}

func structConstructorHasField(a *sqlir.FlatAST, scID uint32, name string) bool {
	if stID := a.ChildByKind(scID, googlesql.ASTNodeKindAstStructType); stID != sqlir.InvalidNode {
		return structTypeHasField(a, stID, name)
	}

	for arg := a.Nodes[scID].FirstChild; arg != sqlir.InvalidNode; arg = a.Nodes[arg].NextSibling {
		if a.Kind(arg) != googlesql.ASTNodeKindAstStructConstructorArg {
			continue
		}
		if alias := extractNodeAlias(a, arg); alias != "" {
			if strings.EqualFold(alias, name) {
				return true
			}

			continue
		}
		if exprImplicitAliasEquals(a, a.Nodes[arg].FirstChild, name) {
			return true
		}
	}

	return false
}

func structTypeHasField(a *sqlir.FlatAST, stID uint32, name string) bool {
	for f := a.Nodes[stID].FirstChild; f != sqlir.InvalidNode; f = a.Nodes[f].NextSibling {
		if a.Kind(f) != googlesql.ASTNodeKindAstStructField {
			continue
		}
		if idNode := a.ChildByKind(f, googlesql.ASTNodeKindAstIdentifier); idNode != sqlir.InvalidNode {
			if strings.EqualFold(identValue(a, idNode), name) {
				return true
			}
		}
	}

	return false
}
