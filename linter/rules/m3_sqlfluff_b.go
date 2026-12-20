package rules

import (
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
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

// volatileFunctions lists the built-ins that may return a different value
// each time they run, so a rewrite may not move, merge or repeat a call to
// them. CURRENT_DATE, CURRENT_TIMESTAMP and the other CURRENT_* functions and
// SESSION_USER are not listed: BigQuery gives them one value per statement.
var volatileFunctions = map[string]struct{}{
	"RAND":          {},
	"GENERATE_UUID": {},
	// ANY_VALUE picks an arbitrary row.
	"ANY_VALUE": {},
	// Sketches whose result depends on the order of the input rows.
	"APPROX_QUANTILES": {},
	"APPROX_TOP_COUNT": {},
	"APPROX_TOP_SUM":   {},
	// Keysets and ciphertexts carry random keys, key IDs or nonces.
	"AEAD.ENCRYPT":                {},
	"KEYS.ADD_KEY_FROM_RAW_BYTES": {},
	"KEYS.NEW_KEYSET":             {},
	"KEYS.NEW_WRAPPED_KEYSET":     {},
	"KEYS.REWRAP_KEYSET":          {},
	"KEYS.ROTATE_KEYSET":          {},
	"KEYS.ROTATE_WRAPPED_KEYSET":  {},
	// Calls to external services.
	"EXTERNAL_OBJECT_TRANSFORM": {},
	"EXTERNAL_QUERY":            {},
}

// volatileFunctionPrefixes lists namespaces whose every function is
// volatile: model inference (AI., ML.) and Cloud Storage object access
// (OBJ.), whose signed URLs and metadata change between calls.
var volatileFunctionPrefixes = [...]string{"AI.", "ML.", "OBJ."}

// TempFunctionKey is the key under which the script temp-table set records a
// temporary function named upperName. The NUL byte keeps it apart from every
// table path.
func TempFunctionKey(upperName string) string {
	return "\x00fn:" + upperName
}

// isVolatileFunctionName reports whether a call to upperName, an upper-case
// name with or without a SAFE. prefix, may return a different value each
// time it runs.
func isVolatileFunctionName(upperName string) bool {
	name := strings.TrimPrefix(upperName, "SAFE.")
	if _, ok := volatileFunctions[name]; ok {
		return true
	}

	for _, prefix := range volatileFunctionPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}

	return false
}

// m3bSubtreeIsVolatile reports whether evaluating id twice may yield different
// results or side effects (non-deterministic calls, opaque routines, or
// subqueries).
func m3bSubtreeIsVolatile(a *sqlir.FlatAST, scriptTemps map[string]struct{}, id uint32) bool {
	end := a.Nodes[id].SubtreeEnd
	for i := id; i < end; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstExpressionSubquery:
			return true
		case googlesql.ASTNodeKindAstFunctionCall:
			if m3bFunctionIsVolatile(a, scriptTemps, i) {
				return true
			}
		default:
		}
	}

	return false
}

// m3bFunctionIsVolatile reports whether a call may give different results when
// evaluated twice. Only recognized built-ins outside the volatile list count
// as stable: a name the built-in catalog does not know can be a temporary or
// persistent UDF, a quoted or non-ASCII spelling can name one too, and so can
// a built-in name that a temporary function of the script (scriptTemps)
// shadows.
func m3bFunctionIsVolatile(a *sqlir.FlatAST, scriptTemps map[string]struct{}, callID uint32) bool {
	fnPath := a.Nodes[callID].FirstChild
	if fnPath == sqlir.InvalidNode || a.Kind(fnPath) != googlesql.ASTNodeKindAstPathExpression {
		return true
	}

	// Check the spelling before unquoting or case folding (`ABS`, ABſ).
	raw := a.Text(fnPath)
	if raw == "" || !isASCIIIdent(raw) || strings.ContainsRune(raw, '`') {
		return true
	}

	parts := a.PathParts(fnPath)
	if len(parts) > 1 && strings.EqualFold(parts[0], "SAFE") {
		parts = parts[1:]
	}

	name := strings.ToUpper(strings.Join(parts, "."))
	if isVolatileFunctionName(name) {
		return true
	}

	if _, ok := scriptTemps[TempFunctionKey(name)]; ok {
		return true
	}

	if _, ok := orderedAggregates[name]; ok && a.ChildByKind(callID, googlesql.ASTNodeKindAstOrderBy) == sqlir.InvalidNode {
		return true
	}

	return !formatter.IsBuiltinFunction(name)
}

// orderedAggregates lists the aggregates whose result follows the order of
// the input rows, which is arbitrary unless the call has an ORDER BY.
var orderedAggregates = map[string]struct{}{
	"ARRAY_AGG":        {},
	"ARRAY_CONCAT_AGG": {},
	"STRING_AGG":       {},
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

// m3bIsChainedReceiver reports whether node id is the receiver (first argument)
// of a dot-chained ASTFunctionCall (e.g. `<expr>.TRIM()`).
func m3bIsChainedReceiver(a *sqlir.FlatAST, id uint32) bool {
	parent := a.Nodes[id].Parent
	if parent == sqlir.InvalidNode || a.Kind(parent) != googlesql.ASTNodeKindAstFunctionCall {
		return false
	}

	return a.Nodes[parent].Flags&sqlir.FlagChainedCall != 0 && firstCallArg(a, parent) == id
}

// m3bWrapIfNeeded parenthesizes text when replacing node id with a
// non-primary expression could rebind surrounding operators, or when replacing
// a dot-chained call receiver with an unparenthesized path or literal.
func m3bWrapIfNeeded(a *sqlir.FlatAST, id uint32, text string, primary bool) string {
	if m3bIsChainedReceiver(a, id) {
		if !primary || len(text) == 0 || text[len(text)-1] != ')' {
			return "(" + text + ")"
		}

		return text
	}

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

// m3bIsIdentByte reports whether b may continue an identifier or literal token,
// used to guard against token gluing when deleting delimiters (invariant I3).
func m3bIsIdentByte(b byte) bool {
	return b == '_' || b == '`' || b == '\'' || b == '"' ||
		(b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}
