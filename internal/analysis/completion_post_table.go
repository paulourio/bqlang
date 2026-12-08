package analysis

import (
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/tokscan"
)

type postTableKind uint8

const (
	postTableNone postTableKind = iota
	postTableExplicitAlias
	postTableSelectFrom
	postTablePipeFrom
	postTableDelete
	postTableUpdate
	postTableInsert
	postTableMerge
)

type postTableContext struct {
	kind     postTableKind
	hasAlias bool
	inJoin   bool
}

var (
	selectFromFollowKeywords = []string{
		"WHERE", "GROUP BY", "HAVING", "QUALIFY",
		"ORDER BY", "LIMIT", "OFFSET", "UNION ALL",
	}
	joinClauseKeywords = []string{
		"JOIN", "LEFT JOIN", "INNER JOIN", "RIGHT JOIN", "FULL JOIN", "CROSS JOIN",
	}
)

// completePostTableContext returns only the SQL clause keywords that can
// follow a table reference (or nil in an explicit alias position such as
// "FROM `table` AS |"), never functions, columns, or expression operators.
func completePostTableContext(ctx postTableContext) []CompletionItem {
	var kws []string

	switch ctx.kind {
	case postTableExplicitAlias:
		return nil
	case postTableSelectFrom:
		if !ctx.hasAlias {
			kws = append(kws, "AS")
		}
		if ctx.inJoin {
			kws = append(kws, "ON", "USING")
		}
		kws = append(kws, selectFromFollowKeywords...)
		kws = append(kws, joinClauseKeywords...)
	case postTablePipeFrom:
		if !ctx.hasAlias {
			kws = append(kws, "AS")
		}
		if ctx.inJoin {
			kws = append(kws, "ON", "USING")
		}
		kws = append(kws, joinClauseKeywords...)
	case postTableDelete:
		if !ctx.hasAlias {
			kws = append(kws, "AS")
		}
		kws = append(kws, "WHERE")
	case postTableUpdate:
		if !ctx.hasAlias {
			kws = append(kws, "AS")
		}
		kws = append(kws, "SET")
	case postTableInsert:
		kws = []string{"VALUES", "SELECT", "WITH"}
	case postTableMerge:
		if !ctx.hasAlias {
			kws = append(kws, "AS")
		}
		kws = append(kws, "USING")
	default:
		return nil
	}

	items := make([]CompletionItem, 0, len(kws))
	for _, kw := range kws {
		items = append(items, CompletionItem{
			Label:    kw,
			Kind:     CompletionKindKeyword,
			Detail:   "SQL keyword",
			SortText: "4_" + kw,
		})
	}

	return items
}

func isAfterExplicitAS(stmtSQL string, localOff int) bool {
	if localOff <= 0 || localOff > len(stmtSQL) {
		return false
	}

	prefix := stmtSQL[:localOff]
	toks := syntax.Scan(prefix)
	i := len(toks) - 1
	if i >= 0 && (toks[i].Kind == syntax.TokenIdent || (toks[i].Kind == syntax.TokenBacktickIdent && toks[i].Unclosed)) {
		i--
	}

	i = tokscan.PrevNonTrivia(toks, i)
	if i < 0 || toks[i].Kind != syntax.TokenIdent || !strings.EqualFold(toks[i].Text(prefix), "AS") {
		return false
	}

	// Exclude "FOR SYSTEM_TIME AS [OF]".
	prev := tokscan.PrevNonTrivia(toks, i-1)
	if prev >= 0 && toks[prev].Kind == syntax.TokenIdent && strings.EqualFold(toks[prev].Text(prefix), "SYSTEM_TIME") {
		return false
	}

	return true
}

