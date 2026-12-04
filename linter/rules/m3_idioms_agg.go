package rules

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
)

// --- BQI002: indicator COUNT/SUM -> COUNTIF(p) or COUNT(expr); COUNTIF(expr IS NOT NULL) -> COUNT(expr) ---

type bqi002Match struct {
	targetName string // "COUNTIF" or "COUNT"
	argNode    uint32 // condition for COUNTIF, or subject expression for COUNT
	message    string
	safe       bool
	nullDiff   bool // true when Unsafe specifically due to SUM returning NULL vs 0
}

func checkBQI002Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	name, args, ok := plainCall(a, nodeIdx)
	if !ok || len(args) != 1 || (name != "COUNT" && name != "SUM" && name != "COUNTIF") {
		return
	}

	m, ok := matchBQI002(a, nodeIdx, name, args[0])
	if !ok {
		return
	}

	argStart, argEnd := exprSpan(a, m.argNode)
	n := a.Nodes[nodeIdx]
	targetFn := formatter.FormatFunction(m.targetName, ctx.PrintOpts)

	edits := []EditSpec{
		{Start: int(n.Start), End: argStart, NewText: targetFn + "("},
		{Start: argEnd, End: int(n.End), NewText: ")"},
	}

	app := ApplicabilitySafe
	if !m.safe {
		app = ApplicabilityUnsafe
	} else {
		app = m3bApplicability(a.Tokens, app, edits)
	}

	desc := fmt.Sprintf("Replace %s(...) with %s(...)", name, targetFn)
	if m.nullDiff {
		desc += " (returns 0 instead of NULL when no row matches or the input is empty)"
	}

	ctx.Report(Finding{
		Span:    nodeSpan(a, nodeIdx),
		Message: m.message,
		Fixes: []FixSpec{{
			Description:   desc,
			Applicability: app,
			Edits:         edits,
		}},
	})
}

func matchBQI002(a *sqlir.FlatAST, nodeIdx uint32, name string, arg uint32) (bqi002Match, bool) {
	if name == "COUNTIF" {
		subj, isNot, ok := bqi002NullCheckSubject(a, arg)
		if !ok || !isNot {
			return bqi002Match{}, false
		}

		return bqi002Match{
			targetName: "COUNT",
			argNode:    subj,
			message:    "use COUNT(expr) instead of COUNTIF(expr IS NOT NULL)",
			safe:       true,
		}, true
	}

	ind, ok := matchIndicator(a, arg)
	if !ok {
		return bqi002Match{}, false
	}

	if name == "COUNT" {
		return matchBQI002Count(a, ind)
	}

	return matchBQI002Sum(a, nodeIdx, ind)
}

func matchBQI002Count(a *sqlir.FlatAST, ind indicatorForm) (bqi002Match, bool) {
	subj, isNot, isNullCheck := bqi002NullCheckSubject(a, ind.cond)

	if safe, ok := bqi002CountForm(a, ind); ok {
		if isNullCheck && isNot {
			return bqi002Match{
				targetName: "COUNT",
				argNode:    subj,
				message:    "use COUNT(expr) instead of COUNT(" + bqi002FormLabel(ind, "expr IS NOT NULL") + ")",
				safe:       safe,
			}, true
		}

		return bqi002Match{
			targetName: "COUNTIF",
			argNode:    ind.cond,
			message:    "use COUNTIF(cond) instead of COUNT(" + bqi002FormLabel(ind, "cond") + ")",
			safe:       safe,
		}, true
	}

	if isNullCheck && !isNot && bqi002CountFlippedForm(a, ind) {
		return bqi002Match{
			targetName: "COUNT",
			argNode:    subj,
			message:    "use COUNT(expr) instead of COUNT(" + bqi002FormLabel(ind, "expr IS NULL") + ")",
			safe:       true,
		}, true
	}

	return bqi002Match{}, false
}

