package rules

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
)

// --- BQP009: Self-join against a MAX/MIN aggregate of the same table ---

// dedupAggSide describes a GROUP BY subquery or CTE projecting MAX/MIN
// columns over a single table.
type dedupAggSide struct {
	tablePath  []string
	fromID     uint32
	alias      string
	extremeFns map[string]string // lowercase output alias -> MAX or MIN
}

func checkBQP009Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	switch a.Payload(nodeIdx) {
	case "", "INNER":
	default:
		return
	}

	if a.Nodes[nodeIdx].Flags&sqlir.FlagNatural != 0 {
		return
	}

	lhs, rhs, ok := joinOperands(a, nodeIdx)
	if !ok {
		return
	}

	for _, pair := range [2][2]uint32{{lhs, rhs}, {rhs, lhs}} {
		baseID, aggID := pair[0], pair[1]
		agg, ok := analyzeDedupAggSide(a, aggID)
		if !ok {
			continue
		}

		base, ok := matchingBaseSource(a, baseID, agg.fromID, agg.tablePath)
		if !ok {
			continue
		}

		fn, ok := joinMatchesExtremeColumn(a, nodeIdx, agg, base)
		if !ok {
			continue
		}

		var fixes []FixSpec
		if fx, ok := bqp009QualifyFix(ctx, nodeIdx, baseID, aggID, agg, base); ok {
			fixes = []FixSpec{fx}
		}

		ctx.Report(Finding{
			Code:  "BQP009",
			Fixes: fixes,
			Span:  nodeSpan(a, aggID),
			Message: fmt.Sprintf(
				"self-join against a %s aggregate of %s scans the table twice and shuffles it for the join; keep the latest rows in one pass with QUALIFY ROW_NUMBER() OVER (PARTITION BY ... ORDER BY ... DESC) = 1 (RANK() keeps ties like the join does)",
				fn, strings.Join(agg.tablePath, "."),
			),
		})

		return
	}
}

// analyzeDedupAggSide recognizes `(SELECT k, MAX(c) AS m FROM t GROUP BY k)`,
// its pipe form, and CTE references to either.
func analyzeDedupAggSide(a *sqlir.FlatAST, id uint32) (dedupAggSide, bool) {
	var queryID uint32
	alias := extractNodeAlias(a, id)
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstTableSubquery:
		queryID = a.ChildByKind(id, googlesql.ASTNodeKindAstQuery)
	case googlesql.ASTNodeKindAstTablePathExpression:
		if isUnnestTableExpr(a, id) {
			return dedupAggSide{}, false
		}

		parts := a.PathParts(a.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression))
		if len(parts) != 1 {
			return dedupAggSide{}, false
		}

		cte, ok := a.Scope().LookupCTE(parts[0], id)
		if !ok || cte.IsRecursive {
			return dedupAggSide{}, false
		}

		queryID = cte.QueryNode
		if alias == "" {
			alias = parts[0]
		}
	default:
		return dedupAggSide{}, false
	}

	if queryID == sqlir.InvalidNode || a.Kind(queryID) != googlesql.ASTNodeKindAstQuery {
		return dedupAggSide{}, false
	}

	selID, fromItem, ok := dedupAggQueryShape(a, queryID)
	if !ok || a.Kind(fromItem) != googlesql.ASTNodeKindAstTablePathExpression || isUnnestTableExpr(a, fromItem) {
		return dedupAggSide{}, false
	}

	path := normalizedTablePath(a, fromItem)
	if len(path) == 0 {
		return dedupAggSide{}, false
	}

	extremes := extremeAggregateAliases(a, selID)
	if len(extremes) == 0 {
		return dedupAggSide{}, false
	}

	return dedupAggSide{tablePath: path, fromID: fromItem, alias: strings.ToLower(alias), extremeFns: extremes}, true
}

