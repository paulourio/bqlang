package rules

import (
	"strings"
	"unicode"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// --- BQI001: outer WHERE over a window-function subquery -> QUALIFY ---

// bqi001Inner describes the derived table "(SELECT ..., <analytic> AS rn ...)".
type bqi001Inner struct {
	subquery uint32 // TableSubquery
	query    uint32 // Query
	sel      uint32 // Select
	alias    string // derived table alias (lowercase), "" when absent
	items    []uint32
	windows  map[string]uint32 // lowercase alias -> select column holding an analytic call
}

func checkBQI001Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	outer := nodeIdx
	where := a.ChildByKind(outer, googlesql.ASTNodeKindAstWhereClause)
	if where == sqlir.InvalidNode {
		return
	}

	inner, ok := bqi001DerivedTable(a, outer)
	if !ok {
		return
	}

	cond := a.Nodes[where].FirstChild
	if cond == sqlir.InvalidNode || !bqi001FiltersWindow(a, cond, inner) {
		return
	}

	f := Finding{
		Span:    nodeSpan(a, where),
		Message: "outer WHERE filters a window function computed in a derived table; use QUALIFY in the inner query",
	}

	if text, fixOK := bqi001Rewrite(ctx, a, outer, cond, inner); fixOK {
		f.Fixes = []FixSpec{{
			Description:   "Inline the derived table and filter with QUALIFY",
			Applicability: ApplicabilityDisplayOnly,
			Edits: []EditSpec{{
				Start:   int(a.Nodes[outer].Start),
				End:     int(a.Nodes[outer].End),
				NewText: text,
			}},
		}}
	}

	ctx.Report(f)
}

// bqi001DerivedTable matches "FROM (<simple SELECT with window aliases>) [AS x]"
// as the sole FROM item of outer.
func bqi001DerivedTable(a *sqlir.FlatAST, outer uint32) (bqi001Inner, bool) {
	from := a.ChildByKind(outer, googlesql.ASTNodeKindAstFromClause)
	if from == sqlir.InvalidNode {
		return bqi001Inner{}, false
	}

	kids := childList(a, from)
	if len(kids) != 1 || a.Kind(kids[0]) != googlesql.ASTNodeKindAstTableSubquery {
		return bqi001Inner{}, false
	}

	in := bqi001Inner{subquery: kids[0], windows: make(map[string]uint32)}
	for _, c := range childList(a, in.subquery) {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstQuery:
			in.query = c
		case googlesql.ASTNodeKindAstAlias:
			if id := a.Nodes[c].FirstChild; id != sqlir.InvalidNode {
				in.alias = strings.ToLower(identValue(a, id))
			}
		default:
			return bqi001Inner{}, false
		}
	}

	// Only a bare SELECT: inner ORDER BY/LIMIT, set operations, CTEs, and pipe
	// operators change which rows the outer filter sees.
	qk := childList(a, in.query)
	if len(qk) != 1 || a.Kind(qk[0]) != googlesql.ASTNodeKindAstSelect {
		return bqi001Inner{}, false
	}

	in.sel = qk[0]
	if a.ChildByKind(in.sel, googlesql.ASTNodeKindAstQualify) != sqlir.InvalidNode ||
		a.ChildByKind(in.sel, googlesql.ASTNodeKindAstSelectAs) != sqlir.InvalidNode {
		return bqi001Inner{}, false
	}

	list := a.ChildByKind(in.sel, googlesql.ASTNodeKindAstSelectList)
	if list == sqlir.InvalidNode {
		return bqi001Inner{}, false
	}

	in.items = childList(a, list)
	for _, col := range in.items {
		expr := a.Nodes[col].FirstChild
		alias := a.ChildByKind(col, googlesql.ASTNodeKindAstAlias)
		if expr == sqlir.InvalidNode || alias == sqlir.InvalidNode ||
			a.Kind(expr) != googlesql.ASTNodeKindAstAnalyticFunctionCall {
			continue
		}

		if id := a.Nodes[alias].FirstChild; id != sqlir.InvalidNode {
			in.windows[strings.ToLower(identValue(a, id))] = col
		}
	}

	return in, len(in.windows) > 0
}

