package rules

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// --- BQ01: forbid inline WITH(...) expressions ---

func checkBQ01Node(ctx *ASTContext, nodeID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	if forbid, ok := ctx.RuleOptions("BQ01").Bool("forbid_with_expressions"); ok && !forbid {
		return
	}

	ctx.Report(Finding{
		Code:    "BQ01",
		Span:    nodeSpan(ctx.FlatAST, nodeID),
		Message: "inline WITH(...) expression is forbidden by configuration; use a CTE or subquery",
	})
}

// --- CV01: not-equal operator style ---

// cv01DefaultStyle is c_style ("!="), the roadmap contract for CV01. SQLFluff
// defaults to "consistent", which can never flag a file with a single
// inequality and so makes opting into the rule a no-op for most queries;
// "consistent" remains available as an explicit option.
const cv01DefaultStyle = "c_style"

func checkCV01(ctx *LexicalContext) {
	if ctx == nil {
		return
	}

	style := cv01DefaultStyle
	if v, ok := ctx.RuleOptions("CV01").String("preferred_not_equal_style"); ok && v != "" {
		style = strings.ToLower(strings.TrimSpace(v))
	}

	want := ""
	switch style {
	case "c_style":
		want = "!="
	case "ansi":
		want = "<>"
	case "consistent":
	default:
		return
	}

	src := ctx.Source
	for i, tok := range ctx.Tokens {
		if tok.Mode != syntax.ModeSQL || tok.Kind != syntax.TokenOperator {
			continue
		}

		text := tok.Text(src)
		if text != "!=" && text != "<>" {
			continue
		}

		if text == "<>" && sfaPrevCodeTokenIsWord(ctx.Tokens, src, i, "STRUCT") {
			continue // STRUCT<> empty struct type, not an operator.
		}

		if want == "" {
			want = text

			continue
		}

		if text == want {
			continue
		}

		ctx.Report(Finding{
			Code:    "CV01",
			Span:    syntax.ByteSpan{Start: tok.Start, End: tok.End},
			Message: fmt.Sprintf("use %q instead of %q for inequality", want, text),
			Fixes: []FixSpec{{
				Description:   fmt.Sprintf("Replace %s with %s", text, want),
				Applicability: ApplicabilitySafe,
				Edits:         []EditSpec{{Start: tok.Start, End: tok.End, NewText: want}},
			}},
		})
	}
}

func sfaPrevCodeTokenIsWord(tokens []syntax.Token, src string, idx int, word string) bool {
	for j := idx - 1; j >= 0; j-- {
		if tokens[j].IsTrivia() {
			continue
		}

		return sfaIsSQLWord(tokens[j], src, word)
	}

	return false
}

// --- CV02: prefer COALESCE over standalone IFNULL ---

func checkCV02Node(ctx *ASTContext, callID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	ignoreChained := true
	if v, ok := ctx.RuleOptions("CV02").Bool("ignore_chained_ifnull"); ok {
		ignoreChained = v
	}

	flags := a.Nodes[callID].Flags
	if flags&sqlir.FlagDistinct != 0 || (ignoreChained && flags&sqlir.FlagChainedCall != 0) {
		return
	}

	fnPath := a.Nodes[callID].FirstChild
	if fnPath == sqlir.InvalidNode || a.Kind(fnPath) != googlesql.ASTNodeKindAstPathExpression {
		return
	}

	name, single := a.SinglePathPart(fnPath)
	if !single || !strings.EqualFold(name, "IFNULL") || a.IsQuoted(fnPath) {
		return
	}

	sp := nodeSpan(a, fnPath)
	ctx.Report(Finding{
		Code:    "CV02",
		Span:    nodeSpan(a, callID),
		Message: "use COALESCE instead of IFNULL",
		Fixes: []FixSpec{{
			Description:   "Replace IFNULL with COALESCE",
			Applicability: ApplicabilitySafe,
			Edits: []EditSpec{{
				Start:   sp.Start,
				End:     sp.End,
				NewText: formatter.FormatFunction("COALESCE", ctx.PrintOpts),
			}},
		}},
	})
}

