package rules

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// --- AM01: SELECT DISTINCT combined with GROUP BY ---

func checkAM01Node(ctx *ASTContext, selID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if a.Nodes[selID].Flags&sqlir.FlagDistinct == 0 ||
		a.ChildByKind(selID, googlesql.ASTNodeKindAstGroupBy) == sqlir.InvalidNode {
		return
	}

	listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return
	}

	searchEnd := int(a.Nodes[listID].Start)
	if as := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs); as != sqlir.InvalidNode {
		searchEnd = min(searchEnd, int(a.Nodes[as].Start))
	}

	distinctTok, found := syntax.FindSQLWord(a.Tokens, a.SQL, int(a.Nodes[selID].Start), searchEnd, "DISTINCT")
	span := nodeSpan(a, selID)
	if found {
		span = syntax.ByteSpan{Start: distinctTok.Start, End: distinctTok.End}
	}

	gbID := a.ChildByKind(selID, googlesql.ASTNodeKindAstGroupBy)
	if !am01DistinctRedundant(a, listID, gbID) {
		ctx.Report(Finding{
			Code: "AM01",
			Span: span,
			Message: "SELECT DISTINCT combined with GROUP BY is ambiguous; " +
				"DISTINCT can still merge groups whose keys are not all selected",
		})

		return
	}

	var fixes []FixSpec
	if found {
		end := distinctTok.End
		for i := syntax.TokenIndexFrom(a.Tokens, end); i < len(a.Tokens); i++ {
			tok := a.Tokens[i]
			if tok.Kind != syntax.TokenWhitespace && tok.Kind != syntax.TokenNewline {
				break
			}

			end = tok.End
		}

		fixes = []FixSpec{{
			Description:   "Remove DISTINCT already implied by GROUP BY",
			Applicability: ApplicabilityUnsafe,
			Edits:         []EditSpec{{Start: distinctTok.Start, End: end, NewText: ""}},
		}}
	}

	ctx.Report(Finding{
		Code:    "AM01",
		Span:    span,
		Message: "SELECT DISTINCT combined with GROUP BY is ambiguous; GROUP BY already yields one row per group",
		Fixes:   fixes,
	})
}

// am01DistinctRedundant reports whether GROUP BY already makes every output
// row distinct: each grouping key is projected by the select list (ordinal,
// alias, or identical expression; GROUP BY ALL projects its keys by
// definition), and no window function recomputes values over the grouped
// rows. Grouping sets, ROLLUP, CUBE, stars, and unprojected keys leave
// DISTINCT able to merge groups.
func am01DistinctRedundant(a *sqlir.FlatAST, listID, gbID uint32) bool {
	if gbID == sqlir.InvalidNode {
		return false
	}

	items := childList(a, listID)
	for _, col := range items {
		expr := a.Nodes[col].FirstChild
		if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn || expr == sqlir.InvalidNode {
			return false
		}

		switch a.Kind(expr) {
		case googlesql.ASTNodeKindAstStar, googlesql.ASTNodeKindAstStarWithModifiers,
			googlesql.ASTNodeKindAstDotStar, googlesql.ASTNodeKindAstDotStarWithModifiers:
			return false
		default:
		}

		if subtreeHasAnyKind(a, expr, googlesql.ASTNodeKindAstAnalyticFunctionCall) {
			return false
		}
	}

	keys := childList(a, gbID)
	if len(keys) == 0 {
		return false
	}

	for _, k := range keys {
		if a.Kind(k) == googlesql.ASTNodeKindAstGroupByAll {
			continue
		}

		if _, _, ok := groupingKeySelectIndex(a, k, items); !ok {
			return false
		}
	}

	return true
}

// --- AM03: mixed explicit and implicit ORDER BY directions ---

func checkAM03Node(ctx *ASTContext, orderID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	const dirFlags = sqlir.FlagOrderAsc | sqlir.FlagOrderDesc

	var items []uint32
	explicit := false
	for c := a.Nodes[orderID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstOrderingExpression {
			continue
		}

		items = append(items, c)
		if a.Nodes[c].Flags&dirFlags != 0 {
			explicit = true
		}
	}

	if !explicit || len(items) < 2 {
		return
	}

	asc := formatter.FormatKeyword("ASC", ctx.PrintOpts)
	for _, item := range items {
		if a.Nodes[item].Flags&dirFlags != 0 {
			continue
		}

		limit := int(a.Nodes[item].End)
		if no := a.ChildByKind(item, googlesql.ASTNodeKindAstNullOrder); no != sqlir.InvalidNode {
			limit = int(a.Nodes[no].Start)
		}

		var fixes []FixSpec
		// A trailing Jinja expression may render its own direction
		// ({{ sort_col }} -> "x DESC"), so no ASC is appended after it.
		if last, ok := syntax.LastCodeToken(a.Tokens, int(a.Nodes[item].Start), limit); ok && last.Mode == syntax.ModeSQL &&
			!strings.Contains(last.Text(a.SQL), jinjaExprMarker) {
			fixes = []FixSpec{{
				Description:   "Add explicit ASC",
				Applicability: ApplicabilitySafe,
				Edits:         []EditSpec{{Start: last.End, End: last.End, NewText: " " + asc}},
			}}
		}

		ctx.Report(Finding{
			Code:    "AM03",
			Span:    nodeSpan(a, item),
			Message: "ORDER BY mixes explicit and implicit sort directions; add explicit ASC",
			Fixes:   fixes,
		})
	}
}