// bqi001RefName returns the lowercase output-column name referenced by path
// (unqualified, or qualified with the derived table alias), or "".
func bqi001RefName(a *sqlir.FlatAST, path uint32, in bqi001Inner) string {
	parts := a.PathParts(path)
	switch {
	case len(parts) == 1:
		return strings.ToLower(parts[0])
	case len(parts) == 2 && in.alias != "" && strings.EqualFold(parts[0], in.alias):
		return strings.ToLower(parts[1])
	default:
		return ""
	}
}

// bqi001FiltersWindow reports whether a top-level conjunct of cond compares a
// window alias against a literal or parameter (rn = 1, rn <= @k, 3 > rank).
func bqi001FiltersWindow(a *sqlir.FlatAST, cond uint32, in bqi001Inner) bool {
	conjuncts := []uint32{cond}
	if a.Kind(cond) == googlesql.ASTNodeKindAstAndExpr {
		conjuncts = childList(a, cond)
	}

	for _, c := range conjuncts {
		if a.Kind(c) != googlesql.ASTNodeKindAstBinaryExpression {
			continue
		}

		switch strings.TrimSpace(a.Payload(c)) {
		case "=", "<", "<=", ">", ">=":
		default:
			continue
		}

		lhs := a.Nodes[c].FirstChild
		rhs := a.Nodes[lhs].NextSibling
		for _, pair := range [2][2]uint32{{lhs, rhs}, {rhs, lhs}} {
			ref, other := pair[0], pair[1]
			if a.Kind(ref) != googlesql.ASTNodeKindAstPathExpression {
				continue
			}

			if _, isWin := in.windows[bqi001RefName(a, ref, in)]; !isWin {
				continue
			}

			if ok := isConstantLiteralKind(a.Kind(other)) || a.Kind(other) == googlesql.ASTNodeKindAstParameterExpr; ok {
				return true
			}
		}
	}

	return false
}

// bqi001Rewrite builds "SELECT <items> FROM ... QUALIFY <cond>" for the common
// shapes SELECT * / SELECT * EXCEPT (rn) / SELECT col, ... over the derived
// table. It declines whenever select-alias shadowing could make QUALIFY bind a
// name differently from the outer WHERE.
func bqi001Rewrite(ctx *ASTContext, a *sqlir.FlatAST, outer, cond uint32, in bqi001Inner) (string, bool) {
	for _, c := range childList(a, outer) {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstSelectList, googlesql.ASTNodeKindAstFromClause, googlesql.ASTNodeKindAstWhereClause:
		default:
			return "", false
		}
	}

	if a.Nodes[outer].Flags&sqlir.FlagDistinct != 0 || a.Nodes[in.sel].Flags&sqlir.FlagDistinct != 0 ||
		a.ChildByKind(in.sel, googlesql.ASTNodeKindAstWindowClause) != sqlir.InvalidNode {
		return "", false
	}

	// Inner output names (alias or implicit path name; "" when anonymous) and
	// the aliases that could shadow a FROM column of the same name in QUALIFY.
	names := make(map[string]uint32, len(in.items))
	shadowing := make(map[string]struct{})
	for _, col := range in.items {
		name, renamed, ok := bqi001InnerItemName(a, col)
		if !ok {
			return "", false
		}

		if renamed {
			shadowing[name] = struct{}{}
		}

		if name == "" {
			continue
		}

		if _, dup := names[name]; dup {
			return "", false
		}

		names[name] = col
	}

	itemTexts, ok := bqi001OuterProjection(a, outer, in, names)
	if !ok {
		return "", false
	}

	predText, ok := bqi001Predicate(a, cond, in, names, shadowing)
	if !ok {
		return "", false
	}

	list := a.ChildByKind(in.sel, googlesql.ASTNodeKindAstSelectList)
	selStart, selEnd := int(a.Nodes[in.sel].Start), int(a.Nodes[in.sel].End)
	var b strings.Builder
	b.WriteString(a.SQL[selStart:a.Nodes[list].Start])
	b.WriteString(strings.Join(itemTexts, ", "))
	b.WriteString(a.SQL[a.Nodes[list].End:selEnd])
	b.WriteString(" ")
	b.WriteString(formatter.FormatKeyword("QUALIFY", ctx.PrintOpts))
	b.WriteString(" ")
	b.WriteString(predText)

	return b.String(), true
}

