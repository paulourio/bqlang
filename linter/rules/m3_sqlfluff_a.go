package rules

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// m3SQLFluffARuleBindings returns the AL01-AL06, AM01-AM07, BQ01, and CV01-CV13 SQLFluff-parity rules.
func m3SQLFluffARuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code:         "AL01",
			ASTKinds:     []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstAlias},
			CheckASTNode: checkAL01Node,
		},
		{
			Code:         "AL02",
			ASTKinds:     []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstAlias},
			CheckASTNode: checkAL02Node,
		},
		{
			Code:         "AL03",
			ASTKinds:     []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstSelect},
			CheckASTNode: checkAL03Node,
		},
		{
			Code:         "AL06",
			ASTKinds:     []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstAlias},
			CheckASTNode: checkAL06Node,
		},
		{
			Code:           "AM01",
			RequiredTokens: syntax.MaskHasDistinct | syntax.MaskHasGroup,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstSelect},
			RequiredKinds:  []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstGroupBy},
			CheckASTNode:   checkAM01Node,
		},
		{
			Code:           "AM03",
			RequiredTokens: syntax.MaskHasOrder,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstOrderBy},
			CheckASTNode:   checkAM03Node,
		},
		{
			Code:      "AM04",
			CheckStmt: checkAM04,
		},
		{
			Code:           "AM05",
			RequiredTokens: syntax.MaskHasJoin,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstJoin},
			CheckASTNode:   checkAM05Node,
		},
		{
			Code:           "AM07",
			RequiredTokens: syntax.MaskHasSetOp,
			ASTKinds: []googlesql.ASTNodeKind{
				googlesql.ASTNodeKindAstSetOperation,
				googlesql.ASTNodeKindAstPipeSetOperation,
			},
			CheckASTNode: checkAM07Node,
		},
		{
			Code:           "BQ01",
			RequiredTokens: syntax.MaskHasWith,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstWithExpression},
			CheckASTNode:   checkBQ01Node,
		},
		{
			Code:           "CV01",
			RequiredTokens: syntax.MaskHasNotEqual,
			CheckLexical:   checkCV01,
		},
		{
			Code:           "CV02",
			RequiredTokens: syntax.MaskHasIfNull,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstFunctionCall},
			CheckASTNode:   checkCV02Node,
		},
		{
			Code:         "CV07",
			ASTKinds:     []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstQueryStatement},
			CheckASTNode: checkCV07Node,
		},
		{
			Code:           "CV08",
			RequiredTokens: syntax.MaskHasRight | syntax.MaskHasJoin,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstJoin},
			CheckASTNode:   checkCV08Node,
		},
		{
			Code:         "CV09",
			CheckLexical: checkCV09,
		},
		{
			Code: "CV12",
			ASTKinds: []googlesql.ASTNodeKind{
				googlesql.ASTNodeKindAstSelect,
				googlesql.ASTNodeKindAstFromQuery,
			},
			RequiredKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstJoin},
			CheckASTNode:  checkCV12Node,
		},
		{
			Code:           "CV13",
			RequiredTokens: syntax.MaskHasWith,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstQueryStatement},
			RequiredKinds:  []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstWithClause},
			CheckASTNode:   checkCV13Node,
		},
	}
}

// --- Shared token and alias helpers for the SQLFluff parity pack A ---

// sfaTokenIndexFrom returns the index of the first token ending after off.
func sfaTokenIndexFrom(tokens []syntax.Token, off int) int {
	return sort.Search(len(tokens), func(i int) bool { return tokens[i].End > off })
}

// sfaFirstCodeToken returns the first non-trivia token fully inside [start, end).
func sfaFirstCodeToken(tokens []syntax.Token, start, end int) (syntax.Token, bool) {
	for i := sfaTokenIndexFrom(tokens, start); i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Start >= end {
			break
		}

		if tok.Start >= start && !tok.IsTrivia() {
			return tok, tok.End <= end
		}
	}

	return syntax.Token{}, false
}

// sfaLastCodeToken returns the last non-trivia token fully inside [start, end).
func sfaLastCodeToken(tokens []syntax.Token, start, end int) (syntax.Token, bool) {
	idx := sfaTokenIndexFrom(tokens, start)
	var (
		last  syntax.Token
		found bool
	)
	for i := idx; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.End > end {
			break
		}

		if tok.Start >= start && !tok.IsTrivia() {
			last = tok
			found = true
		}
	}

	return last, found
}