func matchBQI002Sum(a *sqlir.FlatAST, nodeIdx uint32, ind indicatorForm) (bqi002Match, bool) {
	subj, isNot, isNullCheck := bqi002NullCheckSubject(a, ind.cond)

	if safe, ok := bqi002SumForm(a, nodeIdx, ind); ok {
		if isNullCheck && isNot {
			return bqi002Match{
				targetName: "COUNT",
				argNode:    subj,
				message:    "use COUNT(expr) instead of SUM(" + bqi002FormLabel(ind, "expr IS NOT NULL") + ")",
				safe:       safe,
				nullDiff:   !safe,
			}, true
		}

		return bqi002Match{
			targetName: "COUNTIF",
			argNode:    ind.cond,
			message:    "use COUNTIF(cond) instead of SUM(" + bqi002FormLabel(ind, "cond") + ")",
			safe:       safe,
			nullDiff:   !safe,
		}, true
	}

	if isNullCheck && !isNot {
		if safe, ok := bqi002SumFlippedForm(a, nodeIdx, ind); ok {
			return bqi002Match{
				targetName: "COUNT",
				argNode:    subj,
				message:    "use COUNT(expr) instead of SUM(" + bqi002FormLabel(ind, "expr IS NULL") + ")",
				safe:       safe,
				nullDiff:   !safe,
			}, true
		}
	}

	return bqi002Match{}, false
}

func bqi002FormLabel(ind indicatorForm, condLabel string) string {
	if ind.isIfFun {
		return "IF(" + condLabel + ", ...)"
	}

	return "CASE WHEN " + condLabel + " THEN ... END"
}

// bqi002NullCheckSubject reports whether condID is an IS NULL or IS NOT NULL
// test (optionally wrapped in one or more unary NOT operators), returning the
// tested subject expression and whether the effective check is IS NOT NULL.
func bqi002NullCheckSubject(a *sqlir.FlatAST, condID uint32) (subject uint32, isNot, ok bool) {
	negated := false
	cur := condID
	for cur != sqlir.InvalidNode && a.Kind(cur) == googlesql.ASTNodeKindAstUnaryExpression &&
		strings.EqualFold(a.Payload(cur), "NOT") {
		negated = !negated
		cur = a.Nodes[cur].FirstChild
	}

	if cur == sqlir.InvalidNode {
		return sqlir.InvalidNode, false, false
	}

	subject, isNot, ok = st02IsNullSubject(a, cur)
	if !ok {
		return sqlir.InvalidNode, false, false
	}

	if negated {
		isNot = !isNot
	}

	return subject, isNot, true
}

// bqi002CountForm matches COUNT(<indicator>) where the indicator is non-NULL
// exactly when the condition is TRUE, which is what COUNTIF counts. The
// rewrite holds for every group, window frame, and empty input (both 0).
func bqi002CountForm(a *sqlir.FlatAST, ind indicatorForm) (safe, ok bool) {
	if !isConstantLiteralKind(a.Kind(ind.then)) {
		return false, false
	}

	if ind.els != sqlir.InvalidNode && !isNullLiteralNode(a, ind.els) {
		return false, false
	}

	return true, true
}

// bqi002CountFlippedForm matches COUNT(IF(x IS NULL, NULL, <const>)) and
// COUNT(CASE WHEN x IS NULL THEN NULL ELSE <const> END), which count rows
// where x is non-NULL.
func bqi002CountFlippedForm(a *sqlir.FlatAST, ind indicatorForm) bool {
	return isNullLiteralNode(a, ind.then) &&
		ind.els != sqlir.InvalidNode &&
		isConstantLiteralKind(a.Kind(ind.els))
}

// bqi002SumForm matches SUM(<1/0 indicator>). SUM returns NULL when it
// aggregates zero rows (or only NULLs when ELSE is absent) while COUNTIF and
// COUNT return 0, so the rewrite is exact only when the result is already
// coalesced to 0, or when ELSE 0 makes every input non-NULL and plain GROUP BY
// keys guarantee non-empty groups.
func bqi002SumForm(a *sqlir.FlatAST, callID uint32, ind indicatorForm) (safe, ok bool) {
	if !intLiteralIs(a, ind.then, "1") {
		return false, false
	}

	elseZero := intLiteralIs(a, ind.els, "0")
	if !elseZero && ind.els != sqlir.InvalidNode && !isNullLiteralNode(a, ind.els) {
		return false, false
	}

	return bqi002SumSafe(a, callID, elseZero), true
}