// dedupAggQueryShape returns the aggregating SELECT and its single FROM item
// for a plain `SELECT ... FROM t [WHERE] GROUP BY` query or the pipe form
// `FROM t [|> WHERE] |> AGGREGATE ... GROUP BY`.
func dedupAggQueryShape(a *sqlir.FlatAST, queryID uint32) (selID, fromItem uint32, ok bool) {
	selID, fromItem = sqlir.InvalidNode, sqlir.InvalidNode
	for c := a.Nodes[queryID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstSelect:
			if selID != sqlir.InvalidNode || fromItem != sqlir.InvalidNode {
				return 0, 0, false
			}

			selID = c
			fromItem = singleFromItem(a, a.ChildByKind(c, googlesql.ASTNodeKindAstFromClause))
		case googlesql.ASTNodeKindAstFromQuery:
			if fromItem != sqlir.InvalidNode {
				return 0, 0, false
			}

			fromItem = singleFromItem(a, a.ChildByKind(c, googlesql.ASTNodeKindAstFromClause))
		case googlesql.ASTNodeKindAstPipeWhere:
		case googlesql.ASTNodeKindAstPipeAggregate:
			if selID != sqlir.InvalidNode {
				return 0, 0, false
			}

			selID = a.ChildByKind(c, googlesql.ASTNodeKindAstSelect)
		default:
			return 0, 0, false
		}
	}

	if selID == sqlir.InvalidNode || fromItem == sqlir.InvalidNode {
		return 0, 0, false
	}

	if a.ChildByKind(selID, googlesql.ASTNodeKindAstHaving) != sqlir.InvalidNode ||
		a.ChildByKind(selID, googlesql.ASTNodeKindAstQualify) != sqlir.InvalidNode {
		return 0, 0, false
	}

	return selID, fromItem, true
}

func singleFromItem(a *sqlir.FlatAST, fromID uint32) uint32 {
	if fromID == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	item := a.Nodes[fromID].FirstChild
	if item == sqlir.InvalidNode || a.Nodes[item].NextSibling != sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	return item
}

func normalizedTablePath(a *sqlir.FlatAST, tablePathExprID uint32) []string {
	parts := splitQualifiedParts(a.PathParts(a.ChildByKind(tablePathExprID, googlesql.ASTNodeKindAstPathExpression)))
	for i := range parts {
		parts[i] = strings.ToLower(parts[i])
	}

	return parts
}

// sameCTEBinding reports whether a single-part table name binds to the same
// CTE (or to no CTE) at both reference sites.
func sameCTEBinding(a *sqlir.FlatAST, refA, refB uint32, path []string) bool {
	if len(path) != 1 {
		return true
	}

	cteA, okA := a.Scope().LookupCTE(path[0], refA)
	cteB, okB := a.Scope().LookupCTE(path[0], refB)

	return okA == okB && (!okA || cteA.EntryNode == cteB.EntryNode)
}

// sameTablePath reports whether two normalized paths name the same table,
// allowing an omitted default project on one side.
func sameTablePath(x, y []string) bool {
	if len(x) == 0 || len(y) == 0 {
		return false
	}

	if len(x) > len(y) {
		x, y = y, x
	}

	if len(x) == 1 && len(y) != 1 {
		return false
	}

	off := len(y) - len(x)
	for i := range x {
		if x[i] != y[off+i] {
			return false
		}
	}

	return true
}

// extremeAggregateAliases maps explicit SELECT aliases of MAX(col)/MIN(col)
// projections to the aggregate name.
func extremeAggregateAliases(a *sqlir.FlatAST, selID uint32) map[string]string {
	out := make(map[string]string)
	for _, entry := range a.Scope().SelectAliases(selID) {
		if entry.Alias == "" || entry.ExprNode == sqlir.InvalidNode || a.Kind(entry.ExprNode) != googlesql.ASTNodeKindAstFunctionCall {
			continue
		}

		if a.Nodes[entry.ExprNode].Flags&(sqlir.FlagDistinct|sqlir.FlagChainedCall) != 0 {
			continue
		}

		name, args := functionCallNameAndArgs(a, entry.ExprNode)
		if (name == "MAX" || name == "MIN") && len(args) == 1 && a.Kind(args[0]) == googlesql.ASTNodeKindAstPathExpression {
			out[strings.ToLower(entry.Alias)] = name
		}
	}

	return out
}

// matchingBaseSource finds the table source inside baseID that scans path.
func matchingBaseSource(a *sqlir.FlatAST, baseID, aggFromID uint32, path []string) (fromSourceInfo, bool) {
	var sources []fromSourceInfo
	switch a.Kind(baseID) {
	case googlesql.ASTNodeKindAstTablePathExpression:
		if isUnnestTableExpr(a, baseID) {
			return fromSourceInfo{}, false
		}

		parts := a.PathParts(a.ChildByKind(baseID, googlesql.ASTNodeKindAstPathExpression))
		alias := extractNodeAlias(a, baseID)
		if alias == "" {
			alias = pathTail(parts)
		}

		sources = []fromSourceInfo{{nodeID: baseID, kind: fromSourceTable, parts: parts, alias: alias}}
	case googlesql.ASTNodeKindAstJoin:
		sources = collectFromSources(a, baseID)
	case googlesql.ASTNodeKindAstPipeJoinLhsPlaceholder:
		if stage := findAncestorKind(a, baseID, googlesql.ASTNodeKindAstPipeJoin); stage != sqlir.InvalidNode {
			sources = pipeFromSources(a, stage)
		}
	default:
		return fromSourceInfo{}, false
	}

	for _, src := range sources {
		if src.kind != fromSourceTable || src.schemaModified || src.hasPipeAs {
			continue
		}

		if sameTablePath(normalizedTablePath(a, src.nodeID), path) && sameCTEBinding(a, src.nodeID, aggFromID, path) {
			return src, true
		}
	}

	return fromSourceInfo{}, false
}

