package rules

import (
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
)

const maxNonNullTraceDepth = 16

// tvMask is a 3-bit set of SQL three-valued logic outcomes (FALSE, NULL, TRUE)
// that a boolean predicate may evaluate to under the assumption that the target
// column/expression evaluates to NULL.
//
// A predicate guarantees the target is non-null when (mask & tvTrue) == 0.
type tvMask uint8

const (
	tvFalse tvMask = 1 << iota
	tvNull
	tvTrue
	tvAny = tvFalse | tvNull | tvTrue
)

func notMask(m tvMask) tvMask {
	var out tvMask
	if (m & tvTrue) != 0 {
		out |= tvFalse
	}
	if (m & tvFalse) != 0 {
		out |= tvTrue
	}
	if (m & tvNull) != 0 {
		out |= tvNull
	}

	return out
}

func andMask(a, b tvMask) tvMask {
	var out tvMask
	if (a&tvFalse) != 0 || (b&tvFalse) != 0 {
		out |= tvFalse
	}
	if (a&tvTrue) != 0 && (b&tvTrue) != 0 {
		out |= tvTrue
	}
	if ((a&tvNull) != 0 && (b&(tvTrue|tvNull)) != 0) ||
		((b&tvNull) != 0 && (a&(tvTrue|tvNull)) != 0) {
		out |= tvNull
	}

	return out
}

func orMask(a, b tvMask) tvMask {
	var out tvMask
	if (a&tvTrue) != 0 || (b&tvTrue) != 0 {
		out |= tvTrue
	}
	if (a&tvFalse) != 0 && (b&tvFalse) != 0 {
		out |= tvFalse
	}
	if ((a&tvNull) != 0 && (b&(tvFalse|tvNull)) != 0) ||
		((b&tvNull) != 0 && (a&(tvFalse|tvNull)) != 0) {
		out |= tvNull
	}

	return out
}

func isTrueMask(m tvMask) tvMask {
	var out tvMask
	if (m & tvTrue) != 0 {
		out |= tvTrue
	}
	if (m & (tvFalse | tvNull)) != 0 {
		out |= tvFalse
	}

	return out
}

func isFalseMask(m tvMask) tvMask {
	var out tvMask
	if (m & tvFalse) != 0 {
		out |= tvTrue
	}
	if (m & (tvTrue | tvNull)) != 0 {
		out |= tvFalse
	}

	return out
}

func isNullMask(m tvMask) tvMask {
	var out tvMask
	if (m & tvNull) != 0 {
		out |= tvTrue
	}
	if (m & (tvTrue | tvFalse)) != 0 {
		out |= tvFalse
	}

	return out
}

type nonNullTarget struct {
	byPos      bool
	pos        int
	name       string
	requireOne bool
}

type colMatchTarget struct {
	exprID       uint32
	parts        []string
	fromAliases  map[string]struct{}
	checkAliases bool
}

func newExprMatchTarget(a *sqlir.FlatAST, exprID uint32, fromAliases map[string]struct{}, checkAliases bool) colMatchTarget {
	parts, _ := columnRefParts(a, exprID)

	return colMatchTarget{
		exprID:       exprID,
		parts:        parts,
		fromAliases:  fromAliases,
		checkAliases: checkAliases,
	}
}

func newStarMatchTarget(parts []string, fromAliases map[string]struct{}, checkAliases bool) colMatchTarget {
	return colMatchTarget{
		exprID:       sqlir.InvalidNode,
		parts:        parts,
		fromAliases:  fromAliases,
		checkAliases: checkAliases,
	}
}

type fromTableSource struct {
	nodeID      uint32
	alias       string
	nullified   bool
	hasModifier bool
}

type nonNullQueryChecker struct {
	a        *sqlir.FlatAST
	visiting map[uint32]struct{}
	depth    int
}

func isNotInSubquerySafeAST(a *sqlir.FlatAST, queryID uint32) bool {
	if a == nil || queryID == sqlir.InvalidNode {
		return false
	}

	c := nonNullQueryChecker{a: a}

	return c.queryOutputColNonNull(queryID, nonNullTarget{byPos: true, pos: 0, requireOne: true})
}

func (c *nonNullQueryChecker) queryOutputColNonNull(queryID uint32, target nonNullTarget) bool {
	if queryID == sqlir.InvalidNode || c.depth >= maxNonNullTraceDepth {
		return false
	}

	if _, seen := c.visiting[queryID]; seen {
		return false
	}

	if c.visiting == nil {
		c.visiting = make(map[uint32]struct{}, 4)
	}
	c.visiting[queryID] = struct{}{}
	c.depth++
	defer func() {
		c.depth--
		delete(c.visiting, queryID)
	}()

	bodyID, stages := c.splitQueryBodyAndPipes(queryID)
	if bodyID == sqlir.InvalidNode {
		return false
	}

	if len(stages) == 0 {
		return c.queryExprOutputColNonNull(bodyID, target)
	}

	return c.pipeQueryOutputColNonNull(bodyID, stages, target)
}

func (c *nonNullQueryChecker) splitQueryBodyAndPipes(queryID uint32) (bodyID uint32, stages []uint32) {
	a := c.a
	bodyID = sqlir.InvalidNode
	for ch := a.Nodes[queryID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		k := a.Kind(ch)
		switch {
		case k == googlesql.ASTNodeKindAstWithClause,
			k == googlesql.ASTNodeKindAstOrderBy,
			k == googlesql.ASTNodeKindAstLimitOffset,
			k == googlesql.ASTNodeKindAstHint,
			k == googlesql.ASTNodeKindAstLocation:
		case sqlir.IsPipeOperatorKind(k):
			stages = append(stages, ch)
		case bodyID == sqlir.InvalidNode:
			bodyID = ch
		default:
			return sqlir.InvalidNode, nil
		}
	}

	return bodyID, stages
}

