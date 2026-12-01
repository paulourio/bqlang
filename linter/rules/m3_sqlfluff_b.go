package rules

import (
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// m3SQLFluffBRuleBindings returns the RF01-RF07 and ST02-ST11 SQLFluff-parity rules.
func m3SQLFluffBRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code:              "RF01",
			CheckStmt:         checkRF01,
			RunOnAnalyzeError: true,
		},
		{
			Code:           "RF03",
			RequiredTokens: 0,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstSelect},
			CheckASTNode:   checkRF03Node,
		},
		{
			Code:           "RF04",
			RequiredTokens: 0,
			CheckStmt:      checkRF04,
		},
		{
			Code:           "RF06",
			RequiredTokens: syntax.MaskHasBacktick,
			CheckStmt:      checkRF06,
		},
		{
			Code:           "RF07",
			RequiredTokens: syntax.MaskHasOver,
			CheckStmt:      checkRF07,
		},
		{
			Code:           "ST02",
			RequiredTokens: syntax.MaskHasCase,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstCaseNoValueExpression},
			CheckASTNode:   checkST02Node,
		},
		{
			Code:           "ST04",
			RequiredTokens: syntax.MaskHasCase,
			ASTKinds: []googlesql.ASTNodeKind{
				googlesql.ASTNodeKindAstCaseNoValueExpression,
				googlesql.ASTNodeKindAstCaseValueExpression,
			},
			CheckASTNode: checkST04Node,
		},
		{
			Code:           "ST05",
			RequiredTokens: 0,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstTableSubquery},
			CheckASTNode:   checkST05Node,
		},
		{
			// A misplaced column needs two columns in one SELECT list.
			Code:           "ST06",
			RequiredTokens: syntax.MaskHasComma,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstSelectList},
			CheckASTNode:   checkST06Node,
		},
		{
			Code:           "ST07",
			RequiredTokens: syntax.MaskHasUsing,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstUsingClause},
			CheckASTNode:   checkST07Node,
		},
		{
			Code:           "ST08",
			RequiredTokens: syntax.MaskHasDistinct,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstSelect},
			CheckASTNode:   checkST08Node,
		},
		{
			Code:           "ST09",
			RequiredTokens: syntax.MaskHasJoin,
			CheckStmt:      checkST09,
		},
		{
			Code:           "ST10",
			RequiredTokens: 0,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstBinaryExpression},
			CheckASTNode:   checkST10Node,
		},
		{
			Code:           "ST11",
			RequiredTokens: syntax.MaskHasJoin,
			CheckStmt:      checkST11,
		},
	}
}

// --- Shared helpers for the M3 SQLFluff parity pack B ---

// m3bExprChild returns the first child of a SELECT column that is not its
// alias or grouping-order decoration.
func m3bExprChild(a *sqlir.FlatAST, colID uint32) uint32 {
	for c := a.Nodes[colID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstAlias, googlesql.ASTNodeKindAstGroupingItemOrder:
			continue
		default:
			return c
		}
	}

	return sqlir.InvalidNode
}

// m3bChildren returns the direct children of id in parse order.
func m3bChildren(a *sqlir.FlatAST, id uint32) []uint32 {
	var out []uint32
	for c := a.Nodes[id].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		out = append(out, c)
	}

	return out
}

// m3bOuterSpan returns the byte span of id including any enclosing parentheses
// that belong to the node itself.
func m3bOuterSpan(a *sqlir.FlatAST, id uint32) (int, int) {
	return expandParenSpan(a, id, int(a.Nodes[id].Start), int(a.Nodes[id].End))
}

// m3bOuterText returns the source text of id including its own parentheses.
func m3bOuterText(a *sqlir.FlatAST, sql string, id uint32) string {
	s, e := m3bOuterSpan(a, id)

	return sql[s:e]
}

var m3bVolatileFunctions = map[string]struct{}{
	"RAND":               {},
	"GENERATE_UUID":      {},
	"KEYS.NEW_KEYSET":    {},
	"KEYS.ROTATE_KEYSET": {},
	"AEAD.ENCRYPT":       {},
}

// m3bSubtreeIsVolatile reports whether evaluating id twice may yield different
// results or side effects (non-deterministic calls, opaque routines, or
// subqueries).
func m3bSubtreeIsVolatile(a *sqlir.FlatAST, id uint32) bool {
	end := a.Nodes[id].SubtreeEnd
	for i := id; i < end; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstExpressionSubquery:
			return true
		case googlesql.ASTNodeKindAstFunctionCall:
			if m3bFunctionIsVolatile(a, i) {
				return true
			}
		default:
		}
	}

	return false
}