// --- CV07: redundant brackets around a top-level query statement ---

func checkCV07Node(ctx *ASTContext, stmtID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	q := a.ChildByKind(stmtID, googlesql.ASTNodeKindAstQuery)
	if q == sqlir.InvalidNode || a.Nodes[q].Flags&sqlir.FlagParenthesized == 0 {
		return
	}

	start, end := int(a.Nodes[stmtID].Start), int(a.Nodes[stmtID].End)
	innerStart, innerEnd := int(a.Nodes[q].Start), int(a.Nodes[q].End)

	var edits []EditSpec
	for {
		open, okOpen := sfaFirstCodeToken(a.Tokens, start, innerStart)
		closeTok, okClose := sfaLastCodeToken(a.Tokens, innerEnd, end)
		if !okOpen || !okClose || !sfaIsSQLPunct(open, a.SQL, "(") || !sfaIsSQLPunct(closeTok, a.SQL, ")") {
			break
		}

		if m, ok := sfaMatchingParen(a.Tokens, a.SQL, open); !ok || m.Start != closeTok.Start {
			break
		}

		edits = append(edits,
			sfaDeleteTokenEdit(a.Tokens, a.SQL, open, true),
			sfaDeleteTokenEdit(a.Tokens, a.SQL, closeTok, false),
		)
		start, end = open.End, closeTok.Start
	}

	if len(edits) == 0 {
		return
	}

	ctx.Report(Finding{
		Code:    "CV07",
		Span:    nodeSpan(a, stmtID),
		Message: "redundant brackets around top-level query statement",
		Fixes: []FixSpec{{
			Description:   "Remove brackets around query statement",
			Applicability: ApplicabilitySafe,
			Edits:         edits,
		}},
	})
}

// sfaMatchingParen returns the token closing the "(" token open.
func sfaMatchingParen(tokens []syntax.Token, sql string, open syntax.Token) (syntax.Token, bool) {
	depth := 0
	for i := sfaTokenIndexFrom(tokens, open.Start); i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Mode != syntax.ModeSQL || tok.Kind != syntax.TokenPunct {
			continue
		}

		switch tok.Text(sql) {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return tok, true
			}
		default:
		}
	}

	return syntax.Token{}, false
}

// sfaDeleteTokenEdit deletes tok plus adjacent whitespace on its inner side
// (after an opening token, before a closing token), inserting a single space
// when deletion would glue two identifier characters together.
func sfaDeleteTokenEdit(tokens []syntax.Token, sql string, tok syntax.Token, opening bool) EditSpec {
	start, end := tok.Start, tok.End
	idx := sfaTokenIndexFrom(tokens, tok.Start)
	if opening {
		for i := idx + 1; i < len(tokens) && sfaIsBlank(tokens[i]); i++ {
			end = tokens[i].End
		}
	} else {
		for i := idx - 1; i >= 0 && sfaIsBlank(tokens[i]); i-- {
			// Stop before a newline that terminates a line comment so deleting
			// the closing token never merges following SQL into the comment.
			if tokens[i].Kind == syntax.TokenNewline && i > 0 && sfaIsLineComment(tokens[i-1], sql) {
				break
			}
			start = tokens[i].Start
		}
	}

	text := ""
	if start > 0 && end < len(sql) && sfaIsIdentByte(sql[start-1]) && sfaIsIdentByte(sql[end]) {
		text = " "
	}

	return EditSpec{Start: start, End: end, NewText: text}
}

func sfaIsLineComment(tok syntax.Token, sql string) bool {
	return tok.Kind == syntax.TokenComment && !strings.HasPrefix(tok.Text(sql), "/*")
}

