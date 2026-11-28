package rules

import (
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

func ambiguousRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code: "AM06",
			ASTKinds: []googlesql.ASTNodeKind{
				googlesql.ASTNodeKindAstGroupBy,
				googlesql.ASTNodeKindAstOrderBy,
			},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkAM06Node(ctx, nodeIdx)
			},
		},
		{
			Code:     "AM08",
			ASTKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstJoin},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkAM08Node(ctx, nodeIdx)
			},
		},
		{
			Code: "AM09",
			ASTKinds: []googlesql.ASTNodeKind{
				googlesql.ASTNodeKindAstLimitOffset,
				googlesql.ASTNodeKindAstGqlPage,
			},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkAM09Node(ctx, nodeIdx)
			},
		},
	}
}

// --- AM06: Inconsistent ordinal vs named references in GROUP BY / ORDER BY ---

func checkAM06Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	kind := a.Kind(nodeIdx)
	if kind == googlesql.ASTNodeKindAstGroupBy && a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstGroupByAll) != sqlir.InvalidNode {
		return
	}

	hasOrdinal, hasNamed := classifyGroupOrderItems(a, nodeIdx, kind)
	style, _ := ctx.RuleOptions("AM06").String("group_by_and_order_by_style")
	if style == "" {
		style = "consistent"
	}

	clauseName := "ORDER BY"
	if kind == googlesql.ASTNodeKindAstGroupBy {
		clauseName = "GROUP BY"
	}

	if msg := evaluateAM06Style(style, clauseName, hasOrdinal, hasNamed); msg != "" {
		ctx.Report(Finding{
			Code:    "AM06",
			Span:    nodeSpan(a, nodeIdx),
			Message: msg,
		})
	}
}

func classifyGroupOrderItems(a *sqlir.FlatAST, nodeIdx uint32, kind googlesql.ASTNodeKind) (hasOrdinal, hasNamed bool) {
	itemKind := googlesql.ASTNodeKindAstOrderingExpression
	if kind == googlesql.ASTNodeKindAstGroupBy {
		itemKind = googlesql.ASTNodeKindAstGroupingItem
	}

	for c := a.Nodes[nodeIdx].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != itemKind {
			continue
		}

		exprID := a.Nodes[c].FirstChild
		if exprID != sqlir.InvalidNode && a.Kind(exprID) == googlesql.ASTNodeKindAstIntLiteral {
			hasOrdinal = true
		} else {
			hasNamed = true
		}
	}

	return hasOrdinal, hasNamed
}

func evaluateAM06Style(style, clauseName string, hasOrdinal, hasNamed bool) string {
	switch style {
	case "consistent":
		if hasOrdinal && hasNamed {
			return clauseName + " mixes ordinal column positions and named references"
		}
	case "explicit":
		if hasOrdinal {
			return clauseName + " uses ordinal column positions; configure or use explicit column names"
		}
	case "implicit":
		if hasNamed {
			return clauseName + " uses named references; ordinal positions are configured"
		}
	}

	return ""
}

// --- AM08: Implicit cross join (comma join / conditionless JOIN, excluding UNNEST) ---

func checkAM08Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	lhs := a.Nodes[nodeIdx].FirstChild
	if lhs == sqlir.InvalidNode {
		return
	}

	if a.Kind(lhs) == googlesql.ASTNodeKindAstPipeJoinLhsPlaceholder {
		lhs = a.Nodes[lhs].NextSibling
		if lhs == sqlir.InvalidNode {
			return
		}
	}

	rhs := findJoinRHSNode(a, lhs)
	if rhs == sqlir.InvalidNode || isUnnestJoinRHS(a, rhs) {
		return
	}

	payload := a.Payload(nodeIdx)
	if joinPayloadHasKind(payload, "COMMA") {
		commaTok, found := findCommaTokenBetween(a.Tokens, ctx.StmtSQL, int(a.Nodes[lhs].End), int(a.Nodes[rhs].Start))
		spanStart := int(a.Nodes[lhs].End)
		if found {
			spanStart = commaTok.Start
		}

		var fixes []FixSpec
		if found {
			fixes = buildCommaCrossJoinFix(ctx, commaTok)
		}

		ctx.Report(Finding{
			Code:    "AM08",
			Span:    syntax.ByteSpan{Start: spanStart, End: int(a.Nodes[rhs].End)},
			Message: "implicit comma cross join; use explicit CROSS JOIN or INNER JOIN ... ON",
			Fixes:   fixes,
		})

		return
	}

	if joinPayloadHasKind(payload, "CROSS") || (a.Nodes[nodeIdx].Flags&sqlir.FlagNatural) != 0 {
		return
	}

	if a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstOnClause) != sqlir.InvalidNode ||
		a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstUsingClause) != sqlir.InvalidNode {
		return
	}

	ctx.Report(Finding{
		Code:    "AM08",
		Span:    nodeSpan(a, nodeIdx),
		Message: "JOIN clause is missing ON or USING condition",
	})
}