// bqi001InnerItemName returns the output name of an inner select column and
// whether it is introduced by an alias that differs from the projected path's
// implicit name (and so may shadow a FROM column inside QUALIFY).
func bqi001InnerItemName(a *sqlir.FlatAST, col uint32) (name string, renamed, ok bool) {
	expr := a.Nodes[col].FirstChild
	if expr == sqlir.InvalidNode || a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
		return "", false, false
	}

	switch a.Kind(expr) {
	case googlesql.ASTNodeKindAstStar, googlesql.ASTNodeKindAstStarWithModifiers,
		googlesql.ASTNodeKindAstDotStar, googlesql.ASTNodeKindAstDotStarWithModifiers:
		return "", false, false
	default:
	}

	var alias string
	if al := a.ChildByKind(col, googlesql.ASTNodeKindAstAlias); al != sqlir.InvalidNode {
		if id := a.Nodes[al].FirstChild; id != sqlir.InvalidNode {
			alias = strings.ToLower(identValue(a, id))
		}
	}

	implicit := ""
	if a.Kind(expr) == googlesql.ASTNodeKindAstPathExpression {
		implicit = strings.ToLower(pathTail(a.PathParts(expr)))
	}

	if alias == "" {
		return implicit, false, true
	}

	return alias, alias != implicit, true
}

// bqi001OuterProjection maps the outer select list onto inner select items.
func bqi001OuterProjection(a *sqlir.FlatAST, outer uint32, in bqi001Inner, names map[string]uint32) ([]string, bool) {
	list := a.ChildByKind(outer, googlesql.ASTNodeKindAstSelectList)
	if list == sqlir.InvalidNode {
		return nil, false
	}

	var out []string
	for _, col := range childList(a, list) {
		texts, ok := bqi001ProjectItem(a, col, in, names)
		if !ok {
			return nil, false
		}

		out = append(out, texts...)
	}

	return out, len(out) > 0
}

// bqi001ProjectItem renders the inner select items one outer select item
// stands for: all of them for *, all but the excluded ones for * EXCEPT, or
// the single referenced item for an unaliased column reference.
func bqi001ProjectItem(a *sqlir.FlatAST, col uint32, in bqi001Inner, names map[string]uint32) ([]string, bool) {
	expr := a.Nodes[col].FirstChild
	if expr == sqlir.InvalidNode {
		return nil, false
	}

	switch a.Kind(expr) {
	case googlesql.ASTNodeKindAstStar:
		out := make([]string, 0, len(in.items))
		for _, ic := range in.items {
			out = append(out, a.Text(ic))
		}

		return out, true
	case googlesql.ASTNodeKindAstStarWithModifiers:
		excluded, ok := bqi001StarExcept(a, expr)
		if !ok {
			return nil, false
		}

		var out []string
		for _, ic := range in.items {
			if n, _, _ := bqi001InnerItemName(a, ic); n != "" && excluded[n] {
				delete(excluded, n)

				continue
			}

			out = append(out, a.Text(ic))
		}

		return out, len(excluded) == 0
	case googlesql.ASTNodeKindAstPathExpression:
		if a.ChildByKind(col, googlesql.ASTNodeKindAstAlias) != sqlir.InvalidNode {
			return nil, false
		}

		name := bqi001RefName(a, expr, in)
		ic, ok := names[name]
		if name == "" || !ok {
			return nil, false
		}

		return []string{a.Text(ic)}, true
	default:
		return nil, false
	}
}

// bqi001StarExcept returns the lowercase names of "* EXCEPT (...)" or fails
// for REPLACE and other modifiers.
func bqi001StarExcept(a *sqlir.FlatAST, star uint32) (map[string]bool, bool) {
	mods := a.ChildByKind(star, googlesql.ASTNodeKindAstStarModifiers)
	if mods == sqlir.InvalidNode {
		return nil, false
	}

	out := make(map[string]bool)
	for _, m := range childList(a, mods) {
		if a.Kind(m) != googlesql.ASTNodeKindAstStarExceptList {
			return nil, false
		}

		for _, id := range childList(a, m) {
			out[strings.ToLower(identValue(a, id))] = true
		}
	}

	return out, len(out) > 0
}

