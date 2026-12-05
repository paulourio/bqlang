package rules

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

func structureRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code:           "ST01",
			RequiredTokens: syntax.MaskHasCase | syntax.MaskHasNull,
			ASTKinds: []googlesql.ASTNodeKind{
				googlesql.ASTNodeKindAstCaseNoValueExpression,
				googlesql.ASTNodeKindAstCaseValueExpression,
			},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkST01Node(ctx, nodeIdx)
			},
		},
		{
			Code:           "ST03",
			RequiredTokens: syntax.MaskHasWith,
			CheckStmt:      checkST03,
		},
		{
			Code:           "ST12",
			RequiredTokens: syntax.MaskHasConsecutiveSemicolon,
			CheckLexical:   checkST12,
		},
	}
}

// --- ST01: Redundant ELSE NULL in scalar CASE expressions ---

func checkST01Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	childCount := 0
	prevChild := sqlir.InvalidNode
	lastChild := sqlir.InvalidNode

	for c := a.Nodes[nodeIdx].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		prevChild = lastChild
		lastChild = c
		childCount++
	}

	if lastChild == sqlir.InvalidNode || prevChild == sqlir.InvalidNode {
		return
	}

	var hasElse bool
	switch a.Kind(nodeIdx) {
	case googlesql.ASTNodeKindAstCaseNoValueExpression:
		hasElse = childCount >= 3 && childCount%2 == 1
	case googlesql.ASTNodeKindAstCaseValueExpression:
		hasElse = childCount >= 4 && childCount%2 == 0
	default:
		return
	}

	if !hasElse || a.Kind(lastChild) != googlesql.ASTNodeKindAstNullLiteral {
		return
	}

	elseTok, found := findElseTokenBetween(a.Tokens, ctx.StmtSQL, int(a.Nodes[prevChild].End), int(a.Nodes[lastChild].Start))
	if !found {
		return
	}

	wsBeforeElse := stepBackHorizWS(ctx.StmtSQL, int(elseTok.Start))
	_, elseExprEnd := expandParenSpan(a, lastChild, int(a.Nodes[lastChild].Start), int(a.Nodes[lastChild].End))

	// If ELSE NULL occupies its own line, drop the preceding newline too so no blank line remains.
	editStart := wsBeforeElse
	if wsBeforeElse > 0 && ctx.StmtSQL[wsBeforeElse-1] == '\n' && isOnlyHorizWSToLineEnd(ctx.StmtSQL, elseExprEnd) {
		editStart = wsBeforeElse - 1
		if editStart > 0 && ctx.StmtSQL[editStart-1] == '\r' {
			editStart--
		}
	}

	app := ApplicabilitySafe
	if hasCommentInSpan(a.Tokens, editStart, elseExprEnd) {
		app = ApplicabilityUnsafe
	}

	ctx.Report(Finding{
		Code:    "ST01",
		Span:    syntax.ByteSpan{Start: int(elseTok.Start), End: elseExprEnd},
		Message: "redundant ELSE NULL in CASE expression",
		Tags:    []DiagnosticTag{TagUnnecessary},
		Fixes: []FixSpec{
			{
				Description:   "Remove redundant ELSE NULL",
				Applicability: app,
				Edits: []EditSpec{
					{
						Start:   editStart,
						End:     elseExprEnd,
						NewText: "",
					},
				},
			},
		},
	})
}

func findElseTokenBetween(tokens []syntax.Token, sql string, start, end int) (syntax.Token, bool) {
	_, idx, ok := syntax.TokenBefore(tokens, end)
	if !ok {
		return syntax.Token{}, false
	}

	for i := idx; i >= 0; i-- {
		tok := tokens[i]
		if int(tok.End) <= start {
			break
		}

		if int(tok.Start) >= start && tok.Mode == syntax.ModeSQL && tok.Kind == syntax.TokenIdent && strings.EqualFold(tok.Text(sql), "ELSE") {
			return tok, true
		}
	}

	return syntax.Token{}, false
}

func isOnlyHorizWSToLineEnd(sql string, off int) bool {
	for off < len(sql) {
		switch sql[off] {
		case ' ', '\t':
			off++
		case '\n', '\r':
			return true
		default:
			return false
		}
	}

	return true
}

// --- ST03: Unused CTE in WITH / Pipe |> WITH ---

func checkST03(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil || ctx.FlatAST.Truncated {
		return
	}

	a := ctx.FlatAST
	scope := a.Scope()
	ctes := scope.CTEs()
	if len(ctes) == 0 {
		return
	}

	used := collectUsedCTEs(a, scope, len(ctes))

	byWith := make(map[uint32][]sqlir.CTEEntry)
	for _, c := range ctes {
		byWith[c.WithClauseNode] = append(byWith[c.WithClauseNode], c)
	}

	for _, c := range ctes {
		if _, isUsed := used[c.EntryNode]; isUsed {
			continue
		}

		reportUnusedCTE(ctx, a, c, byWith[c.WithClauseNode])
	}
}