func (c *nonNullQueryChecker) pipeQueryOutputColNonNull(bodyID uint32, stages []uint32, target nonNullTarget) bool {
	a := c.a
	curTarget := target
	for i, st := range slices.Backward(stages) {
		switch a.Kind(st) {
		case googlesql.ASTNodeKindAstPipeOrderBy,
			googlesql.ASTNodeKindAstPipeLimitOffset,
			googlesql.ASTNodeKindAstPipeDistinct,
			googlesql.ASTNodeKindAstPipeTablesample,
			googlesql.ASTNodeKindAstPipeLog,
			googlesql.ASTNodeKindAstPipeTee:
			continue

		case googlesql.ASTNodeKindAstPipeWhere:
			if c.pipeWhereAssertsTargetNotNull(bodyID, stages[:i], st, curTarget) {
				return true
			}

		case googlesql.ASTNodeKindAstPipeSelect:
			nonNull, nextTarget, ok := c.stepPipeSelectTarget(st, curTarget)
			if nonNull {
				return true
			}
			if !ok {
				return false
			}
			curTarget = nextTarget

		default:
			return false
		}
	}

	return c.pipeBodyOutputColNonNull(bodyID, curTarget)
}

func (c *nonNullQueryChecker) pipeWhereAssertsTargetNotNull(
	bodyID uint32,
	priorStages []uint32,
	stageID uint32,
	curTarget nonNullTarget,
) bool {
	whereID := c.a.ChildByKind(stageID, googlesql.ASTNodeKindAstWhereClause)
	if whereID == sqlir.InvalidNode {
		return false
	}

	colName := curTarget.name
	if curTarget.byPos {
		colName = c.pipeStageOutputColName(bodyID, priorStages, curTarget.pos, curTarget.requireOne)
	}
	if colName == "" {
		return false
	}

	return clauseAssertsTargetNotNull(c.a, whereID, newStarMatchTarget([]string{colName}, nil, false))
}

func (c *nonNullQueryChecker) stepPipeSelectTarget(
	stageID uint32,
	curTarget nonNullTarget,
) (nonNull bool, nextTarget nonNullTarget, ok bool) {
	selID := c.a.ChildByKind(stageID, googlesql.ASTNodeKindAstSelect)
	if selID == sqlir.InvalidNode {
		return false, nonNullTarget{}, false
	}

	res, resolved := c.resolveSelectTarget(selID, curTarget)
	if !resolved {
		return false, nonNullTarget{}, false
	}
	if res.exprID != sqlir.InvalidNode && isNonNullASTExpr(c.a, res.exprID) {
		return true, nonNullTarget{}, false
	}
	if len(res.parts) != 1 {
		return false, nonNullTarget{}, false
	}

	return false, nonNullTarget{byPos: false, name: res.parts[0]}, true
}

func (c *nonNullQueryChecker) pipeBodyOutputColNonNull(bodyID uint32, target nonNullTarget) bool {
	if c.a.Kind(bodyID) == googlesql.ASTNodeKindAstFromQuery {
		if target.byPos || target.name == "" {
			return false
		}
		fromID := c.a.ChildByKind(bodyID, googlesql.ASTNodeKindAstFromClause)
		if fromID == sqlir.InvalidNode {
			return false
		}

		return c.fromClauseGuaranteesTargetNotNull(fromID, newStarMatchTarget([]string{target.name}, nil, false))
	}

	return c.queryExprOutputColNonNull(bodyID, target)
}

func (c *nonNullQueryChecker) pipeStageOutputColName(bodyID uint32, priorStages []uint32, pos int, requireOne bool) string {
	a := c.a
	for _, st := range slices.Backward(priorStages) {
		switch a.Kind(st) {
		case googlesql.ASTNodeKindAstPipeOrderBy,
			googlesql.ASTNodeKindAstPipeLimitOffset,
			googlesql.ASTNodeKindAstPipeDistinct,
			googlesql.ASTNodeKindAstPipeTablesample,
			googlesql.ASTNodeKindAstPipeLog,
			googlesql.ASTNodeKindAstPipeTee,
			googlesql.ASTNodeKindAstPipeWhere:
			continue
		case googlesql.ASTNodeKindAstPipeSelect:
			return c.selectPosOutputName(a.ChildByKind(st, googlesql.ASTNodeKindAstSelect), pos, requireOne)
		default:
			return ""
		}
	}

	if a.Kind(bodyID) == googlesql.ASTNodeKindAstSelect {
		return c.selectPosOutputName(bodyID, pos, requireOne)
	}

	return ""
}

func (c *nonNullQueryChecker) selectPosOutputName(selID uint32, pos int, requireOne bool) string {
	a := c.a
	if selID == sqlir.InvalidNode || a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs) != sqlir.InvalidNode {
		return ""
	}

	listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return ""
	}

	colID, ok := selectColumnAtPos(a, listID, pos, requireOne)
	if !ok {
		return ""
	}

	if alias := extractNodeAlias(a, colID); alias != "" {
		return alias
	}

	exprID := selectColumnExpr(a, colID)
	parts, ok := columnRefParts(a, exprID)
	if !ok || len(parts) == 0 {
		return ""
	}

	return parts[len(parts)-1]
}

func (c *nonNullQueryChecker) queryExprOutputColNonNull(nodeID uint32, target nonNullTarget) bool {
	if nodeID == sqlir.InvalidNode {
		return false
	}

	switch c.a.Kind(nodeID) {
	case googlesql.ASTNodeKindAstQuery:
		return c.queryOutputColNonNull(nodeID, target)
	case googlesql.ASTNodeKindAstSelect:
		return c.selectOutputColNonNull(nodeID, target)
	case googlesql.ASTNodeKindAstSetOperation:
		return c.setOpOutputColNonNull(nodeID, target)
	default:
		return false
	}
}

func (c *nonNullQueryChecker) setOpOutputColNonNull(setOpID uint32, target nonNullTarget) bool {
	a := c.a
	branches := sfaSetOpInputs(a, setOpID)
	if len(branches) < 2 {
		return false
	}

	opKind := setOpUniformKind(a, setOpID)
	byName := sfaSetOpMatchesByName(a, setOpID)

	branchTarget := target
	if !target.byPos && !byName {
		pos, ok := c.queryExprColumnPosition(branches[0], target.name)
		if !ok {
			return false
		}
		branchTarget = nonNullTarget{byPos: true, pos: pos}
	}

	switch opKind {
	case "EXCEPT":
		return c.queryExprOutputColNonNull(branches[0], branchTarget)
	case "INTERSECT":
		for _, b := range branches {
			if c.queryExprOutputColNonNull(b, branchTarget) {
				return true
			}
		}

		return false
	default:
		// UNION (or mixed operators): conservatively require every branch.
		for _, b := range branches {
			if !c.queryExprOutputColNonNull(b, branchTarget) {
				return false
			}
		}

		return true
	}
}

