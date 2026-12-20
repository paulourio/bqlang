package rules

import (
	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// --- ST02: Unnecessary CASE (boolean / null-check CASE -> COALESCE) ---

type st02Rewrite struct {
	text    string
	primary bool
	message string
	app     Applicability
}

func checkST02Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	kids := m3bChildren(a, nodeIdx)
	if len(kids) != 2 && len(kids) != 3 {
		return
	}

	rw, ok := st02BooleanRewrite(ctx, kids)
	if !ok {
		rw, ok = st02NullCheckRewrite(ctx, nodeIdx, kids)
	}

	if !ok {
		return
	}

	start, end := m3bOuterSpan(a, nodeIdx)
	newText := m3bWrapIfNeeded(a, nodeIdx, rw.text, rw.primary)
	if a.Nodes[nodeIdx].Flags&sqlir.FlagParenthesized != 0 {
		newText = "(" + rw.text + ")"
	}

	edit := EditSpec{Start: start, End: end, NewText: newText}
	app := m3bApplicability(a.Tokens, rw.app, []EditSpec{edit})

	ctx.Report(Finding{
		Code:    "ST02",
		Span:    nodeSpan(a, nodeIdx),
		Message: rw.message,
		Fixes: []FixSpec{{
			Description:   "Simplify CASE expression",
			Applicability: app,
			Edits:         []EditSpec{edit},
		}},
	})
}

func st02BoolValue(a *sqlir.FlatAST, id uint32) (value, ok bool) {
	if a.Kind(id) != googlesql.ASTNodeKindAstBooleanLiteral {
		return false, false
	}

	txt := a.Text(id)

	return equalFoldASCII(txt, "TRUE"), equalFoldASCII(txt, "TRUE") || equalFoldASCII(txt, "FALSE")
}

// st02BooleanRewrite handles CASE WHEN c THEN TRUE ELSE FALSE END ->
// COALESCE(c, FALSE) and its negation NOT COALESCE(c, FALSE).
func st02BooleanRewrite(ctx *ASTContext, kids []uint32) (st02Rewrite, bool) {
	if len(kids) != 3 {
		return st02Rewrite{}, false
	}

	a := ctx.FlatAST
	thenVal, ok1 := st02BoolValue(a, kids[1])
	elseVal, ok2 := st02BoolValue(a, kids[2])
	if !ok1 || !ok2 || thenVal == elseVal {
		return st02Rewrite{}, false
	}

	cond := m3bOuterText(a, ctx.StmtSQL, kids[0])
	coalesce := formatter.FormatFunction("COALESCE", ctx.PrintOpts) + "(" + cond + ", " +
		formatter.FormatBool("FALSE", ctx.PrintOpts) + ")"
	if thenVal {
		return st02Rewrite{
			text:    coalesce,
			primary: true,
			message: "unnecessary CASE returning boolean literals; use COALESCE(condition, FALSE)",
			app:     ApplicabilitySafe,
		}, true
	}

	return st02Rewrite{
		text:    formatter.FormatKeyword("NOT", ctx.PrintOpts) + " " + coalesce,
		primary: false,
		message: "unnecessary CASE returning boolean literals; use NOT COALESCE(condition, FALSE)",
		app:     ApplicabilitySafe,
	}, true
}

// st02NullCheckRewrite handles CASE WHEN x IS NULL THEN y ELSE x END and
// CASE WHEN x IS NOT NULL THEN x ELSE y END -> COALESCE(x, y), collapsing to
// x when y is NULL.
func st02NullCheckRewrite(ctx *ASTContext, caseID uint32, kids []uint32) (st02Rewrite, bool) {
	a := ctx.FlatAST
	subject, isNot, ok := st02IsNullSubject(a, kids[0])
	if !ok {
		return st02Rewrite{}, false
	}

	var same, other uint32
	switch {
	case !isNot && len(kids) == 3:
		other, same = kids[1], kids[2]
	case isNot && len(kids) == 3:
		same, other = kids[1], kids[2]
	case isNot && len(kids) == 2:
		same, other = kids[1], sqlir.InvalidNode
	default:
		return st02Rewrite{}, false
	}

	if !sameCaseOperand(ctx, subject, same) {
		return st02Rewrite{}, false
	}

	app := ApplicabilitySafe
	if m3bSubtreeIsVolatile(a, ctx.ScriptTempTables, subject) {
		app = ApplicabilityUnsafe
	}

	subjectText := m3bOuterText(a, ctx.StmtSQL, subject)
	if other == sqlir.InvalidNode || a.Kind(other) == googlesql.ASTNodeKindAstNullLiteral {
		if st02IntroducesLiteralKey(a, caseID, subject) {
			return st02Rewrite{}, false
		}

		if st02UnaliasedSelectGainsImplicitName(a, caseID, subject) {
			app = ApplicabilityUnsafe
		}

		return st02Rewrite{
			text:    subjectText,
			primary: m3bIsPrimaryExpr(a, subject),
			message: "unnecessary CASE null check returns the tested expression unchanged",
			app:     app,
		}, true
	}

	return st02Rewrite{
		text: formatter.FormatFunction("COALESCE", ctx.PrintOpts) + "(" + subjectText + ", " +
			m3bOuterText(a, ctx.StmtSQL, other) + ")",
		primary: true,
		message: "unnecessary CASE null check; use COALESCE",
		app:     app,
	}, true
}

