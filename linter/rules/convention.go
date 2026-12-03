package rules

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

func conventionRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code:           "CV04",
			RequiredTokens: syntax.MaskHasCount,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstFunctionCall},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkCV04Node(ctx, nodeIdx)
			},
		},
		{
			Code:           "CV05",
			RequiredTokens: syntax.MaskHasNull,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstBinaryExpression},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkCV05Node(ctx, nodeIdx)
			},
		},
	}
}

// --- CV04: COUNT(1) / COUNT(0) -> COUNT(*) ---

func checkCV04Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if (a.Nodes[nodeIdx].Flags & (sqlir.FlagDistinct | sqlir.FlagChainedCall)) != 0 {
		return
	}

	fnPath := a.Nodes[nodeIdx].FirstChild
	if fnPath == sqlir.InvalidNode || a.Kind(fnPath) != googlesql.ASTNodeKindAstPathExpression {
		return
	}

	parts := a.PathParts(fnPath)
	if len(parts) != 1 || !strings.EqualFold(parts[0], "COUNT") {
		return
	}

	argID := sqlir.InvalidNode
	argCount := 0
	for c := a.Nodes[fnPath].NextSibling; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if isCountCallModifier(a.Kind(c)) {
			return
		}

		argID = c
		argCount++
		if argCount > 1 {
			return
		}
	}

	if argCount != 1 || argID == sqlir.InvalidNode {
		return
	}

	var curStyle, curText string
	switch a.Kind(argID) {
	case googlesql.ASTNodeKindAstStar:
		curStyle = "star"
		curText = "*"
	case googlesql.ASTNodeKindAstIntLiteral:
		raw := strings.TrimSpace(a.Text(argID))
		switch raw {
		case "1":
			curStyle = "1"
			curText = "1"
		case "0":
			curStyle = "0"
			curText = "0"
		default:
			return
		}
	default:
		return
	}

	preferred := resolveCV04PreferredStyle(ctx.RuleOptions("CV04"))
	if curStyle == preferred {
		return
	}

	targetText := "*"
	switch preferred {
	case "1":
		targetText = "1"
	case "0":
		targetText = "0"
	}

	rawArgSpan := nodeSpan(a, argID)
	argStart, argEnd := expandParenSpan(a, argID, rawArgSpan.Start, rawArgSpan.End)
	argSpan := syntax.ByteSpan{Start: argStart, End: argEnd}
	app := ApplicabilitySafe
	if hasCommentInSpan(a.Tokens, argSpan.Start, argSpan.End) {
		app = ApplicabilityUnsafe
	}

	ctx.Report(Finding{
		Code:    "CV04",
		Span:    nodeSpan(a, nodeIdx),
		Message: fmt.Sprintf("use COUNT(%s) instead of COUNT(%s)", targetText, curText),
		Fixes: []FixSpec{
			{
				Description:   fmt.Sprintf("Replace COUNT(%s) with COUNT(%s)", curText, targetText),
				Applicability: app,
				Edits: []EditSpec{
					{
						Start:   argSpan.Start,
						End:     argSpan.End,
						NewText: targetText,
					},
				},
			},
		},
	})
}

func isCountCallModifier(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstWhereClause,
		googlesql.ASTNodeKindAstHavingModifier,
		googlesql.ASTNodeKindAstGroupBy,
		googlesql.ASTNodeKindAstHaving,
		googlesql.ASTNodeKindAstClampedBetweenModifier,
		googlesql.ASTNodeKindAstWithReportModifier,
		googlesql.ASTNodeKindAstOrderBy,
		googlesql.ASTNodeKindAstLimitOffset:
		return true
	default:
		return false
	}
}

func resolveCV04PreferredStyle(opts bqconfig.RuleOptions) string {
	if opts == nil {
		return "star"
	}

	if v, ok := opts.String("prefer_count"); ok && v != "" {
		return v
	}

	if b, ok := opts.Bool("prefer_count_1"); ok && b {
		return "1"
	}

	if b, ok := opts.Bool("prefer_count_0"); ok && b {
		return "0"
	}

	return "star"
}

// --- CV05: = NULL / != NULL / <> NULL comparison -> IS [NOT] NULL ---