func setOpUniformKind(a *sqlir.FlatAST, setOpID uint32) string {
	var kind string
	if listID := a.ChildByKind(setOpID, googlesql.ASTNodeKindAstSetOperationMetadataList); listID != sqlir.InvalidNode {
		for ch := a.Nodes[listID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
			if a.Kind(ch) != googlesql.ASTNodeKindAstSetOperationMetadata {
				continue
			}
			typeID := a.ChildByKind(ch, googlesql.ASTNodeKindAstSetOperationType)
			if typeID == sqlir.InvalidNode {
				return ""
			}
			cur := strings.ToUpper(strings.TrimSpace(a.Text(typeID)))
			if kind == "" {
				kind = cur
			} else if kind != cur {
				return ""
			}
		}

		return kind
	}

	payload := strings.ToUpper(a.Payload(setOpID))
	switch {
	case strings.Contains(payload, "EXCEPT"):
		return "EXCEPT"
	case strings.Contains(payload, "INTERSECT"):
		return "INTERSECT"
	case strings.Contains(payload, "UNION"):
		return "UNION"
	default:
		return ""
	}
}

func (c *nonNullQueryChecker) queryExprColumnPosition(nodeID uint32, name string) (int, bool) {
	a := c.a
	switch a.Kind(nodeID) {
	case googlesql.ASTNodeKindAstQuery:
		bodyID, stages := c.splitQueryBodyAndPipes(nodeID)
		if len(stages) != 0 || bodyID == sqlir.InvalidNode {
			return 0, false
		}

		return c.queryExprColumnPosition(bodyID, name)
	case googlesql.ASTNodeKindAstSetOperation:
		branches := sfaSetOpInputs(a, nodeID)
		if len(branches) == 0 || sfaSetOpMatchesByName(a, nodeID) {
			return 0, false
		}

		return c.queryExprColumnPosition(branches[0], name)
	case googlesql.ASTNodeKindAstSelect:
		return selectColumnPositionByName(a, nodeID, name)
	default:
		return 0, false
	}
}

func selectColumnPositionByName(a *sqlir.FlatAST, selID uint32, name string) (int, bool) {
	if a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs) != sqlir.InvalidNode {
		return 0, false
	}

	listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return 0, false
	}

	foundPos := -1
	idx := 0
	for col := a.Nodes[listID].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
		if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		exprID := selectColumnExpr(a, col)
		if exprID == sqlir.InvalidNode || isStarNodeKind(a.Kind(exprID)) {
			// A star makes positions and uniqueness of columns unknown.
			return 0, false
		}

		if selectColOutputNameEquals(a, col, exprID, name) {
			if foundPos >= 0 {
				return 0, false
			}
			foundPos = idx
		}
		idx++
	}

	return foundPos, foundPos >= 0
}

type resolvedSelectTarget struct {
	exprID uint32
	parts  []string
}

func (c *nonNullQueryChecker) resolveSelectTarget(selID uint32, target nonNullTarget) (resolvedSelectTarget, bool) {
	a := c.a
	if selAsID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs); selAsID != sqlir.InvalidNode {
		if a.Payload(selAsID) != "as_mode=VALUE" || !target.byPos || target.pos != 0 {
			return resolvedSelectTarget{}, false
		}
	}

	listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return resolvedSelectTarget{}, false
	}

	if target.byPos {
		colID, ok := selectColumnAtPos(a, listID, target.pos, target.requireOne)
		if !ok {
			return resolvedSelectTarget{}, false
		}

		exprID := selectColumnExpr(a, colID)
		if exprID == sqlir.InvalidNode || isStarNodeKind(a.Kind(exprID)) {
			return resolvedSelectTarget{}, false
		}

		parts, _ := columnRefParts(a, exprID)

		return resolvedSelectTarget{exprID: exprID, parts: parts}, true
	}

	return resolveSelectTargetByName(a, listID, target.name)
}

func selectColumnAtPos(a *sqlir.FlatAST, listID uint32, pos int, requireOne bool) (uint32, bool) {
	colID := sqlir.InvalidNode
	colCount := 0
	for cid := a.Nodes[listID].FirstChild; cid != sqlir.InvalidNode; cid = a.Nodes[cid].NextSibling {
		if a.Kind(cid) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		exprID := selectColumnExpr(a, cid)
		if exprID == sqlir.InvalidNode || isStarNodeKind(a.Kind(exprID)) {
			return sqlir.InvalidNode, false
		}

		if colCount == pos {
			colID = cid
		}
		colCount++
	}

	if colID == sqlir.InvalidNode || (requireOne && colCount != 1) {
		return sqlir.InvalidNode, false
	}

	return colID, true
}

func resolveSelectTargetByName(a *sqlir.FlatAST, listID uint32, name string) (resolvedSelectTarget, bool) {
	explicitCount := 0
	var explicitExpr uint32
	starCount := 0
	var starParts []string

	for col := a.Nodes[listID].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
		if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		exprID := selectColumnExpr(a, col)
		if exprID == sqlir.InvalidNode {
			continue
		}

		if isStarNodeKind(a.Kind(exprID)) {
			repExpr, matchedStar, parts := matchStarColumnForName(a, exprID, name)
			if repExpr != sqlir.InvalidNode {
				explicitCount++
				explicitExpr = repExpr
			} else if matchedStar {
				starCount++
				starParts = parts
			}

			continue
		}

		if selectColOutputNameEquals(a, col, exprID, name) {
			explicitCount++
			explicitExpr = exprID
		}
	}

	if explicitCount == 1 && starCount == 0 {
		parts, _ := columnRefParts(a, explicitExpr)

		return resolvedSelectTarget{exprID: explicitExpr, parts: parts}, true
	}

	if explicitCount == 0 && starCount == 1 {
		return resolvedSelectTarget{exprID: sqlir.InvalidNode, parts: starParts}, true
	}

	return resolvedSelectTarget{}, false
}