func detectPostTableFromFlatAST(
	flat *sqlir.FlatAST,
	cursorID uint32,
	stmtSQL string,
	localOff int,
) (postTableContext, bool) {
	if flat == nil || cursorID == sqlir.InvalidNode {
		return postTableContext{}, false
	}

	parent := flat.Nodes[cursorID].Parent
	if parent == sqlir.InvalidNode || flat.Kind(parent) != googlesql.ASTNodeKindAstAlias {
		return postTableContext{}, false
	}

	if isAfterExplicitAS(stmtSQL, localOff) {
		return postTableContext{kind: postTableExplicitAlias}, true
	}

	owner := flat.Nodes[parent].Parent
	if owner == sqlir.InvalidNode {
		return postTableContext{}, false
	}

	switch flat.Kind(owner) {
	case googlesql.ASTNodeKindAstTablePathExpression,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
		googlesql.ASTNodeKindAstTvf,
		googlesql.ASTNodeKindAstPivotClause,
		googlesql.ASTNodeKindAstUnpivotClause,
		googlesql.ASTNodeKindAstWithOffset:
		return postTableContextFromTableExprOwner(flat, owner)
	case googlesql.ASTNodeKindAstDeleteStatement:
		return postTableContext{kind: postTableDelete}, true
	case googlesql.ASTNodeKindAstUpdateStatement:
		return postTableContext{kind: postTableUpdate}, true
	case googlesql.ASTNodeKindAstMergeStatement:
		return postTableContext{kind: postTableMerge}, true
	case googlesql.ASTNodeKindAstPipeAs:
		return postTableContext{kind: postTableExplicitAlias}, true
	default:
		return postTableContext{}, false
	}
}

func postTableContextFromTableExprOwner(flat *sqlir.FlatAST, owner uint32) (postTableContext, bool) {
	inJoin := false
	child := owner

	for cur := flat.Nodes[owner].Parent; cur != sqlir.InvalidNode; cur = flat.Nodes[cur].Parent {
		switch flat.Kind(cur) {
		case googlesql.ASTNodeKindAstJoin:
			if !inJoin && isUnconditionedExplicitJoinRHS(flat, cur, child) {
				inJoin = true
			}
		case googlesql.ASTNodeKindAstFromClause:
			return postTableContextForFromClause(flat, cur, inJoin)
		case googlesql.ASTNodeKindAstPipeJoin:
			if !inJoin && isUnconditionedExplicitPipeJoin(flat, cur, child, owner) {
				inJoin = true
			}

			return postTableContext{kind: postTablePipeFrom, inJoin: inJoin}, true
		default:
		}
		child = cur
	}

	return postTableContext{}, false
}

func postTableContextForFromClause(flat *sqlir.FlatAST, fromID uint32, inJoin bool) (postTableContext, bool) {
	parent := flat.Nodes[fromID].Parent
	if parent == sqlir.InvalidNode {
		return postTableContext{}, false
	}

	switch flat.Kind(parent) {
	case googlesql.ASTNodeKindAstSelect:
		return postTableContext{kind: postTableSelectFrom, inJoin: inJoin}, true
	case googlesql.ASTNodeKindAstFromQuery:
		return postTableContext{kind: postTablePipeFrom, inJoin: inJoin}, true
	default:
		return postTableContext{}, false
	}
}

func hasJoinCondition(flat *sqlir.FlatAST, id uint32) bool {
	return flat.ChildByKind(id, googlesql.ASTNodeKindAstOnClause) != sqlir.InvalidNode ||
		flat.ChildByKind(id, googlesql.ASTNodeKindAstUsingClause) != sqlir.InvalidNode
}

func isUnconditionedExplicitJoinRHS(flat *sqlir.FlatAST, joinID, rhsChild uint32) bool {
	lhs := flat.Nodes[joinID].FirstChild
	if lhs == sqlir.InvalidNode || lhs == rhsChild || hasJoinCondition(flat, joinID) {
		return false
	}

	_, lhsEnd, hasLHS := flat.NodeSpan(lhs)
	rhsStart, _, hasRHS := flat.NodeSpan(rhsChild)
	if !hasLHS || !hasRHS || lhsEnd < 0 || rhsStart < lhsEnd || rhsStart > len(flat.SQL) {
		return false
	}

	return gapIsConditionableJoin(flat.SQL[lhsEnd:rhsStart])
}

