package rules

import (
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// m3IdiomsRuleBindings returns the BQI001-BQI011 modern GoogleSQL idiom rules.
func m3IdiomsRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code:           "BQI001",
			RequiredTokens: syntax.MaskHasOver,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstSelect},
			RequiredKinds: []googlesql.ASTNodeKind{
				googlesql.ASTNodeKindAstAnalyticFunctionCall,
				googlesql.ASTNodeKindAstTableSubquery,
				googlesql.ASTNodeKindAstWhereClause,
			},
			CheckASTNode: checkBQI001Node,
		},
		{
			Code:         "BQI002",
			ASTKinds:     []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstFunctionCall},
			CheckASTNode: checkBQI002Node,
		},
		{
			Code:         "BQI003",
			ASTKinds:     []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstBinaryExpression},
			CheckASTNode: checkBQI003Node,
		},
		{
			Code:           "BQI004",
			RequiredTokens: syntax.MaskHasGroup,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstSelect},
			RequiredKinds:  []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstGroupBy},
			CheckASTNode:   checkBQI004Node,
		},
		{
			Code:         "BQI005",
			ASTKinds:     []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstFunctionCall},
			CheckASTNode: checkBQI005Node,
		},
		{
			Code: "BQI006",
			ASTKinds: []googlesql.ASTNodeKind{
				googlesql.ASTNodeKindAstSelectColumn,
				googlesql.ASTNodeKindAstWhereClause,
				googlesql.ASTNodeKindAstHaving,
				googlesql.ASTNodeKindAstQualify,
			},
			CheckASTNode: checkBQI006Node,
		},
		{
			Code:           "BQI007",
			RequiredTokens: syntax.MaskHasOver,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstSelect},
			RequiredKinds:  []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstWindowSpecification},
			CheckASTNode:   checkBQI007Node,
		},
		{
			Code:           "BQI008",
			RequiredTokens: syntax.MaskHasCase,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstCaseNoValueExpression},
			CheckASTNode:   checkBQI008Node,
		},
		{
			Code:           "BQI009",
			RequiredTokens: syntax.MaskHasPipe | syntax.MaskHasStar,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstPipeSelect},
			CheckASTNode:   checkBQI009Node,
		},
		{
			Code:           "BQI010",
			RequiredTokens: syntax.MaskHasCast,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstCastExpression},
			CheckASTNode:   checkBQI010Node,
		},
		{
			Code:         "BQI011",
			CheckLexical: checkBQI011,
		},
	}
}

// --- Shared BQI helpers ---

// exprSpan returns the byte span of expression id including any redundant
// parentheses wrapping it, so edits never split a "(" from its ")".
func exprSpan(a *sqlir.FlatAST, id uint32) (int, int) {
	n := a.Nodes[id]

	return expandParenSpan(a, id, int(n.Start), int(n.End))
}

// plainCall reports whether fnID is a non-chained, non-DISTINCT function call
// whose argument list holds only positional/named expressions: no aggregate
// modifiers (ORDER BY, LIMIT, HAVING MAX, IGNORE NULLS, ...) and no comments
// or stray tokens between the last argument and the closing parenthesis.
func plainCall(a *sqlir.FlatAST, fnID uint32) (string, []uint32, bool) {
	n := a.Nodes[fnID]
	if a.Kind(fnID) != googlesql.ASTNodeKindAstFunctionCall ||
		n.Flags&(sqlir.FlagDistinct|sqlir.FlagChainedCall) != 0 {
		return "", nil, false
	}

	callee := n.FirstChild
	if callee == sqlir.InvalidNode || a.Kind(callee) != googlesql.ASTNodeKindAstPathExpression {
		return "", nil, false
	}

	name, args := functionCallNameAndArgs(a, fnID)
	for _, arg := range args {
		if isCountCallModifier(a.Kind(arg)) {
			return "", nil, false
		}
	}

	tailStart := int(a.Nodes[callee].End)
	if len(args) > 0 {
		_, tailStart = exprSpan(a, args[len(args)-1])
	}

	if !onlyTokensBetween(a, tailStart, int(n.End), ")") {
		return "", nil, false
	}

	return name, args, true
}

// onlyTokensBetween reports whether the non-trivia tokens in [start, end) are
// exactly want (compared by text) and no comment occurs in the range.
func onlyTokensBetween(a *sqlir.FlatAST, start, end int, want ...string) bool {
	if start > end {
		return false
	}

	if hasCommentInSpan(a.Tokens, start, end) {
		return false
	}

	got := make([]string, 0, len(want))
	_, idx, ok := syntax.TokenAt(a.Tokens, start)
	if !ok {
		return len(want) == 0
	}

	for i := idx; i < len(a.Tokens); i++ {
		tok := a.Tokens[i]
		if tok.Start >= end {
			break
		}

		if tok.End <= start || tok.IsTrivia() {
			continue
		}

		if tok.Start < start || tok.End > end {
			return false
		}

		got = append(got, tok.Text(a.SQL))
		if len(got) > len(want) {
			return false
		}
	}

	if len(got) != len(want) {
		return false
	}

	for i := range want {
		if !strings.EqualFold(got[i], want[i]) {
			return false
		}
	}

	return true
}