func matchStarColumnForName(a *sqlir.FlatAST, starID uint32, name string) (repExpr uint32, matchedStar bool, parts []string) {
	k := a.Kind(starID)
	if k == googlesql.ASTNodeKindAstStarWithModifiers || k == googlesql.ASTNodeKindAstDotStarWithModifiers {
		modID := a.ChildByKind(starID, googlesql.ASTNodeKindAstStarModifiers)
		if starModifiersExcludeName(a, modID, name) {
			return sqlir.InvalidNode, false, nil
		}
		if r := starModifiersReplaceExpr(a, modID, name); r != sqlir.InvalidNode {
			return r, false, nil
		}
	}

	if k == googlesql.ASTNodeKindAstDotStar || k == googlesql.ASTNodeKindAstDotStarWithModifiers {
		base := a.Nodes[starID].FirstChild
		baseParts, ok := columnRefParts(a, base)
		if !ok || len(baseParts) == 0 {
			return sqlir.InvalidNode, false, nil
		}
		out := make([]string, 0, len(baseParts)+1)
		out = append(out, baseParts...)
		out = append(out, name)

		return sqlir.InvalidNode, true, out
	}

	return sqlir.InvalidNode, true, []string{name}
}

func starModifiersReplaceExpr(a *sqlir.FlatAST, modID uint32, name string) uint32 {
	if modID == sqlir.InvalidNode {
		return sqlir.InvalidNode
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
			return expr
		}
	}

	return sqlir.InvalidNode
}

func selectColOutputNameEquals(a *sqlir.FlatAST, colID, exprID uint32, name string) bool {
	if alias := extractNodeAlias(a, colID); alias != "" {
		return strings.EqualFold(alias, name)
	}

	return exprImplicitAliasEquals(a, exprID, name)
}

func isStarNodeKind(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstStarWithModifiers,
		googlesql.ASTNodeKindAstDotStar,
		googlesql.ASTNodeKindAstDotStarWithModifiers:
		return true
	default:
		return false
	}
}

func (c *nonNullQueryChecker) selectOutputColNonNull(selID uint32, target nonNullTarget) bool {
	a := c.a
	res, ok := c.resolveSelectTarget(selID, target)
	if !ok {
		return false
	}

	if res.exprID != sqlir.InvalidNode && isNonNullASTExpr(a, res.exprID) {
		return true
	}

	fromID := a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause)
	var fromAliases map[string]struct{}
	checkAliases := false
	if fromID != sqlir.InvalidNode {
		fromAliases = fromClauseAliases(a, fromID)
		checkAliases = true
	}

	var mt colMatchTarget
	if res.exprID != sqlir.InvalidNode {
		mt = newExprMatchTarget(a, res.exprID, fromAliases, checkAliases)
	} else {
		mt = newStarMatchTarget(res.parts, fromAliases, checkAliases)
	}

	// HAVING and QUALIFY run after GROUP BY (including ROLLUP/CUBE/GROUPING SETS).
	if havingID := a.ChildByKind(selID, googlesql.ASTNodeKindAstHaving); havingID != sqlir.InvalidNode {
		if clauseAssertsTargetNotNull(a, havingID, mt) {
			return true
		}
	}

	if qualID := a.ChildByKind(selID, googlesql.ASTNodeKindAstQualify); qualID != sqlir.InvalidNode {
		if clauseAssertsTargetNotNull(a, qualID, mt) {
			return true
		}
	}

	if groupByMayNullifyTarget(a, selID, mt) {
		return false
	}

	if whereID := a.ChildByKind(selID, googlesql.ASTNodeKindAstWhereClause); whereID != sqlir.InvalidNode {
		if clauseAssertsTargetNotNull(a, whereID, mt) {
			return true
		}
	}

	if fromID != sqlir.InvalidNode && c.fromClauseGuaranteesTargetNotNull(fromID, mt) {
		return true
	}

	return false
}

func fromClauseAliases(a *sqlir.FlatAST, fromID uint32) map[string]struct{} {
	out := make(map[string]struct{})
	for ch := a.Nodes[fromID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		addRelationAliases(a, ch, out)
	}

	return out
}

// groupByMayNullifyTarget reports whether a GROUP BY clause uses ROLLUP, CUBE,
// or GROUPING SETS in a way that can synthesize NULL for mt. Plain GROUP BY
// (including GROUP BY ALL) never synthesizes NULLs.
func groupByMayNullifyTarget(a *sqlir.FlatAST, selID uint32, mt colMatchTarget) bool {
	gbID := a.ChildByKind(selID, googlesql.ASTNodeKindAstGroupBy)
	if gbID == sqlir.InvalidNode {
		return false
	}

	hasSubtotal := false
	plainMatchesTarget := false
	subtotalContainsTarget := false

	for item := a.Nodes[gbID].FirstChild; item != sqlir.InvalidNode; item = a.Nodes[item].NextSibling {
		if a.Kind(item) != googlesql.ASTNodeKindAstGroupingItem {
			continue
		}

		child := a.Nodes[item].FirstChild
		if child == sqlir.InvalidNode {
			continue
		}

		switch a.Kind(child) {
		case googlesql.ASTNodeKindAstRollup,
			googlesql.ASTNodeKindAstCube,
			googlesql.ASTNodeKindAstGroupingSetList:
			hasSubtotal = true
			if subtreeMatchesTarget(a, child, mt) {
				subtotalContainsTarget = true
			}
		default:
			if exprMatchesTarget(a, child, mt) {
				plainMatchesTarget = true
			}
		}
	}

	if !hasSubtotal {
		return false
	}

	return !plainMatchesTarget || subtotalContainsTarget
}

func subtreeMatchesTarget(a *sqlir.FlatAST, rootID uint32, mt colMatchTarget) bool {
	end := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < end; i++ {
		if exprMatchesTarget(a, i, mt) {
			return true
		}
	}

	return false
}

func (c *nonNullQueryChecker) fromClauseGuaranteesTargetNotNull(fromID uint32, mt colMatchTarget) bool {
	var sources []fromTableSource
	innerJoinRejects := false
	c.collectFromSourcesAndInnerJoinChecks(fromID, false, mt, &sources, &innerJoinRejects)
	if innerJoinRejects {
		return true
	}

	if len(mt.parts) == 0 || len(mt.parts) > 2 {
		return false
	}

	src, colName, ok := resolveTargetFromSource(sources, mt.parts)
	if !ok || src.nullified || src.hasModifier {
		return false
	}

	return c.tableSourceColumnNonNull(src.nodeID, colName)
}