func collectUsedCTEs(a *sqlir.FlatAST, scope *sqlir.ScopeIndex, cteCount int) map[uint32]struct{} {
	used := make(map[uint32]struct{}, cteCount)
	for _, ref := range scope.TableRefs() {
		if len(ref.Parts) != 1 {
			continue
		}

		if matched, ok := scope.LookupCTE(ref.Parts[0], ref.Node); ok && !a.Contains(matched.EntryNode, ref.Node) {
			used[matched.EntryNode] = struct{}{}
		}
	}

	if !a.HasKind(googlesql.ASTNodeKindAstTableClause) {
		return used
	}

	for i := range a.Nodes {
		tcID := uint32(i)
		if a.Kind(tcID) != googlesql.ASTNodeKindAstTableClause {
			continue
		}

		pathID := a.ChildByKind(tcID, googlesql.ASTNodeKindAstPathExpression)
		if pathID == sqlir.InvalidNode {
			continue
		}

		parts := a.PathParts(pathID)
		if len(parts) != 1 {
			continue
		}

		if matched, ok := scope.LookupCTE(parts[0], tcID); ok && !a.Contains(matched.EntryNode, tcID) {
			used[matched.EntryNode] = struct{}{}
		}
	}

	return used
}

func reportUnusedCTE(ctx *StmtContext, a *sqlir.FlatAST, c sqlir.CTEEntry, group []sqlir.CTEEntry) {
	edits := buildST03RemovalEdit(a, ctx.StmtSQL, c, group)

	var fixes []FixSpec
	if len(edits) > 0 {
		fixes = []FixSpec{
			{
				Description:    fmt.Sprintf("Remove unused CTE %q", c.Name),
				Applicability:  ApplicabilityUnsafe,
				IsolationLevel: c.WithClauseNode + 1,
				Edits:          edits,
			},
		}
	}

	ctx.Report(Finding{
		Code:    "ST03",
		Span:    nodeSpan(a, c.EntryNode),
		Message: fmt.Sprintf("unused CTE %q", c.Name),
		Tags:    []DiagnosticTag{TagUnnecessary},
		Fixes:   fixes,
	})
}

func buildST03RemovalEdit(
	a *sqlir.FlatAST,
	sql string,
	cte sqlir.CTEEntry,
	group []sqlir.CTEEntry,
) []EditSpec {
	if len(group) == 1 {
		withNode := cte.WithClauseNode
		parent := a.Nodes[withNode].Parent
		if parent != sqlir.InvalidNode && a.Kind(parent) == googlesql.ASTNodeKindAstPipeWith {
			pipeTok, found := findPrecedingPipeToken(a.Tokens, sql, int(a.Nodes[parent].Start))
			if !found {
				return nil
			}

			start := stepBackHorizWS(sql, int(pipeTok.Start))
			end := int(a.Nodes[parent].End)

			return []EditSpec{{Start: start, End: end, NewText: ""}}
		}

		start := int(a.Nodes[withNode].Start)
		end := skipWhitespaceAfterWithClause(a.Tokens, int(a.Nodes[withNode].End), len(sql))

		return []EditSpec{{Start: start, End: end, NewText: ""}}
	}

	idx := slices.IndexFunc(group, func(e sqlir.CTEEntry) bool { return e.EntryNode == cte.EntryNode })
	if idx < 0 {
		return nil
	}

	if idx < len(group)-1 {
		return []EditSpec{{
			Start:   int(a.Nodes[cte.EntryNode].Start),
			End:     int(a.Nodes[group[idx+1].EntryNode].Start),
			NewText: "",
		}}
	}

	return []EditSpec{{
		Start:   int(a.Nodes[group[idx-1].EntryNode].End),
		End:     int(a.Nodes[cte.EntryNode].End),
		NewText: "",
	}}
}

func skipWhitespaceAfterWithClause(tokens []syntax.Token, afterOff, maxLen int) int {
	_, idx, _ := syntax.TokenAt(tokens, afterOff)
	end := afterOff
	for i := idx; i < len(tokens); i++ {
		tok := tokens[i]
		if int(tok.Start) < afterOff {
			continue
		}

		if tok.Kind == syntax.TokenWhitespace || tok.Kind == syntax.TokenNewline {
			end = int(tok.End)

			continue
		}

		break
	}

	return min(end, maxLen)
}

// --- ST12: Consecutive semicolons ---

func checkST12(ctx *LexicalContext) {
	if ctx == nil || len(ctx.Tokens) == 0 || !ctx.TriggerMask.Has(syntax.MaskHasConsecutiveSemicolon) {
		return
	}

	prevSemi := false
	for _, tok := range ctx.Tokens {
		if tok.IsTrivia() {
			continue
		}

		if tok.Mode == syntax.ModeSQL && tok.Kind == syntax.TokenPunct && tok.Text(ctx.Source) == ";" {
			if prevSemi {
				ctx.Report(Finding{
					Code:       "ST12",
					Span:       syntax.ByteSpan{Start: int(tok.Start), End: int(tok.End)},
					IsOrigSpan: true,
					Message:    "redundant consecutive semicolon creates an empty statement",
					Tags:       []DiagnosticTag{TagUnnecessary},
					Fixes: []FixSpec{
						{
							Description:   "Remove redundant semicolon",
							Applicability: ApplicabilitySafe,
							Cosmetic:      true,
							Edits: []EditSpec{
								{
									Start:   int(tok.Start),
									End:     int(tok.End),
									NewText: "",
								},
							},
						},
					},
				})
			}

			prevSemi = true

			continue
		}

		prevSemi = false
	}
}