// intLiteralIs reports whether id is an integer literal spelled exactly v.
func intLiteralIs(a *sqlir.FlatAST, id uint32, v string) bool {
	return id != sqlir.InvalidNode && a.Kind(id) == googlesql.ASTNodeKindAstIntLiteral &&
		strings.TrimSpace(a.Text(id)) == v
}

// childList returns the direct children of id.
func childList(a *sqlir.FlatAST, id uint32) []uint32 {
	var out []uint32
	for c := a.Nodes[id].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		out = append(out, c)
	}

	return out
}

// indicatorForm describes a single-branch conditional "CASE WHEN cond THEN v
// [ELSE e] END" or "IF(cond, v, e)" expression.
type indicatorForm struct {
	cond    uint32
	then    uint32
	els     uint32 // InvalidNode when ELSE is absent.
	isIfFun bool
}

// matchIndicator decomposes a searched CASE with exactly one WHEN branch, or
// a plain three-argument IF() call, into its condition and branch values.
func matchIndicator(a *sqlir.FlatAST, id uint32) (indicatorForm, bool) {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstCaseNoValueExpression:
		kids := childList(a, id)
		switch len(kids) {
		case 2:
			return indicatorForm{cond: kids[0], then: kids[1], els: sqlir.InvalidNode}, true
		case 3:
			return indicatorForm{cond: kids[0], then: kids[1], els: kids[2]}, true
		default:
			return indicatorForm{}, false
		}
	case googlesql.ASTNodeKindAstFunctionCall:
		name, args, ok := plainCall(a, id)
		if !ok || name != "IF" || len(args) != 3 {
			return indicatorForm{}, false
		}

		return indicatorForm{cond: args[0], then: args[1], els: args[2], isIfFun: true}, true
	default:
		return indicatorForm{}, false
	}
}

// isNullLiteralNode reports whether id is the NULL literal.
func isNullLiteralNode(a *sqlir.FlatAST, id uint32) bool {
	return id != sqlir.InvalidNode && a.Kind(id) == googlesql.ASTNodeKindAstNullLiteral
}

// isConstantLiteralKind reports whether k is a non-NULL scalar literal.
func isConstantLiteralKind(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBignumericLiteral,
		googlesql.ASTNodeKindAstStringLiteral,
		googlesql.ASTNodeKindAstBytesLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstDateOrTimeLiteral,
		googlesql.ASTNodeKindAstJsonLiteral:
		return true
	default:
		return false
	}
}

// owningSelect returns the SELECT whose aggregation evaluates expression id:
// the nearest enclosing Select, or, for query-level clauses such as ORDER BY,
// the Select of the nearest enclosing Query. It returns InvalidNode when the
// owner is ambiguous (set operations) or absent.
func owningSelect(a *sqlir.FlatAST, id uint32) uint32 {
	for cur := a.Nodes[id].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstSelect:
			return cur
		case googlesql.ASTNodeKindAstQuery:
			if a.ChildByKind(cur, googlesql.ASTNodeKindAstSetOperation) != sqlir.InvalidNode {
				return sqlir.InvalidNode
			}

			return a.ChildByKind(cur, googlesql.ASTNodeKindAstSelect)
		default:
		}
	}

	return sqlir.InvalidNode
}

// selectHasNonEmptyGrouping reports whether selID carries a GROUP BY whose
// every grouping item is a plain non-empty key, guaranteeing that every output
// group aggregates at least one input row. GROUP BY (), GROUP BY ALL, ROLLUP,
// CUBE, and GROUPING SETS may produce a grand-total row over empty input.
func selectHasNonEmptyGrouping(a *sqlir.FlatAST, selID uint32) bool {
	gb := a.ChildByKind(selID, googlesql.ASTNodeKindAstGroupBy)
	if gb == sqlir.InvalidNode {
		return false
	}

	items := 0
	for c := a.Nodes[gb].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstGroupingItem {
			continue
		}

		key := a.Nodes[c].FirstChild
		if key == sqlir.InvalidNode {
			return false
		}

		switch a.Kind(key) {
		case googlesql.ASTNodeKindAstRollup,
			googlesql.ASTNodeKindAstCube,
			googlesql.ASTNodeKindAstGroupingSetList:
			return false
		default:
		}

		items++
	}

	return items > 0
}

// isExpressionBoundary reports whether k starts a new query scope.
func isExpressionBoundary(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstQuery,
		googlesql.ASTNodeKindAstTableSubquery:
		return true
	default:
		return false
	}
}