func (c *nonNullQueryChecker) collectFromSourcesAndInnerJoinChecks(
	nodeID uint32,
	nullified bool,
	mt colMatchTarget,
	sources *[]fromTableSource,
	innerJoinRejects *bool,
) {
	a := c.a
	if nodeID == sqlir.InvalidNode {
		return
	}

	switch a.Kind(nodeID) {
	case googlesql.ASTNodeKindAstFromClause:
		for ch := a.Nodes[nodeID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
			c.collectFromSourcesAndInnerJoinChecks(ch, nullified, mt, sources, innerJoinRejects)
		}

	case googlesql.ASTNodeKindAstParenthesizedJoin:
		hasMod := tableExprHasNullifyingModifier(a, nodeID)
		for ch := a.Nodes[nodeID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
			if isJoinOperandKind(a.Kind(ch)) && !isPostfixTableOperatorKind(a.Kind(ch)) {
				c.collectFromSourcesAndInnerJoinChecks(ch, nullified || hasMod, mt, sources, innerJoinRejects)
			}
		}

	case googlesql.ASTNodeKindAstJoin:
		c.collectJoinSourcesAndChecks(nodeID, nullified, mt, sources, innerJoinRejects)

	case googlesql.ASTNodeKindAstTablePathExpression:
		alias := extractNodeAlias(a, nodeID)
		if alias == "" && !isUnnestTableExpr(a, nodeID) {
			alias = pathTail(a.PathParts(a.ChildByKind(nodeID, googlesql.ASTNodeKindAstPathExpression)))
		}
		*sources = append(*sources, fromTableSource{
			nodeID:      nodeID,
			alias:       strings.ToLower(alias),
			nullified:   nullified,
			hasModifier: isUnnestTableExpr(a, nodeID) || tableExprHasNullifyingModifier(a, nodeID),
		})

	case googlesql.ASTNodeKindAstTableSubquery:
		*sources = append(*sources, fromTableSource{
			nodeID:      nodeID,
			alias:       strings.ToLower(extractNodeAlias(a, nodeID)),
			nullified:   nullified,
			hasModifier: tableExprHasNullifyingModifier(a, nodeID),
		})

	default:
		// Any other table source (UNNEST, TVF, GRAPH_TABLE, etc.) is recorded as opaque
		// so len(sources) reflects all relations in FROM.
		*sources = append(*sources, fromTableSource{
			nodeID:      nodeID,
			alias:       strings.ToLower(extractNodeAlias(a, nodeID)),
			nullified:   nullified,
			hasModifier: true,
		})
	}
}

func (c *nonNullQueryChecker) collectJoinSourcesAndChecks(
	joinID uint32,
	nullified bool,
	mt colMatchTarget,
	sources *[]fromTableSource,
	innerJoinRejects *bool,
) {
	a := c.a
	var operands [2]uint32
	opCount := 0
	for ch := a.Nodes[joinID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if isJoinOperandKind(a.Kind(ch)) {
			if opCount < 2 {
				operands[opCount] = ch
			}
			opCount++
		}
	}

	lhsNull, rhsNull, isOuter := joinSideNullification(a.Payload(joinID), nullified)
	if opCount >= 1 {
		c.collectFromSourcesAndInnerJoinChecks(operands[0], lhsNull, mt, sources, innerJoinRejects)
	}
	if opCount >= 2 {
		c.collectFromSourcesAndInnerJoinChecks(operands[1], rhsNull, mt, sources, innerJoinRejects)
	}

	if nullified || isOuter || *innerJoinRejects {
		return
	}

	if onID := a.ChildByKind(joinID, googlesql.ASTNodeKindAstOnClause); onID != sqlir.InvalidNode {
		if clauseAssertsTargetNotNull(a, onID, mt) {
			*innerJoinRejects = true

			return
		}
	}

	if usingID := a.ChildByKind(joinID, googlesql.ASTNodeKindAstUsingClause); usingID != sqlir.InvalidNode {
		if usingClauseMatchesTarget(a, joinID, usingID, mt) {
			*innerJoinRejects = true
		}
	}
}

func usingClauseMatchesTarget(a *sqlir.FlatAST, joinID, usingID uint32, mt colMatchTarget) bool {
	if len(mt.parts) == 0 || len(mt.parts) > 2 {
		return false
	}

	colName := mt.parts[len(mt.parts)-1]
	if !usingClauseHasColumn(a, usingID, colName) {
		return false
	}

	if len(mt.parts) == 1 {
		return true
	}

	joinAliases := relationAliases(a, joinID)
	_, ok := joinAliases[strings.ToLower(mt.parts[0])]

	return ok
}

func joinSideNullification(payload string, parentNullified bool) (lhsNull, rhsNull, isOuter bool) {
	lhsNull = parentNullified
	rhsNull = parentNullified
	for tok := range strings.SplitSeq(payload, ", ") {
		switch tok {
		case "LEFT":
			rhsNull = true
			isOuter = true
		case "RIGHT":
			lhsNull = true
			isOuter = true
		case "FULL":
			lhsNull = true
			rhsNull = true
			isOuter = true
		default:
		}
	}

	return lhsNull, rhsNull, isOuter
}

func tableExprHasNullifyingModifier(a *sqlir.FlatAST, nodeID uint32) bool {
	for ch := a.Nodes[nodeID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstPivotClause,
			googlesql.ASTNodeKindAstUnpivotClause,
			googlesql.ASTNodeKindAstMatchRecognizeClause:
			return true
		default:
		}
	}

	return false
}

func resolveTargetFromSource(sources []fromTableSource, parts []string) (fromTableSource, string, bool) {
	if len(parts) == 1 {
		if len(sources) != 1 {
			return fromTableSource{}, "", false
		}

		return sources[0], parts[0], true
	}

	qual := strings.ToLower(parts[0])
	colName := parts[1]
	matchedIdx := -1
	for i, src := range sources {
		if src.alias != "" && src.alias == qual {
			if matchedIdx >= 0 {
				return fromTableSource{}, "", false
			}
			matchedIdx = i
		}
	}

	if matchedIdx < 0 {
		return fromTableSource{}, "", false
	}

	return sources[matchedIdx], colName, true
}