// joinMatchesExtremeColumn reports whether the join condition equates a base
// column with one of the aggregate side's MAX/MIN outputs.
func joinMatchesExtremeColumn(a *sqlir.FlatAST, joinID uint32, agg dedupAggSide, base fromSourceInfo) (string, bool) {
	if usingID := a.ChildByKind(joinID, googlesql.ASTNodeKindAstUsingClause); usingID != sqlir.InvalidNode {
		fn := ""
		a.ForEachChild(usingID, func(c uint32) bool {
			if f, ok := agg.extremeFns[strings.ToLower(identValue(a, c))]; ok {
				fn = f

				return false
			}

			return true
		})

		return fn, fn != ""
	}

	onID := a.ChildByKind(joinID, googlesql.ASTNodeKindAstOnClause)
	if onID == sqlir.InvalidNode {
		return "", false
	}

	baseAlias := strings.ToLower(base.alias)
	for _, pred := range andConjuncts(a, a.Nodes[onID].FirstChild) {
		if a.Kind(pred) != googlesql.ASTNodeKindAstBinaryExpression || a.Payload(pred) != "=" {
			continue
		}

		lhs, rhs, ok := binaryOperands(a, pred)
		if !ok {
			continue
		}

		for _, pair := range [2][2]uint32{{lhs, rhs}, {rhs, lhs}} {
			if fn, ok := extremeColumnRef(a, pair[0], agg); ok && isBaseColumnRef(a, pair[1], baseAlias, agg.alias) {
				return fn, true
			}
		}
	}

	return "", false
}

func extremeColumnRef(a *sqlir.FlatAST, exprID uint32, agg dedupAggSide) (string, bool) {
	if a.Kind(exprID) != googlesql.ASTNodeKindAstPathExpression {
		return "", false
	}

	parts := a.PathParts(exprID)
	switch len(parts) {
	case 1:
	case 2:
		if !strings.EqualFold(parts[0], agg.alias) {
			return "", false
		}
	default:
		return "", false
	}

	fn, ok := agg.extremeFns[strings.ToLower(pathTail(parts))]

	return fn, ok
}

func isBaseColumnRef(a *sqlir.FlatAST, exprID uint32, baseAlias, aggAlias string) bool {
	if a.Kind(exprID) != googlesql.ASTNodeKindAstPathExpression {
		return false
	}

	parts := a.PathParts(exprID)
	switch len(parts) {
	case 1:
		return true
	case 2:
		head := strings.ToLower(parts[0])

		return head == baseAlias && head != aggAlias
	default:
		return false
	}
}

