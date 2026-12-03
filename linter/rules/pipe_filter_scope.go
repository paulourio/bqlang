package rules

import (
	"maps"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
)

type pipeFilterState struct {
	cols           map[string]struct{}
	shadowedUnqual map[string]struct{}
	activeAlias    string
}

func (s pipeFilterState) clone() pipeFilterState {
	var cols map[string]struct{}
	if len(s.cols) > 0 {
		cols = maps.Clone(s.cols)
	}

	var shadowed map[string]struct{}
	if len(s.shadowedUnqual) > 0 {
		shadowed = maps.Clone(s.shadowedUnqual)
	}

	return pipeFilterState{
		cols:           cols,
		shadowedUnqual: shadowed,
		activeAlias:    s.activeAlias,
	}
}

func (s pipeFilterState) hasCol(name string) bool {
	if len(s.cols) == 0 || name == "" {
		return false
	}

	_, ok := s.cols[strings.ToLower(name)]

	return ok
}

func initialPipeFilterState(a *sqlir.FlatAST, startID uint32, targetNames []string) pipeFilterState {
	cols := make(map[string]struct{}, len(targetNames))
	for _, t := range targetNames {
		if lower := strings.ToLower(t); lower != "" {
			cols[lower] = struct{}{}
		}
	}

	alias := strings.ToLower(extractNodeAlias(a, startID))
	if alias == "" {
		if pathID := a.ChildByKind(startID, googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
			alias = strings.ToLower(pathTail(splitQualifiedParts(a.PathParts(pathID))))
		}
	}

	return pipeFilterState{
		cols:        cols,
		activeAlias: alias,
	}
}

func enclosingWhereOrPipeHasIdent(a *sqlir.FlatAST, startID uint32, targetNames ...string) bool {
	if a == nil || startID == sqlir.InvalidNode || len(targetNames) == 0 {
		return false
	}

	state := initialPipeFilterState(a, startID, targetNames)
	prevChild := sqlir.InvalidNode
	for cur := startID; cur != sqlir.InvalidNode; prevChild, cur = cur, a.Nodes[cur].Parent {
		matched, cont, nextState := stepEnclosingScopeWhereHasIdent(a, cur, prevChild, state)
		if matched {
			return true
		}

		if !cont || len(nextState.cols) == 0 {
			return false
		}

		state = nextState
	}

	return false
}

func stepEnclosingScopeWhereHasIdent(
	a *sqlir.FlatAST,
	cur, prevChild uint32,
	state pipeFilterState,
) (matched, cont bool, nextState pipeFilterState) {
	switch a.Kind(cur) {
	case googlesql.ASTNodeKindAstSelect:
		if subtreeContainsTrackedIdent(a, a.ChildByKind(cur, googlesql.ASTNodeKindAstWhereClause), state) {
			return true, false, state
		}

		if selectHasNonPushdownWindowOrAggClause(a, cur) {
			return false, false, pipeFilterState{}
		}

		return false, true, applySelectProjectionToFilterState(a, cur, state)

	case googlesql.ASTNodeKindAstTableClause:
		if subtreeContainsTrackedIdent(a, a.ChildByKind(cur, googlesql.ASTNodeKindAstWhereClause), state) {
			return true, false, state
		}

		return false, false, state

	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
		firstStage := a.Nodes[cur].FirstChild
		if prevChild != sqlir.InvalidNode {
			firstStage = a.Nodes[prevChild].NextSibling
		}

		ok, outState := subpipelineStagesWhereHasIdentState(a, firstStage, state)
		if ok {
			return true, false, outState
		}

		return false, a.Kind(cur) != googlesql.ASTNodeKindAstQuery, outState

	case googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstWithClauseEntry,
		googlesql.ASTNodeKindAstAliasedQuery,
		googlesql.ASTNodeKindAstSetOperation,
		googlesql.ASTNodeKindAstPipeTee,
		googlesql.ASTNodeKindAstPipeFork,
		googlesql.ASTNodeKindAstPipeLog,
		googlesql.ASTNodeKindAstPipeRecursiveUnion,
		googlesql.ASTNodeKindAstPipeSetOperation:
		return false, false, state

	default:
		return false, true, state
	}
}