func (c *nonNullQueryChecker) tableSourceColumnNonNull(srcNodeID uint32, colName string) bool {
	a := c.a
	switch a.Kind(srcNodeID) {
	case googlesql.ASTNodeKindAstTableSubquery:
		qID := a.ChildByKind(srcNodeID, googlesql.ASTNodeKindAstQuery)
		if qID == sqlir.InvalidNode {
			return false
		}

		return c.queryOutputColNonNull(qID, nonNullTarget{byPos: false, name: colName})

	case googlesql.ASTNodeKindAstTablePathExpression:
		pathID := a.ChildByKind(srcNodeID, googlesql.ASTNodeKindAstPathExpression)
		if pathID == sqlir.InvalidNode {
			return false
		}

		parts := a.PathParts(pathID)
		if len(parts) != 1 {
			return false
		}

		cte, ok := a.Scope().LookupCTE(parts[0], srcNodeID)
		if !ok || cte.QueryNode == sqlir.InvalidNode {
			return false
		}

		return c.queryOutputColNonNull(cte.QueryNode, nonNullTarget{byPos: false, name: colName})

	default:
		return false
	}
}

func isNonNullASTExpr(a *sqlir.FlatAST, exprID uint32) bool {
	if a == nil || exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstStringLiteral,
		googlesql.ASTNodeKindAstBytesLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBignumericLiteral,
		googlesql.ASTNodeKindAstDateOrTimeLiteral:
		return true

	case googlesql.ASTNodeKindAstCastExpression:
		if (a.Nodes[exprID].Flags & sqlir.FlagSafeCast) != 0 {
			return false
		}

		return isNonNullASTExpr(a, a.Nodes[exprID].FirstChild)

	case googlesql.ASTNodeKindAstFunctionCall:
		return isNonNullFuncCall(a, exprID)

	case googlesql.ASTNodeKindAstAnalyticFunctionCall:
		fnID := a.ChildByKind(exprID, googlesql.ASTNodeKindAstFunctionCall)
		if fnID == sqlir.InvalidNode {
			return false
		}
		fnName, _ := functionCallNameAndArgs(a, fnID)

		return isAlwaysNonNullWindowFunc(fnName)

	case googlesql.ASTNodeKindAstCaseNoValueExpression,
		googlesql.ASTNodeKindAstCaseValueExpression:
		return isNonNullCaseExpr(a, exprID)

	default:
		return false
	}
}

func isNonNullFuncCall(a *sqlir.FlatAST, fnID uint32) bool {
	fnName, args := functionCallNameAndArgs(a, fnID)
	switch fnName {
	case "COALESCE", "IFNULL":
		if len(args) < 2 {
			return false
		}
		for _, arg := range args {
			if isNonNullASTExpr(a, arg) {
				return true
			}
		}

		return false

	case "IF":
		return len(args) == 3 && isNonNullASTExpr(a, args[1]) && isNonNullASTExpr(a, args[2])

	case "GENERATE_UUID":
		return len(args) == 0

	case "CURRENT_DATE", "CURRENT_DATETIME", "CURRENT_TIME", "CURRENT_TIMESTAMP":
		if len(args) == 0 {
			return true
		}

		return len(args) == 1 && isNonNullASTExpr(a, args[0])

	default:
		return isAlwaysNonNullAggFunc(fnName)
	}
}

func isAlwaysNonNullAggFunc(fnName string) bool {
	return fnName == "COUNT" || fnName == "COUNTIF"
}

func isAlwaysNonNullWindowFunc(fnName string) bool {
	switch fnName {
	case "COUNT", "COUNTIF", "ROW_NUMBER", "RANK", "DENSE_RANK":
		return true
	default:
		return false
	}
}

func isNonNullCaseExpr(a *sqlir.FlatAST, caseID uint32) bool {
	kids := m3bChildren(a, caseID)
	isValue := a.Kind(caseID) == googlesql.ASTNodeKindAstCaseValueExpression
	if !caseHasElse(isValue, len(kids)) {
		return false
	}

	start := 1
	if isValue {
		start = 2
	}
	for i := start; i < len(kids)-1; i += 2 {
		if !isNonNullASTExpr(a, kids[i]) {
			return false
		}
	}

	return isNonNullASTExpr(a, kids[len(kids)-1])
}

func clauseAssertsTargetNotNull(a *sqlir.FlatAST, clauseID uint32, mt colMatchTarget) bool {
	if a == nil || clauseID == sqlir.InvalidNode {
		return false
	}

	pred := a.Nodes[clauseID].FirstChild
	if pred == sqlir.InvalidNode {
		return false
	}

	return (evalPredWhenTargetNull(a, pred, mt) & tvTrue) == 0
}

func evalPredWhenTargetNull(a *sqlir.FlatAST, exprID uint32, mt colMatchTarget) tvMask {
	if exprID == sqlir.InvalidNode {
		return tvAny
	}

	if exprIsNullWhenTargetNull(a, exprID, mt) {
		return tvNull
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstAndExpr:
		res := tvTrue
		for ch := a.Nodes[exprID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
			res = andMask(res, evalPredWhenTargetNull(a, ch, mt))
		}

		return res

	case googlesql.ASTNodeKindAstOrExpr:
		res := tvFalse
		for ch := a.Nodes[exprID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
			res = orMask(res, evalPredWhenTargetNull(a, ch, mt))
		}

		return res

	case googlesql.ASTNodeKindAstUnaryExpression:
		return evalUnaryWhenTargetNull(a, exprID, mt)

	case googlesql.ASTNodeKindAstBinaryExpression:
		return evalBinaryWhenTargetNull(a, exprID, mt)

	case googlesql.ASTNodeKindAstBetweenExpression:
		return evalBetweenWhenTargetNull(a, exprID, mt)

	case googlesql.ASTNodeKindAstInExpression:
		return evalInWhenTargetNull(a, exprID, mt)

	case googlesql.ASTNodeKindAstLikeExpression:
		return evalLikeWhenTargetNull(a, exprID, mt)

	default:
		return tvAny
	}
}