// Bare literals can become column positions or invalid keys in ORDER BY
// and GROUP BY. Unary signs on either side of CASE can preserve that effect.
func st02IntroducesLiteralKey(a *sqlir.FlatAST, id, subject uint32) bool {
	for a.Kind(subject) == googlesql.ASTNodeKindAstUnaryExpression {
		subject = a.Nodes[subject].FirstChild
	}
	switch a.Kind(subject) {
	case googlesql.ASTNodeKindAstIntLiteral, googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstStringLiteral, googlesql.ASTNodeKindAstBytesLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral, googlesql.ASTNodeKindAstNullLiteral:
	default:
		return false
	}

	for p := a.Nodes[id].Parent; p != sqlir.InvalidNode; p = a.Nodes[p].Parent {
		switch a.Kind(p) {
		case googlesql.ASTNodeKindAstOrderingExpression, googlesql.ASTNodeKindAstGroupingItem,
			googlesql.ASTNodeKindAstRollup, googlesql.ASTNodeKindAstCube, googlesql.ASTNodeKindAstGroupingSet:
			return true
		case googlesql.ASTNodeKindAstStructConstructorWithParens, googlesql.ASTNodeKindAstUnaryExpression:
			continue
		default:
			return false
		}
	}

	return false
}

func st02UnaliasedSelectGainsImplicitName(a *sqlir.FlatAST, caseID, subject uint32) bool {
	parent := a.Nodes[caseID].Parent
	if parent == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(parent) {
	case googlesql.ASTNodeKindAstSelectColumn,
		googlesql.ASTNodeKindAstStructConstructorArg:
	default:
		return false
	}

	if selectColExprNode(a, parent) != caseID || a.ChildByKind(parent, googlesql.ASTNodeKindAstAlias) != sqlir.InvalidNode {
		return false
	}

	switch a.Kind(subject) {
	case googlesql.ASTNodeKindAstPathExpression,
		googlesql.ASTNodeKindAstIdentifier,
		googlesql.ASTNodeKindAstDotIdentifier:
		return true
	default:
		return false
	}
}

func st02IsNullSubject(a *sqlir.FlatAST, condID uint32) (subject uint32, isNot, ok bool) {
	op := a.Payload(condID)
	if a.Kind(condID) != googlesql.ASTNodeKindAstBinaryExpression || (op != "IS" && op != "IS NOT") {
		return sqlir.InvalidNode, false, false
	}

	lhs := a.Nodes[condID].FirstChild
	if lhs == sqlir.InvalidNode {
		return sqlir.InvalidNode, false, false
	}

	rhs := a.Nodes[lhs].NextSibling
	if rhs == sqlir.InvalidNode || a.Kind(rhs) != googlesql.ASTNodeKindAstNullLiteral {
		return sqlir.InvalidNode, false, false
	}

	return lhs, op == "IS NOT" || a.Nodes[condID].Flags&sqlir.FlagIsNot != 0, true
}

// Normalized trees can fold JSON keys and omit function modifiers such as
// IGNORE NULLS. Before deleting an operand, also require identical SQL
// tokens. Positional parameters denote different values at each occurrence.
func sameCaseOperand(ctx *ASTContext, left, right uint32) bool {
	a := ctx.FlatAST
	if !sqlir.EqualSubtree(a, left, right) {
		return false
	}

	l, r := a.Nodes[left], a.Nodes[right]
	i := syntax.TokenIndexFrom(a.Tokens, int(l.Start))
	j := syntax.TokenIndexFrom(a.Tokens, int(r.Start))
	for i < len(a.Tokens) && j < len(a.Tokens) {
		t, u := a.Tokens[i], a.Tokens[j]
		if int(t.End) > int(l.End) || int(u.End) > int(r.End) {
			return false
		}
		if t.IsTrivia() {
			i++
			continue
		}
		if u.IsTrivia() {
			j++
			continue
		}
		if !t.IsSQLCode() || !u.IsSQLCode() || t.Kind != u.Kind ||
			t.Text(ctx.StmtSQL) == "?" || t.Text(ctx.StmtSQL) != u.Text(ctx.StmtSQL) {
			return false
		}
		if int(t.End) == int(l.End) || int(u.End) == int(r.End) {
			return int(t.End) == int(l.End) && int(u.End) == int(r.End)
		}

		i++
		j++
	}

	return false
}

// --- ST04: Nested CASE in ELSE -> flatten into the parent CASE ---