func selectHasNonPushdownWindowOrAggClause(a *sqlir.FlatAST, selID uint32) bool {
	if a == nil || selID == sqlir.InvalidNode {
		return false
	}

	if a.ChildByKind(selID, googlesql.ASTNodeKindAstQualify) != sqlir.InvalidNode ||
		a.ChildByKind(selID, googlesql.ASTNodeKindAstGroupBy) != sqlir.InvalidNode ||
		a.ChildByKind(selID, googlesql.ASTNodeKindAstHaving) != sqlir.InvalidNode ||
		a.ChildByKind(selID, googlesql.ASTNodeKindAstWindowClause) != sqlir.InvalidNode {
		return true
	}

	return selectHasDirectAnalyticCall(a, selID)
}

func selectHasDirectAnalyticCall(a *sqlir.FlatAST, rootID uint32) bool {
	if a == nil || rootID == sqlir.InvalidNode {
		return false
	}

	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID + 1; i < subEnd; {
		kind := a.Kind(i)
		if isSubqueryBoundaryKind(kind) {
			i = a.Nodes[i].SubtreeEnd

			continue
		}

		if kind == googlesql.ASTNodeKindAstAnalyticFunctionCall {
			return true
		}

		i++
	}

	return false
}

func subpipelineStagesWhereHasIdentState(
	a *sqlir.FlatAST,
	firstStage uint32,
	state pipeFilterState,
) (bool, pipeFilterState) {
	for c := firstStage; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if len(state.cols) == 0 {
			return false, state
		}

		matched, cont, nextState := stepSubpipelineStageWhereHasIdentState(a, c, state)
		if matched {
			return true, nextState
		}

		if !cont {
			return false, nextState
		}

		state = nextState
	}

	return false, state
}

func stepSubpipelineStageWhereHasIdentState(
	a *sqlir.FlatAST,
	c uint32,
	state pipeFilterState,
) (matched, cont bool, nextState pipeFilterState) {
	switch a.Kind(c) {
	case googlesql.ASTNodeKindAstPipeWhere:
		if selectHasDirectAnalyticCall(a, c) {
			return false, false, pipeFilterState{}
		}

		if subtreeContainsTrackedIdent(a, c, state) {
			return true, false, state
		}

	case googlesql.ASTNodeKindAstSubpipeline:
		var ok bool
		ok, state = subpipelineStagesWhereHasIdentState(a, a.Nodes[c].FirstChild, state)
		if ok {
			return true, false, state
		}

	case googlesql.ASTNodeKindAstPipeIf:
		var ok bool
		ok, state = pipeIfWhereHasIdentState(a, c, state)
		if ok {
			return true, false, state
		}

	case googlesql.ASTNodeKindAstPipeTee,
		googlesql.ASTNodeKindAstPipeLog,
		googlesql.ASTNodeKindAstPipeJoin:
		// TEE/LOG side-effect subpipelines do not filter the main scan;
		// JOIN preserves LHS scan columns and activeAlias.

	case googlesql.ASTNodeKindAstPipeAs:
		state.activeAlias = strings.ToLower(extractNodeAlias(a, c))

	case googlesql.ASTNodeKindAstPipeDrop:
		state = applyPipeDropToFilterState(a, c, state)

	case googlesql.ASTNodeKindAstPipeRename:
		state = applyPipeRenameToFilterState(a, c, state)

	case googlesql.ASTNodeKindAstPipeSelect:
		selID := a.ChildByKind(c, googlesql.ASTNodeKindAstSelect)
		if selectHasNonPushdownWindowOrAggClause(a, selID) {
			return false, false, pipeFilterState{}
		}

		state = applySelectProjectionToFilterState(a, selID, state)

	case googlesql.ASTNodeKindAstPipeSet:
		if selectHasDirectAnalyticCall(a, c) {
			return false, false, pipeFilterState{}
		}

		state = applyPipeSetToFilterState(a, c, state)

	case googlesql.ASTNodeKindAstPipeExtend:
		selID := a.ChildByKind(c, googlesql.ASTNodeKindAstSelect)
		if selectHasNonPushdownWindowOrAggClause(a, selID) {
			return false, false, pipeFilterState{}
		}

		state = applyPipeExtendToFilterState(a, selID, state)

	case googlesql.ASTNodeKindAstOrderBy, googlesql.ASTNodeKindAstPipeOrderBy:
		if selectHasDirectAnalyticCall(a, c) {
			return false, false, pipeFilterState{}
		}

	case googlesql.ASTNodeKindAstLimitOffset,
		googlesql.ASTNodeKindAstPipeLimitOffset,
		googlesql.ASTNodeKindAstPipeTablesample,
		googlesql.ASTNodeKindAstPipeWindow,
		googlesql.ASTNodeKindAstPipeFork,
		googlesql.ASTNodeKindAstPipeRecursiveUnion,
		googlesql.ASTNodeKindAstPipeSetOperation,
		googlesql.ASTNodeKindAstPipeAggregate,
		googlesql.ASTNodeKindAstPipeCall,
		googlesql.ASTNodeKindAstPipePivot,
		googlesql.ASTNodeKindAstPipeUnpivot,
		googlesql.ASTNodeKindAstPipeMatchRecognize,
		googlesql.ASTNodeKindAstPipeDescribe,
		googlesql.ASTNodeKindAstPipeStaticDescribe,
		googlesql.ASTNodeKindAstPipeExportData,
		googlesql.ASTNodeKindAstPipeCreateTable,
		googlesql.ASTNodeKindAstPipeInsert:
		return false, false, pipeFilterState{}

	default:
	}

	return false, true, state
}