func evalUnaryWhenTargetNull(a *sqlir.FlatAST, exprID uint32, mt colMatchTarget) tvMask {
	child := a.Nodes[exprID].FirstChild
	if child == sqlir.InvalidNode {
		return tvAny
	}

	switch a.Payload(exprID) {
	case "NOT":
		return notMask(evalPredWhenTargetNull(a, child, mt))
	case "IS UNKNOWN":
		return isNullMask(evalPredWhenTargetNull(a, child, mt))
	case "IS NOT UNKNOWN":
		return notMask(isNullMask(evalPredWhenTargetNull(a, child, mt)))
	default:
		return tvAny
	}
}

func evalBinaryWhenTargetNull(a *sqlir.FlatAST, exprID uint32, mt colMatchTarget) tvMask {
	lhs := a.Nodes[exprID].FirstChild
	if lhs == sqlir.InvalidNode {
		return tvAny
	}

	rhs := a.Nodes[lhs].NextSibling
	if rhs == sqlir.InvalidNode {
		return tvAny
	}

	switch a.Payload(exprID) {
	case "=", "!=", "<>", "<", "<=", ">", ">=", "LIKE", "NOT LIKE":
		if exprIsNullWhenTargetNull(a, lhs, mt) || exprIsNullWhenTargetNull(a, rhs, mt) {
			return tvNull
		}

		return tvAny

	case "IS", "IS NOT":
		return evalIsExprWhenTargetNull(a, exprID, lhs, rhs, mt)

	case "IS NOT DISTINCT FROM":
		if (exprIsNullWhenTargetNull(a, lhs, mt) && isNonNullASTExpr(a, rhs)) ||
			(exprIsNullWhenTargetNull(a, rhs, mt) && isNonNullASTExpr(a, lhs)) {
			return tvFalse
		}

		return tvAny

	default:
		return tvAny
	}
}

func evalIsExprWhenTargetNull(a *sqlir.FlatAST, exprID, lhs, rhs uint32, mt colMatchTarget) tvMask {
	var base tvMask
	switch a.Kind(rhs) {
	case googlesql.ASTNodeKindAstNullLiteral:
		base = isNullMask(evalPredWhenTargetNull(a, lhs, mt))
	case googlesql.ASTNodeKindAstBooleanLiteral:
		val, ok := st02BoolValue(a, rhs)
		if !ok {
			return tvAny
		}
		lhsMask := evalPredWhenTargetNull(a, lhs, mt)
		if val {
			base = isTrueMask(lhsMask)
		} else {
			base = isFalseMask(lhsMask)
		}
	default:
		return tvAny
	}

	if a.Payload(exprID) == "IS NOT" {
		return notMask(base)
	}

	return base
}

func evalBetweenWhenTargetNull(a *sqlir.FlatAST, exprID uint32, mt colMatchTarget) tvMask {
	lhs := a.Nodes[exprID].FirstChild
	if lhs == sqlir.InvalidNode {
		return tvAny
	}

	low := a.Nodes[lhs].NextSibling
	if low == sqlir.InvalidNode {
		return tvAny
	}

	high := a.Nodes[low].NextSibling
	if high == sqlir.InvalidNode {
		return tvAny
	}

	lhsNull := exprIsNullWhenTargetNull(a, lhs, mt)
	ge := tvAny
	if lhsNull || exprIsNullWhenTargetNull(a, low, mt) {
		ge = tvNull
	}
	le := tvAny
	if lhsNull || exprIsNullWhenTargetNull(a, high, mt) {
		le = tvNull
	}

	res := andMask(ge, le)
	if (a.Nodes[exprID].Flags & sqlir.FlagIsNot) != 0 {
		return notMask(res)
	}

	return res
}

func evalInWhenTargetNull(a *sqlir.FlatAST, exprID uint32, mt colMatchTarget) tvMask {
	lhs := a.Nodes[exprID].FirstChild
	if lhs == sqlir.InvalidNode || !exprIsNullWhenTargetNull(a, lhs, mt) {
		return tvAny
	}

	// Non-empty literal IN list: NULL IN (e1, ...) is always NULL, so both IN and NOT IN are NULL.
	if inList := a.ChildByKind(exprID, googlesql.ASTNodeKindAstInList); inList != sqlir.InvalidNode &&
		a.Nodes[inList].FirstChild != sqlir.InvalidNode {
		return tvNull
	}

	// Subquery or UNNEST IN may be empty: NULL IN <empty> is FALSE, so NULL NOT IN <empty> is TRUE.
	res := tvFalse | tvNull
	if (a.Nodes[exprID].Flags & sqlir.FlagIsNot) != 0 {
		return notMask(res)
	}

	return res
}

func evalLikeWhenTargetNull(a *sqlir.FlatAST, exprID uint32, mt colMatchTarget) tvMask {
	lhs := a.Nodes[exprID].FirstChild
	if lhs == sqlir.InvalidNode || !exprIsNullWhenTargetNull(a, lhs, mt) {
		return tvAny
	}

	if inList := a.ChildByKind(exprID, googlesql.ASTNodeKindAstInList); inList != sqlir.InvalidNode &&
		a.Nodes[inList].FirstChild != sqlir.InvalidNode {
		return tvNull
	}

	opID := a.ChildByKind(exprID, googlesql.ASTNodeKindAstAnySomeAllOp)
	if opID != sqlir.InvalidNode && (a.Payload(opID) == "ANY" || a.Payload(opID) == "SOME") {
		res := tvFalse | tvNull
		if (a.Nodes[exprID].Flags & sqlir.FlagIsNot) != 0 {
			return notMask(res)
		}

		return res
	}

	return tvAny
}