func isUnconditionedExplicitPipeJoin(flat *sqlir.FlatAST, pipeJoinID, joinOrChild, owner uint32) bool {
	if hasJoinCondition(flat, pipeJoinID) {
		return false
	}

	if joinOrChild != sqlir.InvalidNode && flat.Kind(joinOrChild) == googlesql.ASTNodeKindAstJoin &&
		hasJoinCondition(flat, joinOrChild) {
		return false
	}

	pjStart, _, hasPJ := flat.NodeSpan(pipeJoinID)
	rhsStart, _, hasRHS := flat.NodeSpan(owner)
	if !hasPJ || !hasRHS || pjStart < 0 || rhsStart < pjStart || rhsStart > len(flat.SQL) {
		return false
	}

	return gapIsConditionableJoin(flat.SQL[pjStart:rhsStart])
}

func gapIsConditionableJoin(gap string) bool {
	hasJoin := false
	for _, tok := range syntax.Scan(gap) {
		if tok.Kind != syntax.TokenIdent {
			continue
		}
		switch strings.ToUpper(tok.Text(gap)) {
		case "JOIN":
			hasJoin = true
		case "CROSS":
			return false
		default:
		}
	}

	return hasJoin
}

// detectPostTableFromTokens classifies post-table-reference positions when
// phantom AST parsing fails (e.g. after an already-aliased table such as
// "SELECT * FROM `table` AS t |" or mid-clause "FROM events ORDER B|").
func detectPostTableFromTokens(prefix string) (postTableContext, bool) {
	nt := nonTriviaBeforeCursorWord(prefix)
	if len(nt) == 0 {
		return postTableContext{}, false
	}

	var scopeBuf tokscan.ParenScopeBuf
	pIdx := scopeBuf.Build(prefix, nt)
	scopeStart, ok := enclosingParenScopeStart(prefix, nt, &pIdx)
	if !ok || scopeStart >= len(nt) {
		return postTableContext{}, false
	}

	cur, trailingAS, ok := trimPostTableCursorTail(prefix, nt, scopeStart, len(nt)-1)
	if !ok {
		return postTableContext{}, false
	}

	introIdx, introKW := findEnclosingTableIntroKeyword(prefix, nt, &pIdx, scopeStart, cur)
	if introIdx < 0 || cur <= introIdx || !isCompletedTableItemEnd(prefix, nt[cur]) {
		return postTableContext{}, false
	}

	if trailingAS {
		return postTableContext{kind: postTableExplicitAlias}, true
	}

	hasAlias := tailHasTableAlias(prefix, nt, &pIdx, introIdx+1, cur)

	return classifyPostTableIntro(prefix, nt, &pIdx, scopeStart, introIdx, introKW, hasAlias)
}

func nonTriviaBeforeCursorWord(prefix string) []syntax.Token {
	toks := syntax.Scan(prefix)
	end := len(toks)
	if end > 0 && (toks[end-1].Kind == syntax.TokenIdent || (toks[end-1].Kind == syntax.TokenBacktickIdent && toks[end-1].Unclosed)) {
		end--
	}

	return tokscan.NonTrivia(toks[:end])
}

func trimPostTableCursorTail(
	prefix string,
	nt []syntax.Token,
	scopeStart int,
	cur int,
) (newCur int, trailingAS, ok bool) {
	cur, strippedLead := stripTrailingPostTableClauseLead(prefix, nt, scopeStart, cur)
	if cur < scopeStart {
		return -1, false, false
	}

	if !strippedLead && nt[cur].Kind == syntax.TokenIdent && strings.EqualFold(nt[cur].Text(prefix), "AS") {
		if cur-1 >= scopeStart && nt[cur-1].Kind == syntax.TokenIdent &&
			strings.EqualFold(nt[cur-1].Text(prefix), "SYSTEM_TIME") {
			return -1, false, false
		}
		if cur-1 < scopeStart {
			return -1, false, false
		}

		return cur - 1, true, true
	}

	return cur, false, true
}