func pipeIfWhereHasIdentState(
	a *sqlir.FlatAST,
	pipeIfID uint32,
	state pipeFilterState,
) (bool, pipeFilterState) {
	hasBranch := false
	hasElse := false
	allSatisfied := true
	var unsatisfiedEndStates []pipeFilterState

	for ch := a.Nodes[pipeIfID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		var subID uint32
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstPipeIfCase:
			subID = a.ChildByKind(ch, googlesql.ASTNodeKindAstSubpipeline)
			if subID == sqlir.InvalidNode {
				return false, pipeFilterState{}
			}
		case googlesql.ASTNodeKindAstSubpipeline:
			hasElse = true
			subID = ch
		default:
			continue
		}

		hasBranch = true
		matched, endState := subpipelineStagesWhereHasIdentState(a, a.Nodes[subID].FirstChild, state.clone())
		if !matched {
			allSatisfied = false
			unsatisfiedEndStates = append(unsatisfiedEndStates, endState)
		}
	}

	if !hasBranch {
		return false, state
	}

	if hasElse && allSatisfied {
		return true, state
	}

	if !hasElse {
		unsatisfiedEndStates = append(unsatisfiedEndStates, state.clone())
	}

	return false, intersectPipeFilterStates(unsatisfiedEndStates)
}

func intersectPipeFilterStates(states []pipeFilterState) pipeFilterState {
	if len(states) == 0 {
		return pipeFilterState{}
	}

	outCols := make(map[string]struct{}, len(states[0].cols))
	for k := range states[0].cols {
		keep := true
		for _, st := range states[1:] {
			if _, ok := st.cols[k]; !ok {
				keep = false

				break
			}
		}

		if keep {
			outCols[k] = struct{}{}
		}
	}

	alias := states[0].activeAlias
	for _, st := range states[1:] {
		if st.activeAlias != alias {
			alias = ""

			break
		}
	}

	return pipeFilterState{
		cols:        outCols,
		activeAlias: alias,
	}
}