func joinPayloadHasKind(payload, target string) bool {
	for part := range strings.SplitSeq(payload, ",") {
		if strings.EqualFold(strings.TrimSpace(part), target) {
			return true
		}
	}

	return false
}

func buildCommaCrossJoinFix(ctx *ASTContext, commaTok syntax.Token) []FixSpec {
	prefix := " "
	if commaTok.Start > 0 {
		prev := ctx.StmtSQL[commaTok.Start-1]
		if prev == ' ' || prev == '\t' || prev == '\n' || prev == '\r' {
			prefix = ""
		}
	}

	suffix := ""
	if commaTok.End < len(ctx.StmtSQL) {
		next := ctx.StmtSQL[commaTok.End]
		if next != ' ' && next != '\t' && next != '\n' && next != '\r' {
			suffix = " "
		}
	}

	crossJoin := prefix + formatter.FormatKeyword("CROSS JOIN", ctx.PrintOpts) + suffix

	return []FixSpec{
		{
			Description:   "Replace implicit comma join with CROSS JOIN",
			Applicability: ApplicabilityUnsafe,
			Edits: []EditSpec{
				{
					Start:   commaTok.Start,
					End:     commaTok.End,
					NewText: crossJoin,
				},
			},
		},
	}
}

// --- AM09: LIMIT ... OFFSET ... without ORDER BY ---

func checkAM09Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	reqNoOffset, _ := ctx.RuleOptions("AM09").Bool("require_order_by_without_offset")

	switch a.Kind(nodeIdx) {
	case googlesql.ASTNodeKindAstLimitOffset:
		checkAM09LimitOffset(ctx, a, nodeIdx, reqNoOffset)
	case googlesql.ASTNodeKindAstGqlPage:
		checkAM09GqlPage(ctx, a, nodeIdx, reqNoOffset)
	default:
	}
}

func checkAM09LimitOffset(ctx *ASTContext, a *sqlir.FlatAST, nodeIdx uint32, reqNoOffset bool) {
	parent := a.Nodes[nodeIdx].Parent
	if parent == sqlir.InvalidNode {
		return
	}

	pk := a.Kind(parent)
	if pk != googlesql.ASTNodeKindAstQuery && pk != googlesql.ASTNodeKindAstPipeLimitOffset {
		return
	}

	limitChild := a.Nodes[nodeIdx].FirstChild
	hasOffset := limitChild != sqlir.InvalidNode && a.Nodes[limitChild].NextSibling != sqlir.InvalidNode
	if !hasOffset && !reqNoOffset {
		return
	}

	if pk == googlesql.ASTNodeKindAstQuery {
		if a.ChildByKind(parent, googlesql.ASTNodeKindAstOrderBy) != sqlir.InvalidNode {
			return
		}
	} else if pipeStageHasPrecedingOrderBy(a, parent) {
		return
	}

	ctx.Report(Finding{
		Code:    "AM09",
		Span:    nodeSpan(a, nodeIdx),
		Message: "LIMIT/OFFSET without ORDER BY produces non-deterministic row ordering",
	})
}

func checkAM09GqlPage(ctx *ASTContext, a *sqlir.FlatAST, nodeIdx uint32, reqNoOffset bool) {
	hasOffset := a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstGqlPageOffset) != sqlir.InvalidNode
	hasLimit := a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstGqlPageLimit) != sqlir.InvalidNode
	if !hasOffset && (!reqNoOffset || !hasLimit) {
		return
	}

	parent := a.Nodes[nodeIdx].Parent
	if parent != sqlir.InvalidNode && a.Kind(parent) == googlesql.ASTNodeKindAstGqlOrderByAndPage {
		if a.ChildByKind(parent, googlesql.ASTNodeKindAstOrderBy) != sqlir.InvalidNode {
			return
		}
	}

	ctx.Report(Finding{
		Code:    "AM09",
		Span:    nodeSpan(a, nodeIdx),
		Message: "GQL OFFSET/LIMIT without ORDER BY produces non-deterministic row ordering",
	})
}

func pipeStageHasPrecedingOrderBy(a *sqlir.FlatAST, limitStage uint32) bool {
	container := a.Nodes[limitStage].Parent
	if container == sqlir.InvalidNode {
		return false
	}

	ordered := false
	for c := a.Nodes[container].FirstChild; c != sqlir.InvalidNode && c != limitStage; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstPipeOrderBy:
			ordered = true
		case googlesql.ASTNodeKindAstQuery:
			ordered = a.ChildByKind(c, googlesql.ASTNodeKindAstOrderBy) != sqlir.InvalidNode
		case googlesql.ASTNodeKindAstPipeAggregate,
			googlesql.ASTNodeKindAstPipeJoin,
			googlesql.ASTNodeKindAstPipeSetOperation,
			googlesql.ASTNodeKindAstPipeRecursiveUnion,
			googlesql.ASTNodeKindAstPipeCall,
			googlesql.ASTNodeKindAstPipePivot,
			googlesql.ASTNodeKindAstPipeUnpivot,
			googlesql.ASTNodeKindAstPipeMatchRecognize:
			ordered = false
		default:
		}
	}

	return ordered
}