// bqi002SumFlippedForm matches SUM(IF(x IS NULL, 0, 1)) and
// SUM(CASE WHEN x IS NULL THEN 0|NULL ELSE 1 END). Because IS NULL is strictly
// two-valued (never NULL), the ELSE 1 branch runs if and only if x IS NOT NULL.
func bqi002SumFlippedForm(a *sqlir.FlatAST, callID uint32, ind indicatorForm) (safe, ok bool) {
	if !intLiteralIs(a, ind.els, "1") {
		return false, false
	}

	thenZero := intLiteralIs(a, ind.then, "0")
	if !thenZero && !isNullLiteralNode(a, ind.then) {
		return false, false
	}

	return bqi002SumSafe(a, callID, thenZero), true
}

func bqi002SumSafe(a *sqlir.FlatAST, callID uint32, nonNullZero bool) bool {
	outer := callID
	inWindow := a.Kind(a.Nodes[callID].Parent) == googlesql.ASTNodeKindAstAnalyticFunctionCall
	if inWindow {
		outer = a.Nodes[callID].Parent
	}

	if isCoalescedToZero(a, outer) {
		return true
	}

	if !nonNullZero || inWindow {
		return false
	}

	sel := owningSelect(a, callID)

	return sel != sqlir.InvalidNode && selectHasNonEmptyGrouping(a, sel)
}

// isCoalescedToZero reports whether id is the first argument of IFNULL(id, 0)
// or a two-argument COALESCE(id, 0).
func isCoalescedToZero(a *sqlir.FlatAST, id uint32) bool {
	parent := a.Nodes[id].Parent
	if parent == sqlir.InvalidNode {
		return false
	}

	name, args, ok := plainCall(a, parent)
	if !ok || (name != "IFNULL" && name != "COALESCE") || len(args) != 2 || args[0] != id {
		return false
	}

	return intLiteralIs(a, args[1], "0")
}

// --- BQI003: MAX/MIN(CASE WHEN p THEN 1 ELSE 0 END) = 1 -> LOGICAL_OR/LOGICAL_AND(p) ---

func checkBQI003Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	n := a.Nodes[nodeIdx]
	if strings.TrimSpace(a.Payload(nodeIdx)) != "=" || n.Flags&sqlir.FlagIsNot != 0 {
		return
	}

	lhs := n.FirstChild
	if lhs == sqlir.InvalidNode {
		return
	}

	rhs := a.Nodes[lhs].NextSibling
	if rhs == sqlir.InvalidNode {
		return
	}

	call := lhs
	if intLiteralIs(a, lhs, "1") {
		call = rhs
	} else if !intLiteralIs(a, rhs, "1") {
		return
	}

	name, args, ok := plainCall(a, call)
	if !ok || len(args) != 1 || (name != "MAX" && name != "MIN") {
		return
	}

	ind, ok := matchIndicator(a, args[0])
	if !ok || !intLiteralIs(a, ind.then, "1") || !intLiteralIs(a, ind.els, "0") {
		return
	}

	target := "LOGICAL_OR"
	if name == "MIN" {
		target = "LOGICAL_AND"
	}

	fn := formatter.FormatFunction(target, ctx.PrintOpts)
	condStart, condEnd := exprSpan(a, ind.cond)

	form := "CASE WHEN cond THEN 1 ELSE 0 END"
	if ind.isIfFun {
		form = "IF(cond, 1, 0)"
	}

	ctx.Report(Finding{
		Span:    nodeSpan(a, nodeIdx),
		Message: fmt.Sprintf("use %s(cond) instead of %s(%s) = 1", target, name, form),
		Fixes: []FixSpec{{
			Description: fmt.Sprintf(
				"Replace with %s(...) (differs when cond is NULL for every row: %s ignores NULL inputs)",
				fn, target,
			),
			Applicability: ApplicabilityUnsafe,
			Edits: []EditSpec{
				{Start: int(n.Start), End: condStart, NewText: fn + "("},
				{Start: condEnd, End: int(n.End), NewText: ")"},
			},
		}},
	})
}

// --- BQI004: exhaustive GROUP BY ordinals/keys -> GROUP BY ALL ---