// --- AM05: bare JOIN without an explicit join type ---

func checkAM05Node(ctx *ASTContext, joinID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if a.Nodes[joinID].Flags&sqlir.FlagNatural != 0 {
		return
	}

	mode := "inner"
	if v, ok := ctx.RuleOptions("AM05").String("fully_qualify_join_types"); ok {
		mode = strings.ToLower(strings.TrimSpace(v))
	}

	hasType, isOuterType := sfaJoinTypeInfo(a.Payload(joinID))
	locID := a.ChildByKind(joinID, googlesql.ASTNodeKindAstLocation)
	span := nodeSpan(a, joinID)
	if locID != sqlir.InvalidNode {
		span = nodeSpan(a, locID)
	}

	if !hasType && (mode == "inner" || mode == "both") {
		ctx.Report(Finding{
			Code:    "AM05",
			Span:    span,
			Message: "bare JOIN; use explicit INNER JOIN",
			Fixes:   sfaInnerJoinFix(ctx, a, locID),
		})

		return
	}

	if isOuterType && (mode == "outer" || mode == "both") && a.Nodes[joinID].Flags&sqlir.FlagOuterJoin == 0 {
		ctx.Report(Finding{
			Code:    "AM05",
			Span:    span,
			Message: "outer join without OUTER keyword; use explicit LEFT/RIGHT/FULL OUTER JOIN",
		})
	}
}

// sfaJoinTypeInfo reports whether a Join payload names an explicit join type
// and whether that type is an outer join.
func sfaJoinTypeInfo(payload string) (hasType, isOuter bool) {
	for part := range strings.SplitSeq(payload, ", ") {
		switch part {
		case "COMMA", "CROSS", "INNER":
			hasType = true
		case "LEFT", "RIGHT", "FULL":
			hasType = true
			isOuter = true
		default:
		}
	}

	return hasType, isOuter
}

// sfaInnerJoinFix inserts INNER before the first join keyword (JOIN or a join hint).
func sfaInnerJoinFix(ctx *ASTContext, a *sqlir.FlatAST, locID uint32) []FixSpec {
	if locID == sqlir.InvalidNode {
		return nil
	}

	first, ok := syntax.FirstCodeToken(a.Tokens, int(a.Nodes[locID].Start), int(a.Nodes[locID].End))
	if !ok || first.Mode != syntax.ModeSQL || first.Kind != syntax.TokenIdent {
		return nil
	}

	return []FixSpec{{
		Description:   "Use explicit INNER JOIN",
		Applicability: ApplicabilitySafe,
		Edits: []EditSpec{{
			Start:   first.Start,
			End:     first.Start,
			NewText: formatter.FormatKeyword("INNER", ctx.PrintOpts) + " ",
		}},
	}}
}

// --- AM07: set operation inputs with mismatched column counts ---

func checkAM07Node(ctx *ASTContext, nodeID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	// A successfully resolved statement already proves its set operations are
	// column-compatible; only script containers keep the AST verdict because
	// their inner statements resolve independently.
	if ctx.FlatResolved != nil && !sfaIsScriptContainer(a.Kind(0)) {
		return
	}

	if sfaSetOpMatchesByName(a, nodeID) {
		return
	}

	inputs, refCount, refKnown := sfaSetOpCountInputs(a, nodeID)
	for _, in := range inputs {
		n, ok := sfaQueryExprColumnCount(a, in)
		if !ok {
			continue
		}

		if !refKnown {
			refCount, refKnown = n, true

			continue
		}

		if n != refCount {
			ctx.Report(Finding{
				Code:    "AM07",
				Span:    nodeSpan(a, in),
				Message: fmt.Sprintf("set operation input has %d columns but the preceding input has %d", n, refCount),
			})

			return
		}
	}
}