func applyPipeDropToFilterState(a *sqlir.FlatAST, dropID uint32, state pipeFilterState) pipeFilterState {
	idList := a.ChildByKind(dropID, googlesql.ASTNodeKindAstIdentifierList)
	if idList == sqlir.InvalidNode {
		return state
	}

	for ch := a.Nodes[idList].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) == googlesql.ASTNodeKindAstIdentifier {
			delete(state.cols, strings.ToLower(identValue(a, ch)))
		}
	}

	return state
}

func applyPipeRenameToFilterState(a *sqlir.FlatAST, renameID uint32, state pipeFilterState) pipeFilterState {
	renamedFrom := make(map[string]struct{})
	renamedTo := make(map[string]struct{})

	for item := a.Nodes[renameID].FirstChild; item != sqlir.InvalidNode; item = a.Nodes[item].NextSibling {
		if a.Kind(item) != googlesql.ASTNodeKindAstPipeRenameItem {
			continue
		}

		oldNode := a.Nodes[item].FirstChild
		if oldNode == sqlir.InvalidNode {
			continue
		}

		newNode := a.Nodes[oldNode].NextSibling
		if newNode == sqlir.InvalidNode {
			continue
		}

		oldName := strings.ToLower(identValue(a, oldNode))
		newName := strings.ToLower(identValue(a, newNode))
		if oldName == "" || newName == "" {
			continue
		}

		if state.hasCol(oldName) {
			renamedFrom[oldName] = struct{}{}
			renamedTo[newName] = struct{}{}
		} else {
			renamedFrom[newName] = struct{}{}
		}
	}

	for oldName := range renamedFrom {
		delete(state.cols, oldName)
	}

	for newName := range renamedTo {
		state.cols[newName] = struct{}{}
	}

	return state
}

func applyPipeSetToFilterState(a *sqlir.FlatAST, setID uint32, state pipeFilterState) pipeFilterState {
	for item := a.Nodes[setID].FirstChild; item != sqlir.InvalidNode; item = a.Nodes[item].NextSibling {
		if a.Kind(item) != googlesql.ASTNodeKindAstPipeSetItem {
			continue
		}

		colNode := a.Nodes[item].FirstChild
		if colNode == sqlir.InvalidNode || a.Kind(colNode) != googlesql.ASTNodeKindAstIdentifier {
			continue
		}

		colName := strings.ToLower(identValue(a, colNode))
		exprNode := a.Nodes[colNode].NextSibling
		if srcCol := directPassthroughColName(a, exprNode, state.activeAlias); srcCol != "" &&
			strings.EqualFold(srcCol, colName) {
			continue
		}

		delete(state.cols, colName)
	}

	return state
}

func applyPipeExtendToFilterState(a *sqlir.FlatAST, selID uint32, state pipeFilterState) pipeFilterState {
	if selID == sqlir.InvalidNode {
		return state
	}

	selListID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if selListID == sqlir.InvalidNode {
		return state
	}

	for col := a.Nodes[selListID].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
		if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		if alias := strings.ToLower(extractNodeAlias(a, col)); alias != "" {
			delete(state.cols, alias)
		}
	}

	return state
}

func applySelectProjectionToFilterState(a *sqlir.FlatAST, selID uint32, state pipeFilterState) pipeFilterState {
	if a == nil || selID == sqlir.InvalidNode || len(state.cols) == 0 {
		return pipeFilterState{}
	}

	if selAsID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs); selAsID != sqlir.InvalidNode {
		if a.ChildByKind(selAsID, googlesql.ASTNodeKindAstPathExpression) != sqlir.InvalidNode ||
			a.Payload(selAsID) != "as_mode=STRUCT" {
			return pipeFilterState{}
		}
	}

	selListID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if selListID == sqlir.InvalidNode {
		return pipeFilterState{}
	}

	newCols := make(map[string]struct{}, len(state.cols))
	var shadowed []string

	for col := a.Nodes[selListID].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
		if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		shadow := applySelectColToFilterState(a, col, state, newCols)
		if shadow != "" {
			shadowed = append(shadowed, shadow)
		}
	}

	for _, s := range shadowed {
		delete(newCols, s)
	}

	return pipeFilterState{
		cols:        newCols,
		activeAlias: "",
	}
}