func sfaIsBlank(tok syntax.Token) bool {
	return tok.Kind == syntax.TokenWhitespace || tok.Kind == syntax.TokenNewline
}

// --- CV08: prefer LEFT JOIN over RIGHT JOIN ---

func checkCV08Node(ctx *ASTContext, joinID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if !joinPayloadHasKind(strings.ReplaceAll(a.Payload(joinID), ", ", ","), "RIGHT") {
		return
	}

	span := nodeSpan(a, joinID)
	if loc := a.ChildByKind(joinID, googlesql.ASTNodeKindAstLocation); loc != sqlir.InvalidNode {
		span = nodeSpan(a, loc)
	}

	ctx.Report(Finding{
		Code:    "CV08",
		Span:    span,
		Message: "RIGHT JOIN; swap the join inputs and use LEFT JOIN",
	})
}

// --- CV09: blocked words and patterns ---

const maxRegexCacheEntries = 512

type boundedRegexCache struct {
	mu      sync.RWMutex
	entries map[string]*regexp.Regexp
	max     int
}

func newBoundedRegexCache(maxEntries int) *boundedRegexCache {
	return &boundedRegexCache{
		entries: make(map[string]*regexp.Regexp),
		max:     maxEntries,
	}
}

func (c *boundedRegexCache) getOrCompile(pattern string, onErr func() *regexp.Regexp) *regexp.Regexp {
	c.mu.RLock()
	if re, ok := c.entries[pattern]; ok {
		c.mu.RUnlock()

		return re
	}

	c.mu.RUnlock()

	re, err := regexp.Compile(pattern)
	if err != nil {
		if onErr != nil {
			re = onErr()
		} else {
			re = nil
		}
	}

	c.mu.Lock()
	if existing, ok := c.entries[pattern]; ok {
		c.mu.Unlock()

		return existing
	}

	if len(c.entries) >= c.max {
		clear(c.entries)
	}

	c.entries[pattern] = re
	c.mu.Unlock()

	return re
}

var sfaRegexCache = newBoundedRegexCache(maxRegexCacheEntries)

func sfaCompileRegex(pattern string) *regexp.Regexp {
	return sfaRegexCache.getOrCompile(pattern, nil)
}

func checkCV09(ctx *LexicalContext) {
	if ctx == nil {
		return
	}

	opts := ctx.RuleOptions("CV09")
	if len(opts) == 0 {
		return
	}

	words, _ := opts.Strings("blocked_words")
	blocked := make(map[string]string, len(words))
	for _, w := range words {
		if w = strings.TrimSpace(w); w != "" {
			blocked[strings.ToLower(w)] = w
		}
	}

	var regexes []*regexp.Regexp
	if s, ok := opts.String("blocked_regex"); ok && s != "" {
		if re := sfaCompileRegex(s); re != nil {
			regexes = append(regexes, re)
		}
	}

	if len(blocked) == 0 && len(regexes) == 0 {
		return
	}

	matchSource, _ := opts.Bool("match_source")
	src := ctx.Source
	for _, tok := range ctx.Tokens {
		sqlWord := tok.Mode == syntax.ModeSQL && (tok.Kind == syntax.TokenIdent || tok.Kind == syntax.TokenBacktickIdent)
		if !sqlWord && (!matchSource || tok.Kind != syntax.TokenJinjaIdent) {
			continue
		}

		raw := tok.Text(src)
		if msg := sfaBlockedMessage(raw, tok.Kind == syntax.TokenBacktickIdent, blocked, regexes); msg != "" {
			ctx.Report(Finding{
				Code:    "CV09",
				Span:    syntax.ByteSpan{Start: tok.Start, End: tok.End},
				Message: msg,
			})
		}
	}
}