func classifyPostTableIntro(
	prefix string,
	nt []syntax.Token,
	pIdx *tokscan.ParenScopeIndex,
	scopeStart int,
	introIdx int,
	introKW string,
	hasAlias bool,
) (postTableContext, bool) {
	switch introKW {
	case "UPDATE":
		return postTableContext{kind: postTableUpdate, hasAlias: hasAlias}, true
	case "INTO":
		return postTableContextForInto(prefix, nt, scopeStart, introIdx, hasAlias)
	case "FROM":
		if introIdx-1 >= scopeStart && nt[introIdx-1].Kind == syntax.TokenIdent &&
			strings.EqualFold(nt[introIdx-1].Text(prefix), "DELETE") {
			return postTableContext{kind: postTableDelete, hasAlias: hasAlias}, true
		}

		kind := postTablePipeFrom
		if hasTopLevelSelectBefore(prefix, nt, pIdx, scopeStart, introIdx) {
			kind = postTableSelectFrom
		}

		return postTableContext{kind: kind, hasAlias: hasAlias}, true
	case "JOIN":
		kind := postTablePipeFrom
		if hasTopLevelSelectBefore(prefix, nt, pIdx, scopeStart, introIdx) {
			kind = postTableSelectFrom
		}

		return postTableContext{
			kind:     kind,
			hasAlias: hasAlias,
			inJoin:   !isCrossJoinAt(prefix, nt, scopeStart, introIdx),
		}, true
	default:
		return postTableContext{}, false
	}
}

func enclosingParenScopeStart(prefix string, nt []syntax.Token, pIdx *tokscan.ParenScopeIndex) (int, bool) {
	if pIdx.OpenDepthEnd == 0 {
		return 0, true
	}

	for i, tok := range slices.Backward(nt) {
		if tok.Kind != syntax.TokenPunct || pIdx.Match[i] >= 0 {
			continue
		}
		switch tok.Text(prefix) {
		case "[":
			return 0, false
		case "(":
			if i > 0 && isExpressionFromCaller(prefix, nt[i-1]) {
				return 0, false
			}

			return i + 1, true
		default:
		}
	}

	return 0, true
}

func isExpressionFromCaller(prefix string, tok syntax.Token) bool {
	if tok.Kind != syntax.TokenIdent {
		return false
	}

	switch strings.ToUpper(tok.Text(prefix)) {
	case "EXTRACT", "SUBSTRING", "SUBSTR", "TRIM":
		return true
	default:
		return false
	}
}

func stripTrailingPostTableClauseLead(prefix string, nt []syntax.Token, scopeStart, cur int) (int, bool) {
	if cur < scopeStart || nt[cur].Kind != syntax.TokenIdent {
		return cur, false
	}

	switch strings.ToUpper(nt[cur].Text(prefix)) {
	case "OUTER":
		if cur-1 >= scopeStart && nt[cur-1].Kind == syntax.TokenIdent {
			switch strings.ToUpper(nt[cur-1].Text(prefix)) {
			case "LEFT", "RIGHT", "FULL":
				return cur - 2, true
			default:
			}
		}

		return cur, false
	case "ORDER", "GROUP", "LEFT", "RIGHT", "INNER", "FULL", "CROSS", "UNION":
		return cur - 1, true
	default:
		return cur, false
	}
}

func isPostTableStopKeyword(upper string) bool {
	switch upper {
	case "SELECT", "WHERE", "HAVING", "QUALIFY", "WINDOW", "LIMIT",
		"SET", "VALUES", "ON", "USING", "WHEN", "THEN", "ELSE", "CASE",
		"OF", "TABLESAMPLE", "PIVOT", "UNPIVOT", "BY",
		"UNION", "INTERSECT", "EXCEPT", "RETURNING":
		return true
	default:
		return false
	}
}

func stepBackOverBalanced(prefix string, nt []syntax.Token, pIdx *tokscan.ParenScopeIndex, scopeStart, i int) (next int, stepped, broken bool) {
	if nt[i].Kind != syntax.TokenPunct {
		return i, false, false
	}

	switch nt[i].Text(prefix) {
	case ")", "]":
		open := pIdx.Match[i]
		if open < scopeStart {
			return -1, true, true
		}

		return open, true, false
	case ";":
		return -1, true, true
	default:
		return i, false, false
	}
}

func findEnclosingTableIntroKeyword(
	prefix string,
	nt []syntax.Token,
	pIdx *tokscan.ParenScopeIndex,
	scopeStart int,
	cur int,
) (int, string) {
	for i := cur; i >= scopeStart; i-- {
		next, stepped, broken := stepBackOverBalanced(prefix, nt, pIdx, scopeStart, i)
		if broken {
			return -1, ""
		}
		if stepped {
			i = next

			continue
		}

		if nt[i].Kind == syntax.TokenOperator && nt[i].Text(prefix) == "|>" {
			return -1, ""
		}

		if nt[i].Kind != syntax.TokenIdent {
			continue
		}

		w := strings.ToUpper(nt[i].Text(prefix))
		switch {
		case w == "FROM" || w == "JOIN" || w == "INTO" || w == "UPDATE":
			return i, w
		case isPostTableStopKeyword(w):
			return -1, ""
		}
	}

	return -1, ""
}