// bqi001Predicate renders the outer WHERE condition for QUALIFY by replacing
// each reference to a derived-table column with the inner expression that
// produced it (an analytic call or a column path). Substituted text must not
// mention an inner alias that could rebind a name inside QUALIFY.
func bqi001Predicate(
	a *sqlir.FlatAST,
	cond uint32,
	in bqi001Inner,
	names map[string]uint32,
	shadowing map[string]struct{},
) (string, bool) {
	start, end := int(a.Nodes[cond].Start), int(a.Nodes[cond].End)
	var b strings.Builder
	cursor := start
	condEnd := a.Nodes[cond].SubtreeEnd
	for i := cond; i < condEnd; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstExpressionSubquery, googlesql.ASTNodeKindAstFunctionCall,
			googlesql.ASTNodeKindAstAnalyticFunctionCall, googlesql.ASTNodeKindAstLambda,
			googlesql.ASTNodeKindAstWithExpression:
			return "", false
		case googlesql.ASTNodeKindAstPathExpression:
		default:
			continue
		}

		name := bqi001RefName(a, i, in)
		col, ok := names[name]
		if name == "" || !ok {
			return "", false
		}

		expr := a.Nodes[col].FirstChild
		switch a.Kind(expr) {
		case googlesql.ASTNodeKindAstAnalyticFunctionCall, googlesql.ASTNodeKindAstPathExpression:
		default:
			return "", false
		}

		exprEnd := a.Nodes[expr].SubtreeEnd
		for j := expr; j < exprEnd; j++ {
			if a.Kind(j) == googlesql.ASTNodeKindAstIdentifier {
				if _, hit := shadowing[strings.ToLower(identValue(a, j))]; hit {
					return "", false
				}
			}
		}

		b.WriteString(a.SQL[cursor:a.Nodes[i].Start])
		b.WriteString(a.Text(expr))
		cursor = int(a.Nodes[i].End)
		i = a.Nodes[i].SubtreeEnd - 1
	}

	b.WriteString(a.SQL[cursor:end])

	return b.String(), true
}

// --- BQI009: |> SELECT *, expr AS alias -> |> EXTEND expr AS alias ---

func checkBQI009Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	sel := a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstSelect)
	if sel == sqlir.InvalidNode || a.Nodes[sel].Flags&sqlir.FlagDistinct != 0 {
		return
	}

	for _, c := range childList(a, sel) {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstSelectList, googlesql.ASTNodeKindAstWindowClause:
		default:
			return // SELECT AS STRUCT/VALUE, hints, ...
		}
	}

	list := a.ChildByKind(sel, googlesql.ASTNodeKindAstSelectList)
	items := childList(a, list)
	if len(items) < 2 {
		return
	}

	star := a.Nodes[items[0]].FirstChild
	if star == sqlir.InvalidNode || a.Kind(star) != googlesql.ASTNodeKindAstStar {
		return
	}

	for _, it := range items[1:] {
		switch a.Kind(a.Nodes[it].FirstChild) {
		case googlesql.ASTNodeKindAstStar, googlesql.ASTNodeKindAstStarWithModifiers,
			googlesql.ASTNodeKindAstDotStar, googlesql.ASTNodeKindAstDotStarWithModifiers:
			return
		default:
		}
	}

	commaIdx := syntax.NextNonTriviaToken(a.Tokens, int(a.Nodes[items[0]].End), len(a.SQL))
	if commaIdx < 0 || !a.Tokens[commaIdx].IsSQLPunct(a.SQL, ",") {
		return
	}

	comma := a.Tokens[commaIdx]

	kw := formatter.FormatKeyword("EXTEND", ctx.PrintOpts)
	if int(comma.End) < len(a.SQL) && !unicode.IsSpace(rune(a.SQL[comma.End])) {
		kw += " "
	}

	app := ApplicabilitySafe
	if !bqi009ExtendEquivalent(a, nodeIdx) || bqi009ResolvedValueTableScan(ctx.FlatResolved) {
		app = ApplicabilityUnsafe
	}

	ctx.Report(Finding{
		Span:    nodeSpan(a, nodeIdx),
		Message: "|> SELECT *, expr re-projects every column; use |> EXTEND expr",
		Fixes: []FixSpec{{
			Description:   "Replace |> SELECT *, with |> " + kw,
			Applicability: app,
			Edits:         []EditSpec{{Start: int(a.Nodes[sel].Start), End: int(comma.End), NewText: kw}},
		}},
	})
}