func applySelectColToFilterState(
	a *sqlir.FlatAST,
	col uint32,
	state pipeFilterState,
	newCols map[string]struct{},
) string {
	exprID := selectColExprNode(a, col)
	if exprID == sqlir.InvalidNode {
		return ""
	}

	explicitAlias := strings.ToLower(extractNodeAlias(a, col))
	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstStar:
		for k := range state.cols {
			newCols[k] = struct{}{}
		}

	case googlesql.ASTNodeKindAstStarWithModifiers:
		copyUnmodifiedStarCols(a, exprID, state, newCols)

	case googlesql.ASTNodeKindAstDotStar:
		if dotStarMatchesActiveAlias(a, exprID, state.activeAlias) {
			for k := range state.cols {
				newCols[k] = struct{}{}
			}
		}

	case googlesql.ASTNodeKindAstDotStarWithModifiers:
		if dotStarMatchesActiveAlias(a, exprID, state.activeAlias) {
			copyUnmodifiedStarCols(a, exprID, state, newCols)
		}

	default:
		if srcCol := directPassthroughColName(a, exprID, state.activeAlias); srcCol != "" && state.hasCol(srcCol) {
			outName := strings.ToLower(srcCol)
			if explicitAlias != "" {
				outName = explicitAlias
			}

			newCols[outName] = struct{}{}

			return ""
		}

		return explicitAlias
	}

	return ""
}

func copyUnmodifiedStarCols(
	a *sqlir.FlatAST,
	starID uint32,
	state pipeFilterState,
	newCols map[string]struct{},
) {
	modID := a.ChildByKind(starID, googlesql.ASTNodeKindAstStarModifiers)
	for k := range state.cols {
		if !starModifiersRemoveOrReplace(a, modID, k, state.activeAlias) {
			newCols[k] = struct{}{}
		}
	}
}

func starModifiersRemoveOrReplace(a *sqlir.FlatAST, modID uint32, colName, activeAlias string) bool {
	if modID == sqlir.InvalidNode {
		return false
	}

	if starModifiersExcludeName(a, modID, colName) {
		return true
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
		if alias == sqlir.InvalidNode || !strings.EqualFold(identValue(a, alias), colName) {
			continue
		}

		srcCol := directPassthroughColName(a, expr, activeAlias)
		if !strings.EqualFold(srcCol, colName) {
			return true
		}
	}

	return false
}

func dotStarMatchesActiveAlias(a *sqlir.FlatAST, starID uint32, activeAlias string) bool {
	if activeAlias == "" {
		return false
	}

	first := a.Nodes[starID].FirstChild
	if first == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(first) {
	case googlesql.ASTNodeKindAstIdentifier:
		return strings.EqualFold(identValue(a, first), activeAlias)
	case googlesql.ASTNodeKindAstPathExpression:
		parts := unquotePathParts(a.PathParts(first))

		return len(parts) == 1 && strings.EqualFold(parts[0], activeAlias)
	default:
		return false
	}
}

func directPassthroughColName(a *sqlir.FlatAST, exprID uint32, activeAlias string) string {
	if a == nil || exprID == sqlir.InvalidNode {
		return ""
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstIdentifier:
		return identValue(a, exprID)
	case googlesql.ASTNodeKindAstPathExpression:
		parts := unquotePathParts(a.PathParts(exprID))
		switch len(parts) {
		case 1:
			return parts[0]
		case 2:
			if activeAlias != "" && strings.EqualFold(parts[0], activeAlias) {
				return parts[1]
			}
		default:
		}
	default:
	}

	return ""
}

func unquotePathParts(parts []string) []string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.Trim(p, "`"))
	}

	return out
}

func subtreeContainsTrackedIdent(a *sqlir.FlatAST, rootID uint32, state pipeFilterState) bool {
	if a == nil || rootID == sqlir.InvalidNode || len(state.cols) == 0 {
		return false
	}

	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < subEnd; {
		matched, next := stepSubtreeTrackedIdent(a, i, state)
		if matched {
			return true
		}

		i = next
	}

	return false
}