func checkST04Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	outerKids := m3bChildren(a, nodeIdx)
	isValue := a.Kind(nodeIdx) == googlesql.ASTNodeKindAstCaseValueExpression
	if !caseHasElse(isValue, len(outerKids)) {
		return
	}

	inner := outerKids[len(outerKids)-1]
	if a.Kind(inner) != a.Kind(nodeIdx) {
		return
	}

	innerKids := m3bChildren(a, inner)
	if len(innerKids) < 2 {
		return
	}

	app := ApplicabilitySafe
	whenSearchStart := int(a.Nodes[inner].Start)
	if isValue {
		if !sameCaseOperand(ctx, outerKids[0], innerKids[0]) {
			return
		}

		if m3bSubtreeIsVolatile(a, ctx.ScriptTempTables, outerKids[0]) {
			app = ApplicabilityUnsafe
		}

		_, whenSearchStart = m3bOuterSpan(a, innerKids[0])
	}

	edits, ok := st04Edits(ctx, outerKids, innerKids, inner, whenSearchStart)
	if !ok {
		return
	}

	ctx.Report(Finding{
		Code:    "ST04",
		Span:    nodeSpan(a, inner),
		Message: "nested CASE in ELSE can be flattened into the parent CASE expression",
		Fixes: []FixSpec{{
			Description:   "Flatten nested CASE into parent CASE",
			Applicability: m3bApplicability(a.Tokens, app, edits),
			Edits:         edits,
		}},
	})
}

func caseHasElse(isValue bool, childCount int) bool {
	if isValue {
		return childCount >= 4 && childCount%2 == 0
	}

	return childCount >= 3 && childCount%2 == 1
}

func st04Edits(ctx *ASTContext, outerKids, innerKids []uint32, inner uint32, whenSearchStart int) ([]EditSpec, bool) {
	a := ctx.FlatAST
	prevChild := outerKids[len(outerKids)-2]
	_, prevEnd := m3bOuterSpan(a, prevChild)
	innerStart, innerEnd := m3bOuterSpan(a, inner)

	elseTok, found := findElseTokenBetween(a.Tokens, ctx.StmtSQL, prevEnd, innerStart)
	if !found {
		return nil, false
	}

	whenTok, found := syntax.FindSQLWord(a.Tokens, ctx.StmtSQL, whenSearchStart, int(a.Nodes[inner].End), "WHEN")
	if !found {
		return nil, false
	}

	_, lastEnd := m3bOuterSpan(a, innerKids[len(innerKids)-1])
	if lastEnd > innerEnd || int(whenTok.Start) < int(elseTok.End) {
		return nil, false
	}

	return []EditSpec{
		{Start: int(elseTok.Start), End: int(whenTok.Start), NewText: ""},
		{Start: lastEnd, End: innerEnd, NewText: ""},
	}, true
}

// --- ST08: SELECT DISTINCT(a) -> SELECT DISTINCT a ---

func checkST08Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if a.Nodes[nodeIdx].Flags&sqlir.FlagDistinct == 0 {
		return
	}

	listID := a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode || a.Nodes[listID].FirstChild == sqlir.InvalidNode {
		return
	}

	expr := selectColExprNode(a, a.Nodes[listID].FirstChild)
	if expr == sqlir.InvalidNode || a.Nodes[expr].Flags&sqlir.FlagParenthesized == 0 ||
		a.Kind(expr) == googlesql.ASTNodeKindAstExpressionSubquery {
		return
	}

	outerStart, outerEnd := m3bOuterSpan(a, expr)
	if outerStart == int(a.Nodes[expr].Start) {
		return
	}

	distinctIdx := syntax.PrevNonTriviaToken(a.Tokens, outerStart, int(a.Nodes[nodeIdx].Start))
	if distinctIdx < 0 || !a.Tokens[distinctIdx].IsSQLWord(ctx.StmtSQL, "DISTINCT") {
		return
	}

	tail := ""
	if outerEnd < len(ctx.StmtSQL) && m3bIsIdentByte(ctx.StmtSQL[outerEnd]) {
		tail = " "
	}

	edits := []EditSpec{
		{Start: int(a.Tokens[distinctIdx].End), End: int(a.Nodes[expr].Start), NewText: " "},
		{Start: int(a.Nodes[expr].End), End: outerEnd, NewText: tail},
	}

	ctx.Report(Finding{
		Code:    "ST08",
		Span:    syntax.ByteSpan{Start: int(a.Tokens[distinctIdx].Start), End: outerEnd},
		Message: "DISTINCT is not a function; remove the parentheses around the first SELECT expression",
		Fixes: []FixSpec{{
			Description:   "Remove parentheses after DISTINCT",
			Applicability: m3bApplicability(a.Tokens, ApplicabilitySafe, edits),
			Edits:         edits,
		}},
	})
}

func equalFoldASCII(s, upper string) bool {
	if len(s) != len(upper) {
		return false
	}

	for i := range len(s) {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}

		if c != upper[i] {
			return false
		}
	}

	return true
}