// bqp009QualifyFix builds a DisplayOnly rewrite for the canonical shape
//
//	SELECT ... FROM t AS b JOIN (SELECT k1, ..., MAX(c) AS m FROM t GROUP BY k1, ...) AS g
//	  ON b.k1 = g.k1 AND ... AND b.c = g.m
//
// into `FROM t AS b QUALIFY RANK() OVER (PARTITION BY b.k1, ... ORDER BY b.c DESC) = 1`.
// RANK() keeps ties like the join; NULL keys and NULL ordering values still
// differ, so the edit is never batch-applied.
func bqp009QualifyFix(
	ctx *ASTContext,
	joinID, baseID, aggID uint32,
	agg dedupAggSide,
	base fromSourceInfo,
) (FixSpec, bool) {
	a := ctx.FlatAST
	fromID := a.Nodes[joinID].Parent
	if fromID == sqlir.InvalidNode || a.Kind(fromID) != googlesql.ASTNodeKindAstFromClause ||
		a.Kind(baseID) != googlesql.ASTNodeKindAstTablePathExpression || len(agg.extremeFns) != 1 {
		return FixSpec{}, false
	}

	selID := a.Nodes[fromID].Parent
	if selID == sqlir.InvalidNode || a.Kind(selID) != googlesql.ASTNodeKindAstSelect || !bqp009OuterSelectRewritable(a, selID, joinID, agg) {
		return FixSpec{}, false
	}

	keys, extremeCol, ok := bqp009AggKeys(a, aggID, agg)
	if !ok || !bqp009OnMatchesKeys(a, joinID, keys, extremeCol, agg, strings.ToLower(base.alias)) {
		return FixSpec{}, false
	}

	order := formatter.FormatKeyword("DESC", ctx.PrintOpts)
	for _, fn := range agg.extremeFns {
		if fn == "MIN" {
			order = formatter.FormatKeyword("ASC", ctx.PrintOpts)
		}
	}

	over := formatter.FormatKeyword("ORDER BY", ctx.PrintOpts) + " " + base.alias + "." + extremeCol + " " + order
	if len(keys) > 0 {
		qualified := make([]string, len(keys))
		for i, k := range keys {
			qualified[i] = base.alias + "." + k
		}

		over = formatter.FormatKeyword("PARTITION BY", ctx.PrintOpts) + " " + strings.Join(qualified, ", ") + " " + over
	}

	baseSp := nodeSpan(a, baseID)
	joinSp := nodeSpan(a, joinID)
	qualify := formatter.FormatKeyword("QUALIFY", ctx.PrintOpts) + " " + formatter.FormatFunction("RANK", ctx.PrintOpts) + "() " +
		formatter.FormatKeyword("OVER", ctx.PrintOpts) + " (" + over + ") = 1"

	return FixSpec{
		Description:   "Rewrite the self-join as QUALIFY RANK() = 1 (review NULL keys and NULL ordering values)",
		Applicability: ApplicabilityDisplayOnly,
		Edits: []EditSpec{{
			Start:   joinSp.Start,
			End:     joinSp.End,
			NewText: ctx.StmtSQL[baseSp.Start:baseSp.End] + "\n" + qualify,
		}},
	}, true
}

// bqp009OuterSelectRewritable reports whether dropping the aggregate side and
// appending QUALIFY preserves the outer SELECT: no clauses evaluated before
// QUALIFY would change, and nothing outside the join reads the aggregate side.
func bqp009OuterSelectRewritable(a *sqlir.FlatAST, selID, joinID uint32, agg dedupAggSide) bool {
	for _, k := range []googlesql.ASTNodeKind{
		googlesql.ASTNodeKindAstWhereClause,
		googlesql.ASTNodeKindAstGroupBy,
		googlesql.ASTNodeKindAstHaving,
		googlesql.ASTNodeKindAstQualify,
		googlesql.ASTNodeKindAstWindowClause,
	} {
		if a.ChildByKind(selID, k) != sqlir.InvalidNode {
			return false
		}
	}

	if listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList); listID == sqlir.InvalidNode ||
		subtreeHasKind(a, listID, googlesql.ASTNodeKindAstStar, googlesql.ASTNodeKindAstStarWithModifiers) {
		return false
	}

	scope := a.Nodes[selID].Parent
	if scope == sqlir.InvalidNode {
		scope = selID
	}

	skipStart, skipEnd := joinID, a.Nodes[joinID].SubtreeEnd
	end := a.Nodes[scope].SubtreeEnd
	for i := scope; i < end; i++ {
		if i >= skipStart && i < skipEnd {
			i = skipEnd - 1

			continue
		}

		if a.Kind(i) != googlesql.ASTNodeKindAstIdentifier {
			continue
		}

		name := strings.ToLower(identValue(a, i))
		if name == agg.alias {
			return false
		}

		if _, isExtreme := agg.extremeFns[name]; isExtreme {
			return false
		}
	}

	return true
}

// bqp009AggKeys returns the GROUP BY key names and the MAX/MIN argument column
// of a plain aggregate side whose SELECT list is exactly keys + one extreme.
func bqp009AggKeys(a *sqlir.FlatAST, aggID uint32, agg dedupAggSide) (keys []string, extremeCol string, ok bool) {
	queryID := a.ChildByKind(aggID, googlesql.ASTNodeKindAstQuery)
	if a.Kind(aggID) == googlesql.ASTNodeKindAstTablePathExpression {
		parts := a.PathParts(a.ChildByKind(aggID, googlesql.ASTNodeKindAstPathExpression))
		if cte, found := a.Scope().LookupCTE(pathTail(parts), aggID); found {
			queryID = cte.QueryNode
		}
	}

	if queryID == sqlir.InvalidNode {
		return nil, "", false
	}

	selID := a.ChildByKind(queryID, googlesql.ASTNodeKindAstSelect)
	if selID == sqlir.InvalidNode || a.Nodes[queryID].FirstChild != selID || a.Nodes[selID].NextSibling != sqlir.InvalidNode ||
		a.ChildByKind(selID, googlesql.ASTNodeKindAstWhereClause) != sqlir.InvalidNode {
		return nil, "", false
	}

	keys, ok = groupByColumnNames(a, selID)
	if !ok {
		return nil, "", false
	}

	extremeCol, ok = keysAndExtremeOnly(a, selID, keys, agg)

	return keys, extremeCol, ok
}