// bqi009ExtendEquivalent reports whether replacing the pipe SELECT stage
// stageID by EXTEND provably preserves semantics. EXTEND, unlike SELECT,
// keeps range variables (table aliases) visible to later stages, where a range
// variable takes precedence over a same-named column, and it preserves value
// tables (whose SELECT * expands struct fields). The rewrite is Safe only when
// the pipe input is built from plain tables and no later stage references a
// name that could be a range variable.
func bqi009ExtendEquivalent(a *sqlir.FlatAST, stageID uint32) bool {
	query := a.Nodes[stageID].Parent
	if query == sqlir.InvalidNode || a.Kind(query) != googlesql.ASTNodeKindAstQuery {
		return false
	}

	valueCTEs := valueTableCTENames(a)
	rangeVars := make(map[string]struct{})
	after := false
	for c := a.Nodes[query].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if c == stageID {
			after = true

			continue
		}

		if !after {
			if !bqi009PlainInput(a, c, valueCTEs, rangeVars) {
				return false
			}

			continue
		}

		if bqi009ReferencesAny(a, c, rangeVars) {
			return false
		}
	}

	return true
}

// bqi009ResolvedValueTableScan reports whether the resolved statement scans a
// catalog value table, whose SELECT * expands the row's fields where EXTEND
// keeps the value table.
func bqi009ResolvedValueTableScan(fr *sqlir.FlatResolved) bool {
	if fr == nil {
		return false
	}

	for _, sc := range fr.TableScans {
		if sc.IsValueTable {
			return true
		}
	}

	return false
}

// bqi009PlainInput validates one pipe input element preceding the stage and
// collects the range variable names it introduces.
func bqi009PlainInput(a *sqlir.FlatAST, id uint32, valueCTEs, rangeVars map[string]struct{}) bool {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstWithClause:
		return true
	case googlesql.ASTNodeKindAstSelect:
		return a.ChildByKind(id, googlesql.ASTNodeKindAstSelectAs) == sqlir.InvalidNode
	case googlesql.ASTNodeKindAstFromQuery, googlesql.ASTNodeKindAstPipeJoin:
		return bqi009PlainSources(a, id, valueCTEs, rangeVars)
	case googlesql.ASTNodeKindAstPipeAs:
		if al := a.ChildByKind(id, googlesql.ASTNodeKindAstAlias); al != sqlir.InvalidNode {
			if ident := a.Nodes[al].FirstChild; ident != sqlir.InvalidNode {
				rangeVars[strings.ToLower(identValue(a, ident))] = struct{}{}
			}
		}

		return true
	case googlesql.ASTNodeKindAstPipeSelect, googlesql.ASTNodeKindAstPipeExtend:
		sel := a.ChildByKind(id, googlesql.ASTNodeKindAstSelect)

		return sel != sqlir.InvalidNode && a.ChildByKind(sel, googlesql.ASTNodeKindAstSelectAs) == sqlir.InvalidNode
	case googlesql.ASTNodeKindAstPipeWhere, googlesql.ASTNodeKindAstPipeOrderBy,
		googlesql.ASTNodeKindAstPipeLimitOffset, googlesql.ASTNodeKindAstPipeAggregate,
		googlesql.ASTNodeKindAstPipeDrop, googlesql.ASTNodeKindAstPipeRename,
		googlesql.ASTNodeKindAstPipeSet, googlesql.ASTNodeKindAstPipeDistinct,
		googlesql.ASTNodeKindAstPipeWindow:
		return true
	default:
		return false
	}
}

// bqi009PlainSources accepts FROM items made only of table paths (and joins of
// them) that are not value-table CTEs, recording their range variable names.
func bqi009PlainSources(a *sqlir.FlatAST, id uint32, valueCTEs, rangeVars map[string]struct{}) bool {
	end := a.Nodes[id].SubtreeEnd
	for i := id + 1; i < end; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstTablePathExpression:
			if !bqi009PlainTablePath(a, i, valueCTEs, rangeVars) {
				return false
			}

			i = a.Nodes[i].SubtreeEnd - 1
		case googlesql.ASTNodeKindAstOnClause, googlesql.ASTNodeKindAstUsingClause:
			// Join conditions are expressions; skip them wholesale.
			i = a.Nodes[i].SubtreeEnd - 1
		case googlesql.ASTNodeKindAstFromClause, googlesql.ASTNodeKindAstJoin,
			googlesql.ASTNodeKindAstParenthesizedJoin, googlesql.ASTNodeKindAstPipeJoinLhsPlaceholder,
			googlesql.ASTNodeKindAstLocation:
		default:
			return false
		}
	}

	return true
}