// sfaIsSQLWord reports whether tok is an unquoted SQL identifier or keyword equal to word.
func sfaIsSQLWord(tok syntax.Token, sql, word string) bool {
	return tok.Mode == syntax.ModeSQL && tok.Kind == syntax.TokenIdent && strings.EqualFold(tok.Text(sql), word)
}

// sfaIsSQLPunct reports whether tok is the SQL punctuation p.
func sfaIsSQLPunct(tok syntax.Token, sql, p string) bool {
	return tok.Mode == syntax.ModeSQL && tok.Kind == syntax.TokenPunct && tok.Text(sql) == p
}

// sfaFindWordToken returns the first SQL keyword token equal to word inside [start, end).
func sfaFindWordToken(tokens []syntax.Token, sql string, start, end int, word string) (syntax.Token, bool) {
	for i := sfaTokenIndexFrom(tokens, start); i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Start >= end {
			break
		}

		if tok.Start >= start && sfaIsSQLWord(tok, sql, word) {
			return tok, true
		}
	}

	return syntax.Token{}, false
}

// sfaIsPlaceholderName reports whether name is a projected Jinja expression placeholder.
func sfaIsPlaceholderName(name string) bool {
	return strings.HasPrefix(name, "__bqpls_")
}

func sfaIsIdentByte(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b >= utf8.RuneSelf
}

// sfaAliasHasAS reports whether the alias node span contains an explicit AS keyword.
func sfaAliasHasAS(a *sqlir.FlatAST, aliasID uint32) bool {
	n := a.Nodes[aliasID]
	_, found := sfaFindWordToken(a.Tokens, a.SQL, int(n.Start), int(n.End), "AS")

	return found
}

// sfaAliasIdent returns the alias identifier node and its unquoted name.
func sfaAliasIdent(a *sqlir.FlatAST, aliasID uint32) (uint32, string) {
	identID := a.ChildByKind(aliasID, googlesql.ASTNodeKindAstIdentifier)
	if identID == sqlir.InvalidNode {
		return sqlir.InvalidNode, ""
	}

	return identID, identValue(a, identID)
}

// sfaIsTableAliasParent reports whether an Alias child of parent names a table
// or row source whose AS keyword is optional and rendered by bqfmt.
func sfaIsTableAliasParent(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstTablePathExpression,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstTvf,
		googlesql.ASTNodeKindAstGraphTableQuery,
		googlesql.ASTNodeKindAstPivotClause,
		googlesql.ASTNodeKindAstUnpivotClause,
		googlesql.ASTNodeKindAstMatchRecognizeClause,
		googlesql.ASTNodeKindAstUpdateStatement,
		googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstMergeStatement:
		return true
	default:
		return false
	}
}

// sfaColumnAliasSelect returns the Select owning a column alias, or InvalidNode
// when aliasID is not an optional-AS select-list or pipe GROUP BY alias.
func sfaColumnAliasSelect(a *sqlir.FlatAST, aliasID uint32) uint32 {
	owner := a.Nodes[aliasID].Parent
	if owner == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	switch a.Kind(owner) {
	case googlesql.ASTNodeKindAstSelectColumn:
		list := a.Nodes[owner].Parent
		if list == sqlir.InvalidNode || a.Kind(list) != googlesql.ASTNodeKindAstSelectList {
			return sqlir.InvalidNode
		}

		sel := a.Nodes[list].Parent
		if sel == sqlir.InvalidNode || a.Kind(sel) != googlesql.ASTNodeKindAstSelect {
			return sqlir.InvalidNode
		}

		return sel
	case googlesql.ASTNodeKindAstGroupingItem:
		gb := a.Nodes[owner].Parent
		if gb == sqlir.InvalidNode || a.Kind(gb) != googlesql.ASTNodeKindAstGroupBy {
			return sqlir.InvalidNode
		}

		sel := a.Nodes[gb].Parent
		if sel == sqlir.InvalidNode || a.Kind(sel) != googlesql.ASTNodeKindAstSelect {
			return sqlir.InvalidNode
		}

		return sel
	default:
		return sqlir.InvalidNode
	}
}

// sfaIsGraphSelect reports whether sel belongs to a GQL RETURN or graph query,
// where aliases follow GQL rules instead of SELECT-list rules.
func sfaIsGraphSelect(a *sqlir.FlatAST, sel uint32) bool {
	p := a.Nodes[sel].Parent

	return p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstGqlReturn
}

func sfaAliasingStyle(opts bqconfig.RuleOptions) string {
	if v, ok := opts.String("aliasing"); ok && strings.EqualFold(v, "implicit") {
		return "implicit"
	}

	return "explicit"
}