// groupByColumnNames returns the single-identifier GROUP BY keys of selID;
// ok is false when any key is an expression or ordinal.
func groupByColumnNames(a *sqlir.FlatAST, selID uint32) ([]string, bool) {
	gb := a.ChildByKind(selID, googlesql.ASTNodeKindAstGroupBy)
	if gb == sqlir.InvalidNode {
		return nil, true
	}

	var keys []string
	valid := true
	a.ForEachChild(gb, func(item uint32) bool {
		expr := a.Nodes[item].FirstChild
		if a.Kind(item) != googlesql.ASTNodeKindAstGroupingItem || expr == sqlir.InvalidNode ||
			a.Kind(expr) != googlesql.ASTNodeKindAstPathExpression || len(a.PathParts(expr)) != 1 {
			valid = false

			return false
		}

		keys = append(keys, a.PathParts(expr)[0])

		return true
	})

	return keys, valid
}

// keysAndExtremeOnly reports whether the SELECT list of selID projects exactly
// the unaliased keys plus one MAX/MIN(col), returning col.
func keysAndExtremeOnly(a *sqlir.FlatAST, selID uint32, keys []string, agg dedupAggSide) (string, bool) {
	entries := a.Scope().SelectAliases(selID)
	if len(entries) != len(keys)+1 {
		return "", false
	}

	extremeCol := ""
	for _, entry := range entries {
		if _, isExtreme := agg.extremeFns[strings.ToLower(entry.Alias)]; isExtreme && a.Kind(entry.ExprNode) == googlesql.ASTNodeKindAstFunctionCall {
			_, args := functionCallNameAndArgs(a, entry.ExprNode)
			parts := a.PathParts(args[0])
			if len(parts) != 1 {
				return "", false
			}

			extremeCol = parts[0]

			continue
		}

		if a.Kind(entry.ExprNode) != googlesql.ASTNodeKindAstPathExpression || entry.AliasNode != sqlir.InvalidNode {
			return "", false
		}

		parts := a.PathParts(entry.ExprNode)
		if len(parts) != 1 || !slices.ContainsFunc(keys, func(k string) bool { return strings.EqualFold(k, parts[0]) }) {
			return "", false
		}
	}

	return extremeCol, extremeCol != ""
}

// bqp009OnMatchesKeys reports whether the ON clause is exactly the qualified
// equalities base.k = agg.k for every key plus base.c = agg.m.
func bqp009OnMatchesKeys(a *sqlir.FlatAST, joinID uint32, keys []string, extremeCol string, agg dedupAggSide, baseAlias string) bool {
	onID := a.ChildByKind(joinID, googlesql.ASTNodeKindAstOnClause)
	if onID == sqlir.InvalidNode {
		return false
	}

	want := make(map[string]string, len(keys)+1)
	for _, k := range keys {
		want[strings.ToLower(k)] = strings.ToLower(k)
	}

	for m := range agg.extremeFns {
		want[m] = strings.ToLower(extremeCol)
	}

	conjuncts := andConjuncts(a, a.Nodes[onID].FirstChild)
	if len(conjuncts) != len(want) {
		return false
	}

	for _, pred := range conjuncts {
		if a.Kind(pred) != googlesql.ASTNodeKindAstBinaryExpression || a.Payload(pred) != "=" {
			return false
		}

		lhs, rhs, ok := binaryOperands(a, pred)
		if !ok {
			return false
		}

		matched := false
		for _, pair := range [2][2]uint32{{lhs, rhs}, {rhs, lhs}} {
			bq, bcol, bok := qualifiedColumn(a, pair[0])
			gq, gcol, gok := qualifiedColumn(a, pair[1])
			if bok && gok && bq == baseAlias && gq == agg.alias && want[gcol] == bcol {
				delete(want, gcol)
				matched = true

				break
			}
		}

		if !matched {
			return false
		}
	}

	return len(want) == 0
}

func qualifiedColumn(a *sqlir.FlatAST, exprID uint32) (qual, col string, ok bool) {
	if a.Kind(exprID) != googlesql.ASTNodeKindAstPathExpression {
		return "", "", false
	}

	parts := a.PathParts(exprID)
	if len(parts) != 2 {
		return "", "", false
	}

	return strings.ToLower(parts[0]), strings.ToLower(parts[1]), true
}