func checkBQI004Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	sel := nodeIdx
	parent := a.Nodes[sel].Parent
	// Pipe AGGREGATE has its own GROUP BY semantics; GROUP BY ALL applies only
	// to standard SELECT.
	if parent == sqlir.InvalidNode || a.Kind(parent) != googlesql.ASTNodeKindAstQuery &&
		a.Kind(parent) != googlesql.ASTNodeKindAstSetOperation {
		return
	}

	if a.Nodes[sel].Flags&sqlir.FlagDistinct != 0 ||
		a.ChildByKind(sel, googlesql.ASTNodeKindAstSelectAs) != sqlir.InvalidNode {
		return
	}

	gb := a.ChildByKind(sel, googlesql.ASTNodeKindAstGroupBy)
	list := a.ChildByKind(sel, googlesql.ASTNodeKindAstSelectList)
	if gb == sqlir.InvalidNode || list == sqlir.InvalidNode {
		return
	}

	items := childList(a, list)
	groupable, ok := classifyGroupByAllItems(a, items)
	if !ok || len(groupable) == 0 {
		return
	}

	allOrdinals, ok := groupingKeysCoverExactly(a, childList(a, gb), items, groupable)
	if !ok {
		return
	}

	// Ordinals name the select items directly, so GROUP BY ALL infers the
	// exact same keys. Key expressions are matched structurally and may bind
	// differently (FROM column vs. select alias); correlated references,
	// routine parameters, loop variables, and script variables cannot be told
	// apart from columns without resolution.
	app := ApplicabilityUnsafe
	if allOrdinals && !mayHaveCorrelatedRefs(a, sel) && groupedItemsReadFromColumns(ctx, a, sel, items, groupable) {
		app = ApplicabilitySafe
	}

	gbStart, gbEnd := int(a.Nodes[gb].Start), int(a.Nodes[gb].End)
	newText := formatter.FormatKeyword("GROUP BY ALL", ctx.PrintOpts)

	ctx.Report(Finding{
		Span:    nodeSpan(a, gb),
		Message: "GROUP BY lists every non-aggregated SELECT item; use GROUP BY ALL",
		Fixes: []FixSpec{{
			Description:   "Replace with " + newText,
			Applicability: app,
			Edits:         []EditSpec{{Start: gbStart, End: gbEnd, NewText: newText}},
		}},
	})
}

// groupingKeysCoverExactly reports whether the GROUP BY keys designate
// exactly the groupable select items, each once, and whether all keys are
// ordinals.
func groupingKeysCoverExactly(a *sqlir.FlatAST, keys, items []uint32, groupable []int) (allOrdinals, ok bool) {
	if len(keys) != len(groupable) {
		return false, false
	}

	matched := make(map[int]bool, len(keys))
	allOrdinals = true
	for _, k := range keys {
		idx, isOrdinal, kOK := groupingKeySelectIndex(a, k, items)
		if !kOK || matched[idx] {
			return false, false
		}

		matched[idx] = true
		allOrdinals = allOrdinals && isOrdinal
	}

	for _, gi := range groupable {
		if !matched[gi] {
			return false, false
		}
	}

	return allOrdinals, true
}

// groupedItemsReadFromColumns reports whether every select item GROUP BY ALL
// would infer as a key provably reads a local FROM-clause column. GROUP BY ALL
// skips items built only from constants, date-part keywords, type names,
// routine parameters, script/loop variables, or correlated outer columns,
// which a GROUP BY ordinal still groups by.
func groupedItemsReadFromColumns(ctx *ASTContext, a *sqlir.FlatAST, sel uint32, items []uint32, groupable []int) bool {
	if a.ChildByKind(sel, googlesql.ASTNodeKindAstFromClause) == sqlir.InvalidNode {
		return false
	}

	routineAndLoop := collectEnclosingRoutineAndLoopVars(a, sel)
	for _, gi := range groupable {
		expr := a.Nodes[items[gi]].FirstChild
		if ctx.FlatResolved != nil {
			if !resolvedSpanReadsColumn(ctx.FlatResolved, a.Nodes[expr].Start, a.Nodes[expr].End) {
				return false
			}

			continue
		}

		hasCol, hasNonCol := exprColumnBindingAST(ctx, a, expr, routineAndLoop)
		if !hasCol || hasNonCol {
			return false
		}
	}

	return true
}