// bqi009PlainTablePath accepts "path [AS alias]" with no UNNEST, TABLESAMPLE,
// FOR SYSTEM_TIME, PIVOT, or other postfix operator, and rejects value-table
// CTE references.
func bqi009PlainTablePath(a *sqlir.FlatAST, tp uint32, valueCTEs, rangeVars map[string]struct{}) bool {
	pathID := a.Nodes[tp].FirstChild
	if pathID == sqlir.InvalidNode || a.Kind(pathID) != googlesql.ASTNodeKindAstPathExpression {
		return false
	}

	parts := a.PathParts(pathID)
	name := strings.ToLower(pathTail(parts))
	if _, isValue := valueCTEs[name]; isValue && len(parts) == 1 {
		return false
	}

	rangeVars[name] = struct{}{}
	for c := a.Nodes[pathID].NextSibling; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstAlias {
			return false
		}

		if ident := a.Nodes[c].FirstChild; ident != sqlir.InvalidNode {
			rangeVars[strings.ToLower(identValue(a, ident))] = struct{}{}
		}
	}

	return true
}

// bqi009ReferencesAny reports whether any path or identifier under id starts
// with one of names.
func bqi009ReferencesAny(a *sqlir.FlatAST, id uint32, names map[string]struct{}) bool {
	if len(names) == 0 {
		return false
	}

	end := a.Nodes[id].SubtreeEnd
	for i := id; i < end; i++ {
		if a.Kind(i) != googlesql.ASTNodeKindAstPathExpression {
			continue
		}

		if parts := a.PathParts(i); len(parts) > 0 {
			if _, hit := names[strings.ToLower(parts[0])]; hit {
				return true
			}
		}
	}

	return false
}

// valueTableCTENames returns lowercase names of CTEs whose body may produce a
// value table: SELECT AS STRUCT / SELECT AS VALUE, UNNEST sources, or a
// reference (FROM, TABLE, pipe passthrough, nested CTE) to another such CTE.
// Value-table status propagates through CTE indirection, so the set is
// computed to a fixpoint; the over-approximation only costs Safe fixes.
func valueTableCTENames(a *sqlir.FlatAST) map[string]struct{} {
	type cteBody struct {
		name  string
		query uint32
	}

	var bodies []cteBody
	out := make(map[string]struct{})
	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) != googlesql.ASTNodeKindAstAliasedQuery {
			continue
		}

		body := cteBody{query: sqlir.InvalidNode}
		for c := a.Nodes[id].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			switch a.Kind(c) {
			case googlesql.ASTNodeKindAstIdentifier:
				body.name = strings.ToLower(identValue(a, c))
			case googlesql.ASTNodeKindAstQuery:
				body.query = c
			default:
			}
		}

		if body.name == "" || body.query == sqlir.InvalidNode {
			continue
		}

		if subtreeHasAnyKind(a, body.query,
			googlesql.ASTNodeKindAstSelectAs, googlesql.ASTNodeKindAstUnnestExpression) {
			out[body.name] = struct{}{}

			continue
		}

		bodies = append(bodies, body)
	}

	for changed := true; changed; {
		changed = false
		for _, b := range bodies {
			if _, done := out[b.name]; done || !bqi009ReferencesTableName(a, b.query, out) {
				continue
			}

			out[b.name] = struct{}{}
			changed = true
		}
	}

	return out
}

// bqi009ReferencesTableName reports whether a single-part table name under
// root (a FROM item or a TABLE clause) is one of names.
func bqi009ReferencesTableName(a *sqlir.FlatAST, root uint32, names map[string]struct{}) bool {
	if len(names) == 0 {
		return false
	}

	end := a.Nodes[root].SubtreeEnd
	for i := root; i < end; i++ {
		var pathID uint32
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstTablePathExpression, googlesql.ASTNodeKindAstTableClause:
			pathID = a.ChildByKind(i, googlesql.ASTNodeKindAstPathExpression)
		default:
			continue
		}

		if pathID == sqlir.InvalidNode {
			continue
		}

		if parts := a.PathParts(pathID); len(parts) == 1 {
			if _, hit := names[strings.ToLower(parts[0])]; hit {
				return true
			}
		}
	}

	return false
}

// subtreeHasAnyKind reports whether root's subtree contains a node of kinds.
func subtreeHasAnyKind(a *sqlir.FlatAST, root uint32, kinds ...googlesql.ASTNodeKind) bool {
	end := a.Nodes[root].SubtreeEnd
	for j := root; j < end; j++ {
		for _, k := range kinds {
			if a.Kind(j) == k {
				return true
			}
		}
	}

	return false
}