func sfaBlockedMessage(raw string, quoted bool, blocked map[string]string, regexes []*regexp.Regexp) string {
	if len(blocked) > 0 {
		candidates := []string{raw}
		if quoted && len(raw) >= 2 {
			inner := raw[1 : len(raw)-1]
			candidates = append(candidates, inner)
			candidates = append(candidates, strings.Split(inner, ".")...)
		}

		for _, c := range candidates {
			if w, ok := blocked[strings.ToLower(c)]; ok {
				return fmt.Sprintf("use of blocked word %q", w)
			}
		}
	}

	for _, re := range regexes {
		if re.MatchString(raw) {
			return fmt.Sprintf("%q matches blocked pattern %q", raw, re.String())
		}
	}

	return ""
}

// --- CV12: join predicates written in WHERE over comma/CROSS joins ---

type sfaCondlessJoin struct {
	joinID  uint32
	rhs     uint32
	lhsSet  map[string]struct{}
	rhsSet  map[string]struct{}
	preds   []uint32
	nested  bool
	keyword syntax.ByteSpan
	kind    string
}

func checkCV12Node(ctx *ASTContext, selID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	from := a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause)
	if from == sqlir.InvalidNode {
		return
	}

	where, allowFix := sfaCV12WhereClause(a, selID)
	if where == sqlir.InvalidNode {
		return
	}

	var (
		joins    []*sfaCondlessJoin
		hasOuter bool
	)
	for c := a.Nodes[from].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		sfaCollectCondlessJoins(a, c, false, &joins, &hasOuter)
	}

	if len(joins) == 0 {
		return
	}

	conjuncts := sfaConjuncts(a, a.Nodes[where].FirstChild)
	var moved []uint32
	for _, cj := range conjuncts {
		q1, q2, ok := sfaEquiJoinQualifiers(a, cj)
		if !ok {
			continue
		}

		for _, j := range joins {
			if sfaCrosses(j, q1, q2) {
				j.preds = append(j.preds, cj)
				moved = append(moved, cj)

				break
			}
		}
	}

	if len(moved) == 0 {
		return
	}

	var fixes []FixSpec
	if allowFix && !hasOuter && !hasCommentInSpan(a.Tokens, int(a.Nodes[from].Start), int(a.Nodes[where].End)) {
		fixes = sfaBuildCV12Fix(ctx, a, where, conjuncts, moved, joins)
	}

	for i, cj := range moved {
		f := Finding{
			Code:    "CV12",
			Span:    nodeSpan(a, cj),
			Message: "join condition in WHERE; move it into an explicit JOIN ... ON clause",
		}
		if i == 0 {
			f.Fixes = fixes
		}

		ctx.Report(f)
	}
}

// sfaCV12WhereClause returns the WHERE clause filtering the FROM of nodeID:
// the Select's own WHERE (fixable), or for a pipe FROM query the WHERE of an
// immediately following "|> WHERE" stage (diagnostic only).
func sfaCV12WhereClause(a *sqlir.FlatAST, nodeID uint32) (uint32, bool) {
	if a.Kind(nodeID) == googlesql.ASTNodeKindAstSelect {
		return a.ChildByKind(nodeID, googlesql.ASTNodeKindAstWhereClause), true
	}

	next := a.Nodes[nodeID].NextSibling
	if next == sqlir.InvalidNode || a.Kind(next) != googlesql.ASTNodeKindAstPipeWhere {
		return sqlir.InvalidNode, false
	}

	return a.ChildByKind(next, googlesql.ASTNodeKindAstWhereClause), false
}