func resolvedSpanReadsColumn(fr *sqlir.FlatResolved, start, end uint32) bool {
	for _, ref := range fr.ColRefs {
		if !ref.IsCorrelated && ref.ColumnID != 0 && ref.Start >= start && ref.End <= end && ref.End > ref.Start {
			return true
		}
	}

	return false
}

// bqi004DatePartArgIndex returns the 0-based argument index (excluding callee)
// that holds a bare date-part or normalization-mode keyword for built-in
// function upperName, or -1 if none.
func bqi004DatePartArgIndex(upperName string) int {
	name := strings.TrimPrefix(upperName, "SAFE.")
	switch name {
	case "DATE_TRUNC", "DATETIME_TRUNC", "TIME_TRUNC", "TIMESTAMP_TRUNC",
		"LAST_DAY", "NORMALIZE", "NORMALIZE_AND_CASEFOLD":
		return 1
	case "DATE_DIFF", "DATETIME_DIFF", "TIME_DIFF", "TIMESTAMP_DIFF":
		return 2
	default:
		return -1
	}
}

func bqi004IsTypeNodeKind(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstSimpleType,
		googlesql.ASTNodeKindAstArrayType,
		googlesql.ASTNodeKindAstStructType,
		googlesql.ASTNodeKindAstMapType,
		googlesql.ASTNodeKindAstRangeType,
		googlesql.ASTNodeKindAstFunctionType,
		googlesql.ASTNodeKindAstTemplatedParameterType,
		googlesql.ASTNodeKindAstTypeParameterList:
		return true
	default:
		return false
	}
}

// exprColumnBindingAST walks expr (excluding type names, callees, and
// date-part/enum keyword arguments) and reports whether it references at least
// one candidate local column and whether any name may be a Jinja placeholder,
// script/block DECLARE variable, routine parameter, or FOR loop variable.
func exprColumnBindingAST(
	ctx *ASTContext,
	a *sqlir.FlatAST,
	id uint32,
	routineAndLoop map[string]struct{},
) (hasCol, hasNonCol bool) {
	k := a.Kind(id)
	if bqi004IsTypeNodeKind(k) {
		return false, false
	}

	switch k {
	case googlesql.ASTNodeKindAstFunctionCall:
		return exprCallColumnBindingAST(ctx, a, id, routineAndLoop)
	case googlesql.ASTNodeKindAstExtractExpression:
		return exprChildrenColumnBindingAST(ctx, a, nextSiblingOfFirst(a, id), routineAndLoop)
	case googlesql.ASTNodeKindAstIntervalExpr:
		if first := a.Nodes[id].FirstChild; first != sqlir.InvalidNode {
			return exprColumnBindingAST(ctx, a, first, routineAndLoop)
		}

		return false, false
	case googlesql.ASTNodeKindAstPathExpression:
		return exprPathColumnBindingAST(ctx, a, id, routineAndLoop)
	default:
		return exprChildrenColumnBindingAST(ctx, a, a.Nodes[id].FirstChild, routineAndLoop)
	}
}

func nextSiblingOfFirst(a *sqlir.FlatAST, id uint32) uint32 {
	first := a.Nodes[id].FirstChild
	if first == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	return a.Nodes[first].NextSibling
}

func exprCallColumnBindingAST(
	ctx *ASTContext,
	a *sqlir.FlatAST,
	id uint32,
	routineAndLoop map[string]struct{},
) (hasCol, hasNonCol bool) {
	name, args := functionCallNameAndArgs(a, id)
	skipArg := bqi004DatePartArgIndex(name)
	for argIdx, arg := range args {
		if argIdx == skipArg {
			continue
		}

		cCol, cNon := exprColumnBindingAST(ctx, a, arg, routineAndLoop)
		hasCol = hasCol || cCol
		hasNonCol = hasNonCol || cNon
	}

	return hasCol, hasNonCol
}

