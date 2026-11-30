package rules

import (
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// m3BQCorrectnessRuleBindings returns the BQC005-BQC015, BQM003-BQM005, BQG002, BQG004, and BQL003 rules.
func m3BQCorrectnessRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			// Only BEGIN [TRANSACTION] opens the transaction it checks.
			Code:          "BQC005",
			RequiredKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstBeginStatement},
			CheckScript:   checkBQC005,
		},
		{
			Code:           "BQC006",
			RequiredTokens: syntax.MaskHasDivide,
			CheckStmt:      checkBQC006,
		},
		{
			Code:           "BQC007",
			RequiredTokens: syntax.MaskHasOver,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstAnalyticFunctionCall},
			CheckASTNode:   checkBQC007Node,
		},
		{
			Code:      "BQC008",
			CheckStmt: checkBQC008,
		},
		{
			Code:      "BQC015",
			CheckStmt: checkBQC015,
		},
		{
			Code:           "BQC009",
			RequiredTokens: syntax.MaskHasWith | syntax.MaskHasSetOp | syntax.MaskHasDistinct,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstWithClause},
			CheckASTNode:   checkBQC009Node,
		},
		{
			Code:         "BQC011",
			ASTKinds:     []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstFunctionCall, googlesql.ASTNodeKindAstExtractExpression},
			CheckASTNode: checkBQC011Node,
		},
		{
			Code:      "BQC012",
			CheckStmt: checkBQC012,
		},
		{
			Code:           "BQC013",
			RequiredTokens: syntax.MaskHasDML,
			RequiredKinds:  []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstInsertStatement},
			CheckStmt:      checkBQC013,
		},
		{
			Code:           "BQC014",
			RequiredTokens: syntax.MaskHasDDL,
			CheckStmt:      checkBQC014,
		},
		{
			Code:           "BQM003",
			RequiredTokens: syntax.MaskHasWith,
			CheckStmt:      checkBQM003,
		},
		{
			// Both findings point into a CREATE MODEL statement.
			Code:          "BQM004",
			RequiredKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstCreateModelStatement},
			CheckScript:   checkBQM004,
		},
		{
			Code:           "BQM005",
			RequiredTokens: syntax.MaskHasDDL,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstCreateMaterializedViewStatement},
			CheckASTNode:   checkBQM005Node,
		},
		{
			Code:         "BQG002",
			ASTKinds:     []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstBoundedQuantifier, googlesql.ASTNodeKindAstFixedQuantifier},
			CheckASTNode: checkBQG002Node,
		},
		{
			Code:         "BQG004",
			ASTKinds:     []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstGqlLetVariableDefinition},
			CheckASTNode: checkBQG004LetNode,
			CheckScript:  checkBQG004Script,
		},
		bql003RuleBinding(),
	}
}

// --- Shared M3 correctness helpers (prefixed m3c to avoid package-level collisions) ---

// m3cCallName returns the upper-cased dotted callee name of an ASTFunctionCall.
func m3cCallName(a *sqlir.FlatAST, fnID uint32) string {
	if a.Kind(fnID) != googlesql.ASTNodeKindAstFunctionCall {
		return ""
	}

	name, _ := functionCallNameAndArgs(a, fnID)

	return name
}

// m3cCallArgs returns the argument expression nodes of an ASTFunctionCall,
// excluding call modifiers such as ORDER BY, LIMIT, or IGNORE NULLS clauses.
func m3cCallArgs(a *sqlir.FlatAST, fnID uint32) []uint32 {
	_, raw := functionCallNameAndArgs(a, fnID)
	out := raw[:0:0]
	for _, c := range raw {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstOrderBy,
			googlesql.ASTNodeKindAstLimitOffset,
			googlesql.ASTNodeKindAstHavingModifier,
			googlesql.ASTNodeKindAstClampedBetweenModifier,
			googlesql.ASTNodeKindAstWithReportModifier,
			googlesql.ASTNodeKindAstGroupBy:
			continue
		default:
			out = append(out, c)
		}
	}

	return out
}