// sfaCollectCondlessJoins records comma, CROSS, and condition-less joins whose
// right input is a plain table or subquery (never UNNEST, TVF, or correlated
// array path), together with the aliases visible on each side.
func sfaCollectCondlessJoins(a *sqlir.FlatAST, item uint32, nested bool, out *[]*sfaCondlessJoin, hasOuter *bool) {
	switch a.Kind(item) {
	case googlesql.ASTNodeKindAstParenthesizedJoin:
		for c := a.Nodes[item].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			sfaCollectCondlessJoins(a, c, true, out, hasOuter)
		}

		return
	case googlesql.ASTNodeKindAstJoin:
	default:
		return
	}

	lhs := a.Nodes[item].FirstChild
	if lhs == sqlir.InvalidNode {
		return
	}

	sfaCollectCondlessJoins(a, lhs, nested, out, hasOuter)
	rhs := findJoinRHSNode(a, lhs)
	if rhs == sqlir.InvalidNode {
		return
	}

	sfaCollectCondlessJoins(a, rhs, true, out, hasOuter)

	payload := a.Payload(item)
	kind := ""
	for part := range strings.SplitSeq(payload, ", ") {
		switch part {
		case "COMMA", "CROSS", "INNER":
			kind = part
		case "LEFT":
			return
		case "RIGHT", "FULL":
			*hasOuter = true

			return
		default:
		}
	}

	if a.Nodes[item].Flags&sqlir.FlagNatural != 0 ||
		a.ChildByKind(item, googlesql.ASTNodeKindAstOnClause) != sqlir.InvalidNode ||
		a.ChildByKind(item, googlesql.ASTNodeKindAstUsingClause) != sqlir.InvalidNode {
		return
	}

	lhsSet := sfaSourceAliases(a, lhs)
	if !sfaIsPlainJoinRHS(a, rhs, lhsSet) {
		return
	}

	j := &sfaCondlessJoin{
		joinID: item,
		rhs:    rhs,
		lhsSet: lhsSet,
		rhsSet: sfaSourceAliases(a, rhs),
		nested: nested,
		kind:   kind,
	}
	if loc := a.ChildByKind(item, googlesql.ASTNodeKindAstLocation); loc != sqlir.InvalidNode {
		j.keyword = nodeSpan(a, loc)
	}

	*out = append(*out, j)
}

func sfaIsPlainJoinRHS(a *sqlir.FlatAST, rhs uint32, lhsSet map[string]struct{}) bool {
	switch a.Kind(rhs) {
	case googlesql.ASTNodeKindAstTablePathExpression:
		if isUnnestJoinRHS(a, rhs) {
			return false
		}

		parts := a.PathParts(a.ChildByKind(rhs, googlesql.ASTNodeKindAstPathExpression))
		if len(parts) == 0 {
			return false
		}

		if _, correlated := lhsSet[strings.ToLower(parts[0])]; correlated && len(parts) > 1 {
			return false
		}

		return true
	case googlesql.ASTNodeKindAstTableSubquery:
		return true
	default:
		return false
	}
}

// sfaSourceAliases returns the lowercased range-variable names exposed by a FROM item tree.
func sfaSourceAliases(a *sqlir.FlatAST, item uint32) map[string]struct{} {
	out := make(map[string]struct{}, 4)
	var walk func(n uint32)
	walk = func(n uint32) {
		switch a.Kind(n) {
		case googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin:
			for c := a.Nodes[n].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
				walk(c)
			}
		case googlesql.ASTNodeKindAstTablePathExpression,
			googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstTvf,
			googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
			googlesql.ASTNodeKindAstGraphTableQuery:
			name := extractNodeAlias(a, n)
			if name == "" && a.Kind(n) == googlesql.ASTNodeKindAstTablePathExpression {
				name = pathTail(a.PathParts(a.ChildByKind(n, googlesql.ASTNodeKindAstPathExpression)))
			}

			if name != "" {
				out[strings.ToLower(name)] = struct{}{}
			}
		default:
		}
	}
	walk(item)

	return out
}

// sfaConjuncts splits a boolean expression into its top-level AND operands.
func sfaConjuncts(a *sqlir.FlatAST, expr uint32) []uint32 {
	if expr == sqlir.InvalidNode {
		return nil
	}

	if a.Kind(expr) != googlesql.ASTNodeKindAstAndExpr || a.Nodes[expr].Flags&sqlir.FlagParenthesized != 0 {
		return []uint32{expr}
	}

	var out []uint32
	for c := a.Nodes[expr].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		out = append(out, c)
	}

	return out
}