// sfaReportAliasStyle emits AL01/AL02 findings for one alias node.
func sfaReportAliasStyle(ctx *ASTContext, aliasID uint32, code, noun string) {
	a := ctx.FlatAST
	identID, name := sfaAliasIdent(a, aliasID)
	if identID == sqlir.InvalidNode || name == "" {
		return
	}

	hasAS := sfaAliasHasAS(a, aliasID)
	style := sfaAliasingStyle(ctx.RuleOptions(code))
	span := nodeSpan(a, aliasID)

	if style == "implicit" {
		if !hasAS {
			return
		}

		ctx.Report(Finding{
			Code:    code,
			Span:    span,
			Message: fmt.Sprintf("%s alias %q uses AS; configured aliasing style is implicit (bqfmt always renders AS)", noun, name),
		})

		return
	}

	if hasAS {
		return
	}

	var fixes []FixSpec
	if !sfaIsPlaceholderName(name) {
		insertAt := int(a.Nodes[identID].Start)
		fixes = []FixSpec{{
			Description:   "Insert AS before " + noun + " alias",
			Applicability: ApplicabilitySafe,
			Edits: []EditSpec{{
				Start:   insertAt,
				End:     insertAt,
				NewText: formatter.FormatKeyword("AS", ctx.PrintOpts) + " ",
			}},
		}}
	}

	ctx.Report(Finding{
		Code:    code,
		Span:    span,
		Message: fmt.Sprintf("implicit %s alias %q; use explicit AS", noun, name),
		Fixes:   fixes,
	})
}

// --- AL01: explicit AS on table aliases ---

func checkAL01Node(ctx *ASTContext, aliasID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	parent := a.Nodes[aliasID].Parent
	if parent == sqlir.InvalidNode || !sfaIsTableAliasParent(a.Kind(parent)) {
		return
	}

	sfaReportAliasStyle(ctx, aliasID, "AL01", "table")
}

// --- AL02: explicit AS on column aliases ---

func checkAL02Node(ctx *ASTContext, aliasID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	sel := sfaColumnAliasSelect(a, aliasID)
	if sel == sqlir.InvalidNode || sfaIsGraphSelect(a, sel) {
		return
	}

	selParent := a.Nodes[sel].Parent
	if selParent != sqlir.InvalidNode {
		switch a.Kind(selParent) {
		case googlesql.ASTNodeKindAstWithExpression, googlesql.ASTNodeKindAstMatchRecognizeClause:
			return
		default:
		}
	}

	sfaReportAliasStyle(ctx, aliasID, "AL02", "column")
}

// --- AL03: unaliased non-column SELECT expressions ---

func checkAL03Node(ctx *ASTContext, selID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if !sfaSelectOutputNamesMatter(a, selID) {
		return
	}

	if as := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs); as != sqlir.InvalidNode &&
		!strings.EqualFold(a.Payload(as), "as_mode=STRUCT") {
		return
	}

	listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return
	}

	cols := 0
	for c := a.Nodes[listID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) == googlesql.ASTNodeKindAstSelectColumn {
			cols++
		}
	}

	allowScalar := true
	if v, ok := ctx.RuleOptions("AL03").Bool("allow_scalar"); ok {
		allowScalar = v
	}

	if allowScalar && cols <= 1 {
		return
	}

	for c := a.Nodes[listID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstSelectColumn ||
			a.ChildByKind(c, googlesql.ASTNodeKindAstAlias) != sqlir.InvalidNode {
			continue
		}

		exprID := selectColExprNode(a, c)
		if exprID == sqlir.InvalidNode || sfaExprHasImplicitName(a, exprID) {
			continue
		}

		ctx.Report(Finding{
			Code:    "AL03",
			Span:    nodeSpan(a, c),
			Message: "expression without an alias produces an anonymous output column; add an explicit AS alias",
		})
	}
}

// sfaExprHasImplicitName reports whether GoogleSQL infers an output column name
// (or expands columns) for the select-list expression exprID.
func sfaExprHasImplicitName(a *sqlir.FlatAST, exprID uint32) bool {
	if a.Nodes[exprID].Flags&sqlir.FlagParenthesized != 0 {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstPathExpression,
		googlesql.ASTNodeKindAstIdentifier,
		googlesql.ASTNodeKindAstDotIdentifier,
		googlesql.ASTNodeKindAstDotGeneralizedField,
		googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstStarWithModifiers,
		googlesql.ASTNodeKindAstDotStar,
		googlesql.ASTNodeKindAstDotStarWithModifiers:
		return true
	default:
		return false
	}
}