// m3cIsChained reports whether fnID is a dot-chained call such as x.FN(a),
// whose receiver appears as the first argument.
func m3cIsChained(a *sqlir.FlatAST, fnID uint32) bool {
	return a.Nodes[fnID].Flags&sqlir.FlagChainedCall != 0
}

// m3cParenSpan widens the span of node id to include the wrapping parentheses
// recorded only through FlagParenthesized (node spans exclude them).
func m3cParenSpan(a *sqlir.FlatAST, id uint32) syntax.ByteSpan {
	sp := nodeSpan(a, id)
	if a.Nodes[id].Flags&sqlir.FlagParenthesized == 0 {
		return sp
	}

	l := sp.Start - 1
	for l >= 0 && isM3CSpace(a.SQL[l]) {
		l--
	}

	r := sp.End
	for r < len(a.SQL) && isM3CSpace(a.SQL[r]) {
		r++
	}

	if l < 0 || r >= len(a.SQL) || a.SQL[l] != '(' || a.SQL[r] != ')' {
		return sp
	}

	return syntax.ByteSpan{Start: l, End: r + 1}
}

func isM3CSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// m3cFindSQLToken returns the first non-trivia SQL token whose text equals want
// within [start, end) of the statement SQL.
func m3cFindSQLToken(a *sqlir.FlatAST, start, end int, want string) (syntax.Token, bool) {
	for _, tok := range a.Tokens {
		if tok.End <= start {
			continue
		}

		if tok.Start >= end {
			break
		}

		if tok.Mode != syntax.ModeSQL || tok.IsTrivia() {
			continue
		}

		if strings.EqualFold(tok.Text(a.SQL), want) {
			return tok, true
		}
	}

	return syntax.Token{}, false
}

// m3cIsNumericLiteral reports whether id is a numeric literal, optionally
// wrapped in unary +/- or redundant parentheses.
func m3cIsNumericLiteral(a *sqlir.FlatAST, id uint32) bool {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBignumericLiteral:
		return true
	case googlesql.ASTNodeKindAstUnaryExpression:
		op := a.Payload(id)
		if op != "-" && op != "+" {
			return false
		}

		return m3cIsNumericLiteral(a, a.Nodes[id].FirstChild)
	default:
		return false
	}
}

// m3cLiteralIsZero reports whether a numeric literal node evaluates to zero.
func m3cLiteralIsZero(a *sqlir.FlatAST, id uint32) bool {
	for a.Kind(id) == googlesql.ASTNodeKindAstUnaryExpression {
		id = a.Nodes[id].FirstChild
	}

	txt := strings.ToLower(strings.TrimSpace(a.Text(id)))
	if a.Kind(id) == googlesql.ASTNodeKindAstNumericLiteral || a.Kind(id) == googlesql.ASTNodeKindAstBignumericLiteral {
		if q := strings.IndexAny(txt, "'\""); q >= 0 {
			txt = strings.Trim(txt[q:], "'\"")
		}
	}

	if strings.HasPrefix(txt, "0x") {
		return strings.Trim(txt[2:], "0") == ""
	}

	mant := txt
	if e := strings.IndexByte(mant, 'e'); e >= 0 {
		mant = mant[:e]
	}

	mant = strings.TrimLeft(mant, "+-")
	for _, r := range mant {
		if r != '0' && r != '.' {
			return false
		}
	}

	return mant != ""
}

// m3cCastTarget returns the upper-cased simple target type of a CAST/SAFE_CAST.
func m3cCastTarget(a *sqlir.FlatAST, castID uint32) (uint32, string) {
	if a.Kind(castID) != googlesql.ASTNodeKindAstCastExpression {
		return sqlir.InvalidNode, ""
	}

	inner, typ, ok := castInnerAndType(a, castID)
	if !ok {
		return inner, ""
	}

	return inner, typ
}