// sfaEquiJoinQualifiers returns the two distinct table qualifiers of an
// equality between qualified column paths (a.x = b.y).
func sfaEquiJoinQualifiers(a *sqlir.FlatAST, expr uint32) (string, string, bool) {
	if a.Kind(expr) != googlesql.ASTNodeKindAstBinaryExpression || a.Payload(expr) != "=" {
		return "", "", false
	}

	lhs := a.Nodes[expr].FirstChild
	if lhs == sqlir.InvalidNode {
		return "", "", false
	}

	rhs := a.Nodes[lhs].NextSibling
	if rhs == sqlir.InvalidNode {
		return "", "", false
	}

	lp, rp := a.PathParts(lhs), a.PathParts(rhs)
	if len(lp) < 2 || len(rp) < 2 {
		return "", "", false
	}

	q1, q2 := strings.ToLower(lp[0]), strings.ToLower(rp[0])
	if q1 == q2 {
		return "", "", false
	}

	return q1, q2, true
}

func sfaCrosses(j *sfaCondlessJoin, q1, q2 string) bool {
	_, l1 := j.lhsSet[q1]
	_, r1 := j.rhsSet[q1]
	_, l2 := j.lhsSet[q2]
	_, r2 := j.rhsSet[q2]

	return (l1 && r2) || (r1 && l2)
}

// sfaBuildCV12Fix rewrites every condition-less join that owns moved
// predicates into INNER JOIN ... ON and drops those predicates from WHERE.
func sfaBuildCV12Fix(
	ctx *ASTContext,
	a *sqlir.FlatAST,
	where uint32,
	conjuncts, moved []uint32,
	joins []*sfaCondlessJoin,
) []FixSpec {
	var edits []EditSpec
	var sourceSpans []syntax.ByteSpan
	for _, j := range joins {
		if len(j.preds) == 0 {
			continue
		}

		if j.nested || j.keyword.End <= j.keyword.Start {
			return nil
		}

		edits = append(edits, sfaCV12JoinEdits(ctx, a, j)...)
		for _, p := range j.preds {
			s, e := expandParenSpan(a, p, int(a.Nodes[p].Start), int(a.Nodes[p].End))
			sourceSpans = append(sourceSpans, syntax.ByteSpan{Start: s, End: e})
		}
	}

	for _, c := range conjuncts {
		if !slices.Contains(moved, c) {
			s, e := expandParenSpan(a, c, int(a.Nodes[c].Start), int(a.Nodes[c].End))
			sourceSpans = append(sourceSpans, syntax.ByteSpan{Start: s, End: e})
		}
	}

	edits = append(edits, sfaCV12WhereEdit(ctx, a, where, conjuncts, moved))

	return []FixSpec{{
		Description:   "Move join conditions from WHERE into INNER JOIN ... ON",
		Applicability: ApplicabilityUnsafe,
		Edits:         sfaMergeTouchingEdits(edits),
		SourceSpans:   sourceSpans,
	}}
}

// sfaCV12JoinEdits turns one comma/CROSS/bare join into INNER JOIN ... ON preds.
func sfaCV12JoinEdits(ctx *ASTContext, a *sqlir.FlatAST, j *sfaCondlessJoin) []EditSpec {
	sql := a.SQL
	innerJoin := formatter.FormatKeyword("INNER JOIN", ctx.PrintOpts)
	and := formatter.FormatKeyword("AND", ctx.PrintOpts)

	var edits []EditSpec
	switch j.kind {
	case "COMMA":
		text := innerJoin
		if j.keyword.Start > 0 && !sfaIsSpaceByte(sql[j.keyword.Start-1]) {
			text = " " + text
		}

		if j.keyword.End < len(sql) && !sfaIsSpaceByte(sql[j.keyword.End]) {
			text += " "
		}

		edits = append(edits, EditSpec{Start: j.keyword.Start, End: j.keyword.End, NewText: text})
	case "CROSS":
		edits = append(edits, EditSpec{Start: j.keyword.Start, End: j.keyword.End, NewText: innerJoin})
	default:
	}

	texts := make([]string, 0, len(j.preds))
	for _, p := range j.preds {
		texts = append(texts, sfaParenExprText(a, p))
	}

	rhsEnd := int(a.Nodes[j.rhs].End)

	return append(edits, EditSpec{
		Start:   rhsEnd,
		End:     rhsEnd,
		NewText: " " + formatter.FormatKeyword("ON", ctx.PrintOpts) + " " + strings.Join(texts, " "+and+" "),
	})
}