func stepSubtreeTrackedIdent(a *sqlir.FlatAST, i uint32, state pipeFilterState) (matched bool, next uint32) {
	kind := a.Kind(i)
	if isSubqueryBoundaryKind(kind) {
		return false, a.Nodes[i].SubtreeEnd
	}

	switch kind {
	case googlesql.ASTNodeKindAstWithExpression:
		return withExprContainsTrackedIdent(a, i, state), a.Nodes[i].SubtreeEnd

	case googlesql.ASTNodeKindAstLambda:
		return lambdaContainsTrackedIdent(a, i, state), a.Nodes[i].SubtreeEnd

	case googlesql.ASTNodeKindAstPathExpression:
		if pathExprIsTrackedCol(a, i, state) {
			return true, a.Nodes[i].SubtreeEnd
		}

		return false, a.Nodes[i].SubtreeEnd

	default:
		return false, i + 1
	}
}

func pathExprIsTrackedCol(a *sqlir.FlatAST, pathID uint32, state pipeFilterState) bool {
	p := a.Nodes[pathID].Parent
	if p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstFunctionCall && a.Nodes[p].FirstChild == pathID {
		return false
	}

	return matchingTrackedPathCol(unquotePathParts(a.PathParts(pathID)), state) != ""
}

func withExprContainsTrackedIdent(a *sqlir.FlatAST, withID uint32, state pipeFilterState) bool {
	varList := a.Nodes[withID].FirstChild
	if varList == sqlir.InvalidNode {
		return false
	}

	innerState := state.clone()
	if a.Kind(varList) == googlesql.ASTNodeKindAstSelectList {
		for col := a.Nodes[varList].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
			if withExprColMatchesTrackedIdent(a, col, &innerState) {
				return true
			}
		}
	}

	return subtreeContainsTrackedIdent(a, a.Nodes[varList].NextSibling, innerState)
}

func withExprColMatchesTrackedIdent(a *sqlir.FlatAST, col uint32, state *pipeFilterState) bool {
	if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
		return false
	}

	for c := a.Nodes[col].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstAlias && subtreeContainsTrackedIdent(a, c, *state) {
			return true
		}
	}

	if alias := strings.ToLower(extractNodeAlias(a, col)); alias != "" {
		if state.shadowedUnqual == nil {
			state.shadowedUnqual = make(map[string]struct{})
		}
		state.shadowedUnqual[alias] = struct{}{}
	}

	return false
}

func lambdaContainsTrackedIdent(a *sqlir.FlatAST, lambdaID uint32, state pipeFilterState) bool {
	argList := a.Nodes[lambdaID].FirstChild
	if argList == sqlir.InvalidNode {
		return false
	}

	innerState := state.clone()
	subEnd := a.Nodes[argList].SubtreeEnd
	for i := argList; i < subEnd; i++ {
		if a.Kind(i) == googlesql.ASTNodeKindAstIdentifier {
			if name := strings.ToLower(identValue(a, i)); name != "" {
				if innerState.shadowedUnqual == nil {
					innerState.shadowedUnqual = make(map[string]struct{})
				}
				innerState.shadowedUnqual[name] = struct{}{}
			}
		}
	}

	return subtreeContainsTrackedIdent(a, a.Nodes[argList].NextSibling, innerState)
}

func matchingTrackedPathCol(parts []string, state pipeFilterState) string {
	switch len(parts) {
	case 1:
		if _, shadowed := state.shadowedUnqual[strings.ToLower(parts[0])]; shadowed {
			return ""
		}
		if state.hasCol(parts[0]) {
			return parts[0]
		}
	case 2:
		if _, shadowed := state.shadowedUnqual[strings.ToLower(parts[0])]; shadowed {
			return ""
		}
		if state.activeAlias != "" && strings.EqualFold(parts[0], state.activeAlias) && state.hasCol(parts[1]) {
			return parts[1]
		}
	default:
	}

	return ""
}