// sfaSetOpCountInputs returns the inputs of a classic or pipe set operation,
// plus the pipe input column count when the preceding stage fixes it.
func sfaSetOpCountInputs(a *sqlir.FlatAST, nodeID uint32) (inputs []uint32, refCount int, refKnown bool) {
	switch a.Kind(nodeID) {
	case googlesql.ASTNodeKindAstSetOperation:
		return sfaSetOpInputs(a, nodeID), 0, false
	case googlesql.ASTNodeKindAstPipeSetOperation:
		for c := a.Nodes[nodeID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			if a.Kind(c) == googlesql.ASTNodeKindAstQuery {
				inputs = append(inputs, c)
			}
		}

		refCount, refKnown = sfaPipeInputColumnCount(a, nodeID)

		return inputs, refCount, refKnown
	default:
		return nil, 0, false
	}
}

func sfaIsScriptContainer(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstBeginEndBlock,
		googlesql.ASTNodeKindAstIfStatement,
		googlesql.ASTNodeKindAstWhileStatement,
		googlesql.ASTNodeKindAstRepeatStatement,
		googlesql.ASTNodeKindAstForInStatement,
		googlesql.ASTNodeKindAstCaseStatement:
		return true
	default:
		return false
	}
}

// sfaQueryExprColumnCount returns the statically known output column count of
// a query expression, or false when wildcards or pipes make it unknown.
func sfaQueryExprColumnCount(a *sqlir.FlatAST, id uint32) (int, bool) {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstSelect:
		return sfaSelectColumnCount(a, id)
	case googlesql.ASTNodeKindAstQuery:
		expr, ok := sfaQueryBodyExpr(a, id)
		if !ok {
			return 0, false
		}

		return sfaQueryExprColumnCount(a, expr)
	case googlesql.ASTNodeKindAstSetOperation:
		inputs := sfaSetOpInputs(a, id)
		if len(inputs) == 0 || sfaSetOpMatchesByName(a, id) {
			return 0, false
		}

		return sfaQueryExprColumnCount(a, inputs[0])
	default:
		return 0, false
	}
}

// sfaSelectColumnCount counts select-list columns, treating SELECT AS
// STRUCT/VALUE as one column and any wildcard as unknown.
func sfaSelectColumnCount(a *sqlir.FlatAST, sel uint32) (int, bool) {
	if a.ChildByKind(sel, googlesql.ASTNodeKindAstSelectAs) != sqlir.InvalidNode {
		return 1, true
	}

	listID := a.ChildByKind(sel, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return 0, false
	}

	n := 0
	for c := a.Nodes[listID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		if sfaIsWildcardKind(a.Kind(selectColExprNode(a, c))) {
			return 0, false
		}

		n++
	}

	return n, n > 0
}

// sfaQueryBodyExpr returns the query expression of a pipe-free Query node.
func sfaQueryBodyExpr(a *sqlir.FlatAST, q uint32) (uint32, bool) {
	expr := sqlir.InvalidNode
	for c := a.Nodes[q].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		k := a.Kind(c)
		if isPipeStageKind(k) || k == googlesql.ASTNodeKindAstFromQuery {
			return sqlir.InvalidNode, false
		}

		switch k {
		case googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstSetOperation, googlesql.ASTNodeKindAstQuery:
			if expr == sqlir.InvalidNode {
				expr = c
			}
		default:
		}
	}

	return expr, expr != sqlir.InvalidNode
}

// sfaPipeInputColumnCount returns the known column count flowing into a pipe
// set-operation stage when the immediately preceding stage fixes it.
func sfaPipeInputColumnCount(a *sqlir.FlatAST, stageID uint32) (int, bool) {
	container := a.Nodes[stageID].Parent
	if container == sqlir.InvalidNode {
		return 0, false
	}

	prev := sqlir.InvalidNode
	for c := a.Nodes[container].FirstChild; c != sqlir.InvalidNode && c != stageID; c = a.Nodes[c].NextSibling {
		prev = c
	}

	if prev == sqlir.InvalidNode {
		return 0, false
	}

	switch a.Kind(prev) {
	case googlesql.ASTNodeKindAstPipeSelect:
		sel := a.ChildByKind(prev, googlesql.ASTNodeKindAstSelect)
		if sel == sqlir.InvalidNode {
			return 0, false
		}

		return sfaQueryExprColumnCount(a, sel)
	case googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstSetOperation, googlesql.ASTNodeKindAstQuery:
		return sfaQueryExprColumnCount(a, prev)
	default:
		return 0, false
	}
}

func sfaIsWildcardKind(k googlesql.ASTNodeKind) bool {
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