// sfaCV12WhereEdit rewrites WHERE to its remaining conjuncts, or deletes the
// clause (and the blanks before it) when every conjunct moved into ON.
func sfaCV12WhereEdit(ctx *ASTContext, a *sqlir.FlatAST, where uint32, conjuncts, moved []uint32) EditSpec {
	var remaining []string
	for _, c := range conjuncts {
		if !slices.Contains(moved, c) {
			remaining = append(remaining, sfaParenExprText(a, c))
		}
	}

	if len(remaining) == 0 {
		start := int(a.Nodes[where].Start)
		for start > 0 && sfaIsSpaceByte(a.SQL[start-1]) {
			start--
		}

		return EditSpec{Start: start, End: int(a.Nodes[where].End), NewText: ""}
	}

	whereExpr := a.Nodes[where].FirstChild
	s, e := expandParenSpan(a, whereExpr, int(a.Nodes[whereExpr].Start), int(a.Nodes[whereExpr].End))
	and := formatter.FormatKeyword("AND", ctx.PrintOpts)

	return EditSpec{Start: s, End: e, NewText: strings.Join(remaining, " "+and+" ")}
}

// sfaMergeTouchingEdits sorts edits and fuses an insertion with an edit that
// starts at the same offset, so one fix never carries edits the fixer would
// treat as overlapping.
func sfaMergeTouchingEdits(edits []EditSpec) []EditSpec {
	sorted := slices.Clone(edits)
	slices.SortStableFunc(sorted, func(x, y EditSpec) int {
		if x.Start != y.Start {
			return x.Start - y.Start
		}

		return x.End - y.End
	})

	out := sorted[:0]
	for _, e := range sorted {
		if n := len(out); n > 0 {
			prev := &out[n-1]
			if e.Start == prev.End && (prev.Start == prev.End || e.Start == e.End) {
				prev.End = e.End
				prev.NewText += e.NewText

				continue
			}
		}

		out = append(out, e)
	}

	return out
}

func sfaParenExprText(a *sqlir.FlatAST, id uint32) string {
	s, e := expandParenSpan(a, id, int(a.Nodes[id].Start), int(a.Nodes[id].End))

	return a.SQL[s:e]
}

func sfaIsSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// --- CV13: final query must be SELECT * FROM <last CTE> ---

func checkCV13Node(ctx *ASTContext, stmtID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	q := a.ChildByKind(stmtID, googlesql.ASTNodeKindAstQuery)
	if q == sqlir.InvalidNode {
		return
	}

	with := a.ChildByKind(q, googlesql.ASTNodeKindAstWithClause)
	if with == sqlir.InvalidNode {
		return
	}

	lastCTE := sfaLastCTEName(a, with)
	expr, extras := sfaFinalQueryExpr(a, q)
	if lastCTE == "" || expr == sqlir.InvalidNode {
		return
	}

	if !extras && sfaIsSelectStarFrom(a, expr, lastCTE) {
		return
	}

	ctx.Report(Finding{
		Code:    "CV13",
		Span:    nodeSpan(a, expr),
		Message: fmt.Sprintf("final query of a WITH statement should be SELECT * FROM %s (the last CTE)", lastCTE), //nolint:unqueryvet // diagnostic text, not a query
	})
}