// sfaSelectOutputNamesMatter reports whether the output column names of selID
// are observable: it excludes expression subqueries (scalar, ARRAY, EXISTS,
// IN), INSERT sources, GQL RETURN, non-leading positional set-operation
// branches, and (materialized) views with an explicit column list, whose
// column names GoogleSQL discards or replaces.
func sfaSelectOutputNamesMatter(a *sqlir.FlatAST, selID uint32) bool {
	cur := selID
	for {
		parent := a.Nodes[cur].Parent
		if parent == sqlir.InvalidNode {
			return true
		}

		switch a.Kind(parent) {
		case googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstPipeSelect,
			googlesql.ASTNodeKindAstPipeExtend,
			googlesql.ASTNodeKindAstPipeAggregate:
			cur = parent
		case googlesql.ASTNodeKindAstSetOperation:
			if !sfaIsLeadingSetOpInput(a, parent, cur) && !sfaSetOpMatchesByName(a, parent) {
				return false
			}

			cur = parent
		case googlesql.ASTNodeKindAstCreateViewStatement,
			googlesql.ASTNodeKindAstCreateMaterializedViewStatement:
			// A view column list names the outputs positionally.
			return a.ChildByKind(parent, googlesql.ASTNodeKindAstColumnWithOptionsList) == sqlir.InvalidNode
		case googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstInExpression,
			googlesql.ASTNodeKindAstInsertStatement,
			googlesql.ASTNodeKindAstPipeSetOperation,
			googlesql.ASTNodeKindAstGqlReturn,
			googlesql.ASTNodeKindAstWithExpression,
			googlesql.ASTNodeKindAstMatchRecognizeClause:
			return false
		default:
			return true
		}
	}
}

// sfaSetOpInputs returns the query-expression inputs of a SetOperation node.
func sfaSetOpInputs(a *sqlir.FlatAST, setOpID uint32) []uint32 {
	var out []uint32
	for c := a.Nodes[setOpID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstSetOperationMetadataList,
			googlesql.ASTNodeKindAstSetOperationMetadata,
			googlesql.ASTNodeKindAstHint,
			googlesql.ASTNodeKindAstLocation:
			continue
		default:
			out = append(out, c)
		}
	}

	return out
}

func sfaIsLeadingSetOpInput(a *sqlir.FlatAST, setOpID, child uint32) bool {
	inputs := sfaSetOpInputs(a, setOpID)

	return len(inputs) > 0 && inputs[0] == child
}

// sfaSetOpMatchesByName reports whether any operator of the set operation
// matches columns by name (BY NAME, CORRESPONDING).
func sfaSetOpMatchesByName(a *sqlir.FlatAST, setOpID uint32) bool {
	end := a.Nodes[setOpID].SubtreeEnd
	for c := a.Nodes[setOpID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstSetOperationMetadataList, googlesql.ASTNodeKindAstSetOperationMetadata:
			for i := c; i < a.Nodes[c].SubtreeEnd && i < end; i++ {
				if a.Kind(i) == googlesql.ASTNodeKindAstSetOperationColumnMatchMode {
					return true
				}
			}
		default:
		}
	}

	return false
}

// --- AL06: table alias length ---

func checkAL06Node(ctx *ASTContext, aliasID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	parent := a.Nodes[aliasID].Parent
	if parent == sqlir.InvalidNode ||
		(!sfaIsTableAliasParent(a.Kind(parent)) && a.Kind(parent) != googlesql.ASTNodeKindAstPipeAs) {
		return
	}

	opts := ctx.RuleOptions("AL06")
	minLen, hasMin := opts.Int("min_alias_length")
	maxLen, hasMax := opts.Int("max_alias_length")
	if (!hasMin || minLen <= 0) && (!hasMax || maxLen <= 0) {
		return
	}

	identID, name := sfaAliasIdent(a, aliasID)
	if identID == sqlir.InvalidNode || name == "" || sfaIsPlaceholderName(name) {
		return
	}

	n := utf8.RuneCountInString(name)
	switch {
	case hasMin && minLen > 0 && n < minLen:
		ctx.Report(Finding{
			Code:    "AL06",
			Span:    nodeSpan(a, identID),
			Message: fmt.Sprintf("table alias %q is %d characters; minimum is %d", name, n, minLen),
		})
	case hasMax && maxLen > 0 && n > maxLen:
		ctx.Report(Finding{
			Code:    "AL06",
			Span:    nodeSpan(a, identID),
			Message: fmt.Sprintf("table alias %q is %d characters; maximum is %d", name, n, maxLen),
		})
	default:
	}
}