// exprIsNullWhenTargetNull reports whether exprID is guaranteed to evaluate to
// SQL NULL whenever the target column/expression evaluates to SQL NULL.
func exprIsNullWhenTargetNull(a *sqlir.FlatAST, exprID uint32, mt colMatchTarget) bool {
	if exprID == sqlir.InvalidNode {
		return false
	}

	if exprMatchesTarget(a, exprID, mt) {
		return true
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstCastExpression:
		return exprIsNullWhenTargetNull(a, a.Nodes[exprID].FirstChild, mt)

	case googlesql.ASTNodeKindAstExtractExpression:
		partID := a.Nodes[exprID].FirstChild
		if partID == sqlir.InvalidNode {
			return false
		}

		return exprIsNullWhenTargetNull(a, a.Nodes[partID].NextSibling, mt)

	case googlesql.ASTNodeKindAstUnaryExpression:
		switch a.Payload(exprID) {
		case "+", "-", "~":
			return exprIsNullWhenTargetNull(a, a.Nodes[exprID].FirstChild, mt)
		default:
			return false
		}

	case googlesql.ASTNodeKindAstBinaryExpression:
		switch a.Payload(exprID) {
		case "+", "-", "*", "/", "||", "&", "|", "^":
			lhs := a.Nodes[exprID].FirstChild
			if lhs == sqlir.InvalidNode {
				return false
			}
			rhs := a.Nodes[lhs].NextSibling

			return exprIsNullWhenTargetNull(a, lhs, mt) || exprIsNullWhenTargetNull(a, rhs, mt)
		default:
			return false
		}

	case googlesql.ASTNodeKindAstFunctionCall:
		return strictFuncIsNullWhenTargetNull(a, exprID, mt)

	default:
		return false
	}
}

func strictFuncIsNullWhenTargetNull(a *sqlir.FlatAST, fnID uint32, mt colMatchTarget) bool {
	if (a.Nodes[fnID].Flags & sqlir.FlagChainedCall) != 0 {
		return false
	}

	fnName, args := functionCallNameAndArgs(a, fnID)
	fnName = strings.TrimPrefix(fnName, "SAFE.")
	if fnName == "" || len(args) == 0 {
		return false
	}

	if fnName == "NULLIF" {
		return exprIsNullWhenTargetNull(a, args[0], mt)
	}

	if !isStrictNullScalarFunc(fnName) {
		return false
	}

	for _, arg := range args {
		if a.Kind(arg) == googlesql.ASTNodeKindAstNamedArgument {
			continue
		}
		if exprIsNullWhenTargetNull(a, arg, mt) {
			return true
		}
	}

	return false
}

func isStrictNullScalarFunc(name string) bool {
	switch name {
	case "LOWER", "UPPER", "TRIM", "LTRIM", "RTRIM",
		"LENGTH", "CHAR_LENGTH", "CHARACTER_LENGTH", "BYTE_LENGTH",
		"SUBSTR", "SUBSTRING", "LEFT", "RIGHT",
		"STARTS_WITH", "ENDS_WITH", "STRPOS", "CONTAINS_SUBSTR",
		"REGEXP_CONTAINS", "REGEXP_EXTRACT", "REGEXP_REPLACE",
		"REPLACE", "REVERSE", "LPAD", "RPAD", "SPLIT", "CONCAT", "ASCII", "UNICODE",
		"DATE", "DATETIME", "TIMESTAMP", "TIME",
		"DATE_TRUNC", "DATETIME_TRUNC", "TIMESTAMP_TRUNC", "TIME_TRUNC",
		"DATE_ADD", "DATE_SUB", "DATE_DIFF",
		"DATETIME_ADD", "DATETIME_SUB", "DATETIME_DIFF",
		"TIMESTAMP_ADD", "TIMESTAMP_SUB", "TIMESTAMP_DIFF",
		"TIME_ADD", "TIME_SUB", "TIME_DIFF",
		"PARSE_DATE", "PARSE_DATETIME", "PARSE_TIMESTAMP", "PARSE_TIME",
		"FORMAT_DATE", "FORMAT_DATETIME", "FORMAT_TIMESTAMP", "FORMAT_TIME",
		"UNIX_DATE", "UNIX_SECONDS", "UNIX_MILLIS", "UNIX_MICROS",
		"TIMESTAMP_SECONDS", "TIMESTAMP_MILLIS", "TIMESTAMP_MICROS",
		"ABS", "SIGN", "FLOOR", "CEIL", "CEILING", "ROUND", "TRUNC",
		"MOD", "DIV", "SAFE_DIVIDE", "SAFE_ADD", "SAFE_SUBTRACT", "SAFE_MULTIPLY", "SAFE_NEGATE",
		"SQRT", "POW", "POWER", "EXP", "LN", "LOG", "LOG10",
		"IS_NAN", "IS_INF", "ARRAY_LENGTH":
		return true
	default:
		return false
	}
}

func exprMatchesTarget(a *sqlir.FlatAST, exprID uint32, mt colMatchTarget) bool {
	if exprID == sqlir.InvalidNode {
		return false
	}

	if mt.exprID != sqlir.InvalidNode &&
		int(exprID) < len(a.ExprHashes) && int(mt.exprID) < len(a.ExprHashes) &&
		a.ExprHashes[exprID] != 0 && a.ExprHashes[exprID] == a.ExprHashes[mt.exprID] {
		return true
	}

	if len(mt.parts) == 0 {
		return false
	}

	p1, ok := columnRefParts(a, exprID)
	if !ok {
		return false
	}

	return colPartsMatchInScope(p1, mt.parts, mt.fromAliases, mt.checkAliases)
}

func colPartsMatchInScope(p1, p2 []string, fromAliases map[string]struct{}, checkAliases bool) bool {
	if len(p1) == 0 || len(p2) == 0 || !strings.EqualFold(p1[len(p1)-1], p2[len(p2)-1]) {
		return false
	}

	if len(p1) >= 2 && len(p2) >= 2 {
		if len(p1) != len(p2) {
			return false
		}
		for i := range p1 {
			if !strings.EqualFold(p1[i], p2[i]) {
				return false
			}
		}

		return true
	}

	if len(p1) == 1 && len(p2) == 1 {
		return true
	}

	// One side is qualified and the other is unqualified: only match if the
	// qualified side is a 2-part table_alias.col whose alias is bound in FROM
	// (preventing correlated outer refs or struct field accesses from matching).
	qual := p1
	if len(p2) > len(p1) {
		qual = p2
	}
	if len(qual) != 2 {
		return false
	}
	if !checkAliases {
		return true
	}

	_, ok := fromAliases[strings.ToLower(qual[0])]

	return ok
}