func isCompletedTableItemEnd(prefix string, tok syntax.Token) bool {
	switch tok.Kind {
	case syntax.TokenIdent:
		return true
	case syntax.TokenBacktickIdent:
		return !tok.Unclosed
	case syntax.TokenPunct:
		return tok.Text(prefix) == ")"
	default:
		return false
	}
}

func lastCommaItemStart(
	prefix string,
	nt []syntax.Token,
	pIdx *tokscan.ParenScopeIndex,
	startIdx int,
	endIdx int,
) int {
	for i := endIdx; i >= startIdx; i-- {
		next, stepped, broken := stepBackOverBalanced(prefix, nt, pIdx, startIdx, i)
		if broken {
			return startIdx
		}
		if stepped {
			i = next

			continue
		}

		if nt[i].Kind == syntax.TokenPunct && nt[i].Text(prefix) == "," {
			return i + 1
		}
	}

	return startIdx
}

func tailHasTableAlias(
	prefix string,
	nt []syntax.Token,
	pIdx *tokscan.ParenScopeIndex,
	startIdx int,
	endIdx int,
) bool {
	itemStart := lastCommaItemStart(prefix, nt, pIdx, startIdx, endIdx)
	if endIdx <= itemStart {
		return false
	}

	last := nt[endIdx]
	if last.Kind != syntax.TokenIdent && last.Kind != syntax.TokenBacktickIdent {
		return false
	}

	prev := nt[endIdx-1]
	if last.Kind == syntax.TokenIdent && strings.EqualFold(last.Text(prefix), "OFFSET") &&
		prev.Kind == syntax.TokenIdent && strings.EqualFold(prev.Text(prefix), "WITH") {
		return false
	}

	if prev.Kind == syntax.TokenPunct {
		return prev.Text(prefix) == ")"
	}

	if prev.Kind == syntax.TokenOperator || isDotTerminatedNumber(prefix, prev) {
		return false
	}

	return prev.Kind == syntax.TokenIdent || prev.Kind == syntax.TokenBacktickIdent || prev.Kind == syntax.TokenNumber
}

func postTableContextForInto(
	prefix string,
	nt []syntax.Token,
	scopeStart int,
	intoIdx int,
	hasAlias bool,
) (postTableContext, bool) {
	if intoIdx-1 < scopeStart || nt[intoIdx-1].Kind != syntax.TokenIdent {
		return postTableContext{}, false
	}

	switch strings.ToUpper(nt[intoIdx-1].Text(prefix)) {
	case "INSERT":
		return postTableContext{kind: postTableInsert, hasAlias: true}, true
	case "MERGE":
		return postTableContext{kind: postTableMerge, hasAlias: hasAlias}, true
	default:
		return postTableContext{}, false
	}
}

func hasTopLevelSelectBefore(
	prefix string,
	nt []syntax.Token,
	pIdx *tokscan.ParenScopeIndex,
	scopeStart int,
	introIdx int,
) bool {
	for i := introIdx - 1; i >= scopeStart; i-- {
		next, stepped, broken := stepBackOverBalanced(prefix, nt, pIdx, scopeStart, i)
		if broken {
			return false
		}
		if stepped {
			i = next

			continue
		}

		if nt[i].Kind == syntax.TokenOperator && nt[i].Text(prefix) == "|>" {
			return false
		}

		if nt[i].Kind == syntax.TokenIdent && strings.EqualFold(nt[i].Text(prefix), "SELECT") {
			return true
		}
	}

	return false
}

func isCrossJoinAt(prefix string, nt []syntax.Token, scopeStart, joinIdx int) bool {
	return joinIdx-1 >= scopeStart &&
		nt[joinIdx-1].Kind == syntax.TokenIdent &&
		strings.EqualFold(nt[joinIdx-1].Text(prefix), "CROSS")
}