func exprChildrenColumnBindingAST(
	ctx *ASTContext,
	a *sqlir.FlatAST,
	firstChild uint32,
	routineAndLoop map[string]struct{},
) (hasCol, hasNonCol bool) {
	for c := firstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		cCol, cNon := exprColumnBindingAST(ctx, a, c, routineAndLoop)
		hasCol = hasCol || cCol
		hasNonCol = hasNonCol || cNon
	}

	return hasCol, hasNonCol
}

func exprPathColumnBindingAST(
	ctx *ASTContext,
	a *sqlir.FlatAST,
	id uint32,
	routineAndLoop map[string]struct{},
) (hasCol, hasNonCol bool) {
	parts := a.PathParts(id)
	if len(parts) == 0 {
		return false, false
	}

	head := parts[0]
	lowerHead := strings.ToLower(head)
	if strings.Contains(head, jinjaExprMarker) {
		return false, true
	}

	if _, ok := ctx.ScriptVars[lowerHead]; ok {
		return false, true
	}

	if _, ok := a.Scope().LookupDeclaredVar(head, id); ok {
		return false, true
	}

	if _, ok := routineAndLoop[lowerHead]; ok {
		return false, true
	}

	return true, false
}

// mayHaveCorrelatedRefs reports whether sel sits in a scope that can see outer
// columns: an expression subquery (scalar, ARRAY, EXISTS), an IN or ANY/ALL
// subquery, or a derived table joined to a preceding FROM item (correlated
// join). GROUP BY ALL excludes items that reference only correlated columns,
// which syntax alone cannot detect.
func mayHaveCorrelatedRefs(a *sqlir.FlatAST, sel uint32) bool {
	for cur := a.Nodes[sel].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstExpressionSubquery, googlesql.ASTNodeKindAstInExpression,
			googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
			return true
		case googlesql.ASTNodeKindAstTableSubquery:
			if p := a.Nodes[cur].Parent; p != sqlir.InvalidNode &&
				(a.Kind(p) == googlesql.ASTNodeKindAstJoin || a.Kind(p) == googlesql.ASTNodeKindAstPipeJoin) {
				return true
			}
		default:
		}
	}

	return false
}

// classifyGroupByAllItems returns the 0-based indices of select items that
// GROUP BY ALL would infer as grouping keys. It fails (ok=false) whenever an
// item cannot be classified from syntax alone: stars, unknown (possibly
// aggregate) functions, volatile functions, or subqueries.
func classifyGroupByAllItems(a *sqlir.FlatAST, items []uint32) ([]int, bool) {
	var groupable []int
	for i, col := range items {
		if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
			return nil, false
		}

		expr := a.Nodes[col].FirstChild
		if expr == sqlir.InvalidNode {
			return nil, false
		}

		switch a.Kind(expr) {
		case googlesql.ASTNodeKindAstStar, googlesql.ASTNodeKindAstStarWithModifiers,
			googlesql.ASTNodeKindAstDotStar, googlesql.ASTNodeKindAstDotStarWithModifiers:
			return nil, false
		default:
		}

		hasAgg, hasRef, ok := scanGroupByAllExpr(a, expr)
		if !ok {
			return nil, false
		}

		if !hasAgg && hasRef {
			groupable = append(groupable, i)
		}
	}

	return groupable, true
}

// scanGroupByAllExpr walks expr reporting whether it contains an aggregate or
// window call and whether it references any (non-function, non-type,
// non-date-part) name.
func scanGroupByAllExpr(a *sqlir.FlatAST, id uint32) (hasAgg, hasRef, ok bool) {
	k := a.Kind(id)
	if bqi004IsTypeNodeKind(k) {
		return false, false, true
	}

	switch k {
	case googlesql.ASTNodeKindAstExpressionSubquery, googlesql.ASTNodeKindAstLambda,
		googlesql.ASTNodeKindAstWithExpression:
		return false, false, false
	case googlesql.ASTNodeKindAstAnalyticFunctionCall:
		_, cRef, cOK := scanGroupByAllChildren(a, a.Nodes[id].FirstChild)

		return true, cRef, cOK
	case googlesql.ASTNodeKindAstFunctionCall:
		return scanGroupByAllCall(a, id)
	case googlesql.ASTNodeKindAstExtractExpression:
		return scanGroupByAllChildren(a, nextSiblingOfFirst(a, id))
	case googlesql.ASTNodeKindAstIntervalExpr:
		if first := a.Nodes[id].FirstChild; first != sqlir.InvalidNode {
			return scanGroupByAllExpr(a, first)
		}

		return false, false, true
	case googlesql.ASTNodeKindAstPathExpression:
		return false, true, true
	default:
		return scanGroupByAllChildren(a, a.Nodes[id].FirstChild)
	}
}