// m3cReservedKeywords lists GoogleSQL reserved keywords that must be
// backtick-quoted when used as identifiers.
var m3cReservedKeywords = map[string]struct{}{
	"ALL": {}, "AND": {}, "ANY": {}, "ARRAY": {}, "AS": {}, "ASC": {}, "ASSERT_ROWS_MODIFIED": {}, "AT": {},
	"BETWEEN": {}, "BY": {}, "CASE": {}, "CAST": {}, "COLLATE": {}, "CONTAINS": {}, "CREATE": {}, "CROSS": {},
	"CUBE": {}, "CURRENT": {}, "DEFAULT": {}, "DEFINE": {}, "DESC": {}, "DISTINCT": {}, "ELSE": {}, "END": {},
	"ENUM": {}, "ESCAPE": {}, "EXCEPT": {}, "EXCLUDE": {}, "EXISTS": {}, "EXTRACT": {}, "FALSE": {}, "FETCH": {},
	"FOLLOWING": {}, "FOR": {}, "FROM": {}, "FULL": {}, "GROUP": {}, "GROUPING": {}, "GROUPS": {}, "HASH": {},
	"HAVING": {}, "IF": {}, "IGNORE": {}, "IN": {}, "INNER": {}, "INTERSECT": {}, "INTERVAL": {}, "INTO": {},
	"IS": {}, "JOIN": {}, "LATERAL": {}, "LEFT": {}, "LIKE": {}, "LIMIT": {}, "LOOKUP": {}, "MERGE": {},
	"NATURAL": {}, "NEW": {}, "NO": {}, "NOT": {}, "NULL": {}, "NULLS": {}, "OF": {}, "ON": {}, "OR": {},
	"ORDER": {}, "OUTER": {}, "OVER": {}, "PARTITION": {}, "PRECEDING": {}, "PROTO": {}, "QUALIFY": {},
	"RANGE": {}, "RECURSIVE": {}, "RESPECT": {}, "RIGHT": {}, "ROLLUP": {}, "ROWS": {}, "SELECT": {}, "SET": {},
	"SOME": {}, "STRUCT": {}, "TABLESAMPLE": {}, "THEN": {}, "TO": {}, "TREAT": {}, "TRUE": {}, "UNBOUNDED": {},
	"UNION": {}, "UNNEST": {}, "USING": {}, "WHEN": {}, "WHERE": {}, "WINDOW": {}, "WITH": {}, "WITHIN": {},
}

// m3cQuoteIdent renders name as a GoogleSQL identifier, backtick-quoting it
// when it is not a simple identifier or collides with a reserved keyword.
func m3cQuoteIdent(name string) string {
	if isSimpleIdent(name) {
		if _, reserved := m3cReservedKeywords[strings.ToUpper(name)]; !reserved {
			return name
		}
	}

	return "`" + strings.ReplaceAll(strings.ReplaceAll(name, `\`, `\\`), "`", "\\`") + "`"
}

// m3cResolvedFuncAt returns the resolved function call whose span starts at
// start (and, when end >= 0, ends at end), searching every resolved arena.
func m3cResolvedFuncAt(resolved []*sqlir.FlatResolved, start, end int) (*sqlir.FlatResolved, sqlir.FunctionCallInfo, bool) {
	for _, fr := range resolved {
		if fr == nil {
			continue
		}

		for _, fc := range fr.FunctionCalls {
			if uint64(fc.ExprID) >= uint64(len(fr.Exprs)) {
				continue
			}

			e := fr.Exprs[fc.ExprID]
			if int(e.Start) != start || (end >= 0 && int(e.End) != end) {
				continue
			}

			return fr, fc, true
		}
	}

	return nil, sqlir.FunctionCallInfo{}, false
}

// m3cResolvedTypeAtSpan returns the base type of the first resolved expression
// spanning exactly [start, end).
func m3cResolvedTypeAtSpan(resolved []*sqlir.FlatResolved, start, end int) (string, bool) {
	for _, fr := range resolved {
		if fr == nil {
			continue
		}

		for i, e := range fr.Exprs {
			if int(e.Start) == start && int(e.End) == end && e.Start < e.End {
				if bt := fr.ExprBaseType(uint32(i)); bt != "" {
					return bt, true
				}
			}
		}
	}

	return "", false
}