// m3bFunctionIsVolatile treats known non-deterministic built-ins and every
// qualified routine outside the SAFE./NET./KEYS./AEAD. built-in namespaces
// (persistent UDFs, AI.* and ML.* inference) as volatile.
func m3bFunctionIsVolatile(a *sqlir.FlatAST, callID uint32) bool {
	fnPath := a.Nodes[callID].FirstChild
	if fnPath == sqlir.InvalidNode || a.Kind(fnPath) != googlesql.ASTNodeKindAstPathExpression {
		return true
	}

	parts := a.PathParts(fnPath)
	if len(parts) > 1 && strings.EqualFold(parts[0], "SAFE") {
		parts = parts[1:]
	}

	name := strings.ToUpper(strings.Join(parts, "."))
	if _, ok := m3bVolatileFunctions[name]; ok {
		return true
	}

	if len(parts) <= 1 {
		return false
	}

	switch strings.ToUpper(parts[0]) {
	case "NET", "KEYS", "AEAD", "HLL_COUNT", "KLL_QUANTILES", "S2", "ST":
		return false
	default:
		return true
	}
}

// m3bIsPrimaryExpr reports whether id renders as a self-delimited operand that
// never needs extra parentheses when substituted into an operator context.
func m3bIsPrimaryExpr(a *sqlir.FlatAST, id uint32) bool {
	if a.Nodes[id].Flags&sqlir.FlagParenthesized != 0 {
		return true
	}

	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstPathExpression,
		googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstStringLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBytesLiteral,
		googlesql.ASTNodeKindAstNullLiteral,
		googlesql.ASTNodeKindAstFunctionCall,
		googlesql.ASTNodeKindAstAnalyticFunctionCall,
		googlesql.ASTNodeKindAstCastExpression,
		googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstArrayConstructor,
		googlesql.ASTNodeKindAstStructConstructorWithParens,
		googlesql.ASTNodeKindAstStructConstructorWithKeyword,
		googlesql.ASTNodeKindAstDotIdentifier,
		googlesql.ASTNodeKindAstArrayElement,
		googlesql.ASTNodeKindAstCaseNoValueExpression,
		googlesql.ASTNodeKindAstCaseValueExpression,
		googlesql.ASTNodeKindAstParameterExpr,
		googlesql.ASTNodeKindAstSystemVariableExpr:
		return true
	default:
		return false
	}
}

// m3bIsDelimitedContext reports whether an expression node id sits in a slot
// delimited by keywords or commas, so replacing it with an operator expression
// cannot change how surrounding operators bind.
func m3bIsDelimitedContext(a *sqlir.FlatAST, id uint32) bool {
	parent := a.Nodes[id].Parent
	if parent == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(parent) {
	case googlesql.ASTNodeKindAstSelectColumn,
		googlesql.ASTNodeKindAstWhereClause,
		googlesql.ASTNodeKindAstHaving,
		googlesql.ASTNodeKindAstQualify,
		googlesql.ASTNodeKindAstOnClause,
		googlesql.ASTNodeKindAstOrderingExpression,
		googlesql.ASTNodeKindAstGroupingItem,
		googlesql.ASTNodeKindAstPartitionBy,
		googlesql.ASTNodeKindAstStructConstructorArg,
		googlesql.ASTNodeKindAstArrayConstructor,
		googlesql.ASTNodeKindAstPipeWhere:
		return true
	case googlesql.ASTNodeKindAstFunctionCall:
		return a.Nodes[parent].FirstChild != id && a.Nodes[parent].Flags&sqlir.FlagChainedCall == 0
	default:
		return false
	}
}

// m3bWrapIfNeeded parenthesizes text when replacing node id with a
// non-primary expression could rebind surrounding operators.
func m3bWrapIfNeeded(a *sqlir.FlatAST, id uint32, text string, primary bool) string {
	if primary || m3bIsDelimitedContext(a, id) {
		return text
	}

	return "(" + text + ")"
}

// m3bApplicability downgrades a Safe fix to Unsafe when any edit overlaps a
// comment token (invariant I1).
func m3bApplicability(tokens []syntax.Token, base Applicability, edits []EditSpec) Applicability {
	if base != ApplicabilitySafe {
		return base
	}

	for _, e := range edits {
		if hasCommentInSpan(tokens, e.Start, e.End) {
			return ApplicabilityUnsafe
		}
	}

	return base
}

// m3bFindKeywordToken returns the first SQL identifier token equal to kw
// (case-insensitive) whose start lies in [start, end).
func m3bFindKeywordToken(tokens []syntax.Token, sql, kw string, start, end int) (syntax.Token, bool) {
	_, idx, ok := syntax.TokenAt(tokens, start)
	if !ok {
		idx = 0
	}

	for i := max(idx, 0); i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Start >= end {
			break
		}

		if tok.Start >= start && tok.Mode == syntax.ModeSQL && tok.Kind == syntax.TokenIdent && strings.EqualFold(tok.Text(sql), kw) {
			return tok, true
		}
	}

	return syntax.Token{}, false
}

// m3bIsIdentByte reports whether b may continue an identifier or literal token,
// used to guard against token gluing when deleting delimiters (invariant I3).
func m3bIsIdentByte(b byte) bool {
	return b == '_' || b == '`' || b == '\'' || b == '"' ||
		(b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}