func scanGroupByAllCall(a *sqlir.FlatAST, id uint32) (hasAgg, hasRef, ok bool) {
	name, args := functionCallNameAndArgs(a, id)
	switch {
	case isAggregateFunctionName(name):
		hasAgg = true
	case isVolatileFunctionName(name) || !formatter.IsBuiltinFunction(name):
		return false, false, false
	default:
	}

	skipArg := bqi004DatePartArgIndex(name)
	for argIdx, arg := range args {
		if argIdx == skipArg {
			continue
		}

		cAgg, cRef, cOK := scanGroupByAllExpr(a, arg)
		if !cOK {
			return false, false, false
		}

		hasAgg = hasAgg || cAgg
		hasRef = hasRef || cRef
	}

	return hasAgg, hasRef, true
}

func scanGroupByAllChildren(a *sqlir.FlatAST, firstChild uint32) (hasAgg, hasRef, ok bool) {
	for c := firstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		cAgg, cRef, cOK := scanGroupByAllExpr(a, c)
		if !cOK {
			return false, false, false
		}

		hasAgg = hasAgg || cAgg
		hasRef = hasRef || cRef
	}

	return hasAgg, hasRef, true
}

// isVolatileFunctionName reports whether a call to upperName may return a
// different value each time it runs, so it cannot be moved, merged or
// repeated. Every AI.* function calls a model and is not deterministic.
func isVolatileFunctionName(upperName string) bool {
	name := strings.TrimPrefix(upperName, "SAFE.")
	switch name {
	case "RAND", "GENERATE_UUID":
		return true
	default:
		return strings.HasPrefix(name, "AI.")
	}
}

// groupingKeySelectIndex maps a GROUP BY item to the 0-based select-list index
// it designates: an integer ordinal, a single-part select alias, or an
// expression structurally equal to a select item's expression.
func groupingKeySelectIndex(a *sqlir.FlatAST, item uint32, items []uint32) (idx int, isOrdinal, ok bool) {
	if a.Kind(item) != googlesql.ASTNodeKindAstGroupingItem {
		return 0, false, false
	}

	key := a.Nodes[item].FirstChild
	if key == sqlir.InvalidNode || a.Nodes[key].NextSibling != sqlir.InvalidNode {
		return 0, false, false
	}

	if a.Kind(key) == googlesql.ASTNodeKindAstIntLiteral {
		ord, err := strconv.Atoi(strings.TrimSpace(a.Text(key)))
		if err != nil || ord < 1 || ord > len(items) {
			return 0, false, false
		}

		return ord - 1, true, true
	}

	aliasName := ""
	if parts := a.PathParts(key); len(parts) == 1 {
		aliasName = parts[0]
	}

	// Every select item the key designates (structurally or by alias) must be
	// one and the same item.
	found := -1
	for i, col := range items {
		if !groupingKeyDesignates(a, key, aliasName, col) {
			continue
		}

		if found >= 0 {
			return 0, false, false
		}

		found = i
	}

	return found, false, found >= 0
}

func groupingKeyDesignates(a *sqlir.FlatAST, key uint32, aliasName string, col uint32) bool {
	if expr := a.Nodes[col].FirstChild; expr != sqlir.InvalidNode && sqlir.EqualSubtree(a, expr, key) {
		return true
	}

	if aliasName == "" {
		return false
	}

	alias := a.ChildByKind(col, googlesql.ASTNodeKindAstAlias)
	if alias == sqlir.InvalidNode {
		return false
	}

	id := a.Nodes[alias].FirstChild

	return id != sqlir.InvalidNode && strings.EqualFold(identValue(a, id), aliasName)
}