func checkCV05Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	op := strings.TrimSpace(a.Payload(nodeIdx))
	if op != "=" && op != "!=" && op != "<>" {
		return
	}

	lhs := a.Nodes[nodeIdx].FirstChild
	if lhs == sqlir.InvalidNode {
		return
	}

	rhs := a.Nodes[lhs].NextSibling
	if rhs == sqlir.InvalidNode {
		return
	}

	lhsIsNull := a.Kind(lhs) == googlesql.ASTNodeKindAstNullLiteral
	rhsIsNull := a.Kind(rhs) == googlesql.ASTNodeKindAstNullLiteral
	if !lhsIsNull && !rhsIsNull {
		return
	}

	rawKW := "IS NOT NULL"
	if op == "=" {
		rawKW = "IS NULL"
	}

	formattedKW := formatter.FormatKeyword(rawKW, ctx.PrintOpts)

	lhsStart, lhsEnd := expandParenSpan(a, lhs, int(a.Nodes[lhs].Start), int(a.Nodes[lhs].End))
	rhsStart, rhsEnd := expandParenSpan(a, rhs, int(a.Nodes[rhs].Start), int(a.Nodes[rhs].End))

	var edit EditSpec
	var sourceSpans []syntax.ByteSpan
	if rhsIsNull {
		edit = EditSpec{
			Start:   lhsEnd,
			End:     rhsEnd,
			NewText: " " + formattedKW,
		}
	} else {
		rhsText := ctx.StmtSQL[rhsStart:rhsEnd]
		edit = EditSpec{
			Start:   min(int(a.Nodes[nodeIdx].Start), lhsStart),
			End:     rhsEnd,
			NewText: rhsText + " " + formattedKW,
		}
		sourceSpans = []syntax.ByteSpan{{Start: rhsStart, End: rhsEnd}}
	}

	ctx.Report(Finding{
		Code:    "CV05",
		Span:    nodeSpan(a, nodeIdx),
		Message: fmt.Sprintf("comparison with NULL using %q always evaluates to UNKNOWN; use %s", op, rawKW),
		Fixes: []FixSpec{
			{
				Description:   "Replace NULL comparison with " + formattedKW,
				Applicability: ApplicabilityUnsafe,
				Edits:         []EditSpec{edit},
				SourceSpans:   sourceSpans,
			},
		},
	})
}

func expandParenSpan(a *sqlir.FlatAST, nodeID uint32, start, end int) (int, int) {
	if a == nil || int(nodeID) >= len(a.Nodes) || (a.Nodes[nodeID].Flags&sqlir.FlagParenthesized) == 0 {
		return start, end
	}

	minLeft, maxRight := parenSearchBounds(a, nodeID)

	return expandParenSpanWithBounds(a, start, end, minLeft, maxRight)
}

func expandParenSpanWithBounds(a *sqlir.FlatAST, start, end, minLeft, maxRight int) (int, int) {
	curStart, curEnd := start, end
	for {
		leftIdx := prevNonTriviaSQLToken(a.Tokens, curStart, minLeft)
		if leftIdx < 0 || a.Tokens[leftIdx].Mode != syntax.ModeSQL ||
			a.Tokens[leftIdx].Kind != syntax.TokenPunct || a.Tokens[leftIdx].Text(a.SQL) != "(" {
			break
		}

		rightIdx := nextNonTriviaSQLToken(a.Tokens, curEnd, maxRight)
		if rightIdx < 0 || a.Tokens[rightIdx].Mode != syntax.ModeSQL ||
			a.Tokens[rightIdx].Kind != syntax.TokenPunct || a.Tokens[rightIdx].Text(a.SQL) != ")" {
			break
		}

		curStart = a.Tokens[leftIdx].Start
		curEnd = a.Tokens[rightIdx].End
	}

	return curStart, curEnd
}

func parenSearchBounds(a *sqlir.FlatAST, nodeID uint32) (int, int) {
	minLeft, maxRight := 0, len(a.SQL)
	parent := a.Nodes[nodeID].Parent
	if parent == sqlir.InvalidNode || int(parent) >= len(a.Nodes) {
		return minLeft, maxRight
	}

	pNode := a.Nodes[parent]
	if pNode.End > pNode.Start && int(pNode.End) <= len(a.SQL) {
		minLeft = int(pNode.Start)
		maxRight = int(pNode.End)
	}

	if a.Kind(parent) == googlesql.ASTNodeKindAstFunctionCall {
		if callee := pNode.FirstChild; callee != sqlir.InvalidNode {
			openIdx := nextNonTriviaSQLToken(a.Tokens, int(a.Nodes[callee].End), maxRight)
			if openIdx >= 0 && a.Tokens[openIdx].Mode == syntax.ModeSQL &&
				a.Tokens[openIdx].Kind == syntax.TokenPunct && a.Tokens[openIdx].Text(a.SQL) == "(" {
				minLeft = a.Tokens[openIdx].End
			}
		}
	}

	return minLeft, maxRight
}

func prevNonTriviaSQLToken(tokens []syntax.Token, beforeOff, minOff int) int {
	if beforeOff <= minOff || len(tokens) == 0 {
		return -1
	}

	_, idx, ok := syntax.TokenBefore(tokens, beforeOff-1)
	if !ok {
		return -1
	}

	for i := idx; i >= 0; i-- {
		tok := tokens[i]
		if tok.Start < minOff {
			break
		}

		if tok.End <= beforeOff && !tok.IsTrivia() {
			return i
		}
	}

	return -1
}

func nextNonTriviaSQLToken(tokens []syntax.Token, afterOff, maxOff int) int {
	if afterOff >= maxOff || len(tokens) == 0 {
		return -1
	}

	_, idx, ok := syntax.TokenAt(tokens, afterOff)
	if !ok {
		return -1
	}

	for i := idx; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.End > maxOff {
			break
		}

		if tok.Start >= afterOff && !tok.IsTrivia() {
			return i
		}
	}

	return -1
}