// sfaLastCTEName returns the name of the last CTE defined by a WITH clause.
func sfaLastCTEName(a *sqlir.FlatAST, with uint32) string {
	last := ""
	end := a.Nodes[with].SubtreeEnd
	for i := with + 1; i < end; {
		if a.Kind(i) != googlesql.ASTNodeKindAstAliasedQuery {
			i++

			continue
		}

		if id := a.ChildByKind(i, googlesql.ASTNodeKindAstIdentifier); id != sqlir.InvalidNode {
			last = identValue(a, id)
		}

		i = a.Nodes[i].SubtreeEnd
	}

	return last
}

// sfaFinalQueryExpr returns the query expression following a WITH clause and
// whether the query carries anything else (ORDER BY, LIMIT, pipe stages).
func sfaFinalQueryExpr(a *sqlir.FlatAST, q uint32) (expr uint32, extras bool) {
	expr = sqlir.InvalidNode
	for c := a.Nodes[q].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstWithClause:
		case googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstFromQuery,
			googlesql.ASTNodeKindAstSetOperation, googlesql.ASTNodeKindAstQuery:
			if expr != sqlir.InvalidNode {
				extras = true
			} else {
				expr = c
			}
		default:
			extras = true
		}
	}

	return expr, extras
}

// sfaIsSelectStarFrom reports whether expr is exactly SELECT * FROM name (or
// the pipe form FROM name) with no other clauses.
func sfaIsSelectStarFrom(a *sqlir.FlatAST, expr uint32, name string) bool {
	from := sqlir.InvalidNode
	switch a.Kind(expr) {
	case googlesql.ASTNodeKindAstFromQuery:
		from = a.ChildByKind(expr, googlesql.ASTNodeKindAstFromClause)
	case googlesql.ASTNodeKindAstSelect:
		from = sfaSelectStarOnlyFrom(a, expr)
	default:
	}

	return from != sqlir.InvalidNode && sfaIsBareTableRef(a, from, name)
}

// sfaSelectStarOnlyFrom returns the FROM clause of a non-DISTINCT
// "SELECT * FROM ..." with no other clauses, or InvalidNode.
func sfaSelectStarOnlyFrom(a *sqlir.FlatAST, sel uint32) uint32 {
	if a.Nodes[sel].Flags&sqlir.FlagDistinct != 0 {
		return sqlir.InvalidNode
	}

	listID, from := sqlir.InvalidNode, sqlir.InvalidNode
	for c := a.Nodes[sel].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstSelectList:
			listID = c
		case googlesql.ASTNodeKindAstFromClause:
			from = c
		default:
			return sqlir.InvalidNode
		}
	}

	if listID == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	col := a.Nodes[listID].FirstChild
	if col == sqlir.InvalidNode || a.Nodes[col].NextSibling != sqlir.InvalidNode ||
		a.Kind(selectColExprNode(a, col)) != googlesql.ASTNodeKindAstStar {
		return sqlir.InvalidNode
	}

	return from
}

// sfaIsBareTableRef reports whether a FROM clause reads exactly the
// single-part table name (optionally aliased) and nothing else.
func sfaIsBareTableRef(a *sqlir.FlatAST, from uint32, name string) bool {
	src := a.Nodes[from].FirstChild
	if src == sqlir.InvalidNode || a.Nodes[src].NextSibling != sqlir.InvalidNode ||
		a.Kind(src) != googlesql.ASTNodeKindAstTablePathExpression {
		return false
	}

	for c := a.Nodes[src].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if k := a.Kind(c); k != googlesql.ASTNodeKindAstPathExpression && k != googlesql.ASTNodeKindAstAlias {
			return false
		}
	}

	parts := a.PathParts(a.ChildByKind(src, googlesql.ASTNodeKindAstPathExpression))

	return len(parts) == 1 && strings.EqualFold(parts[0], name)
}
