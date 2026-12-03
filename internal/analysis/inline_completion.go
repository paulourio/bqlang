package analysis

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
)

// InlineSuggestion is ghost text to insert at the cursor. The first
// suggestion of a list is the one an editor shows; the rest are alternatives
// the user can cycle through.
type InlineSuggestion struct {
	Text string
}

// InlineComplete returns ghost text for the cursor at pos in the open
// document uri. A wrong suggestion costs the user more than none, so it
// returns nothing unless the token stream, the catalog cache or the lint
// configuration determines the text, and it never waits on the network.
// Suggestions appear only at the end of a line.
//
// It suggests, in order of preference: a partition filter after
// FROM <table> on a partitioned table, the column lists and join columns
// the catalog determines (see inline_boilerplate.go), the one CTE the
// final query's FROM has not read yet, the rest of a word that only one
// completion item starts with (see inline_prefix.go), the closer of an
// open Jinja block, script block or CASE, and the closing bracket after a
// complete operand.
func (e *Engine) InlineComplete(ctx context.Context, uri string, pos syntax.Position) ([]InlineSuggestion, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	snap, err := e.Snapshot(uri)
	if err != nil {
		return nil, err
	}

	return snap.InlineComplete(ctx, pos)
}

// InlineComplete returns ghost text for the cursor at pos in this snapshot.
func (s *Snapshot) InlineComplete(ctx context.Context, pos syntax.Position) ([]InlineSuggestion, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !s.valid() {
		return nil, ErrDocumentNotOpen
	}

	e := s.engine
	snap := s.snap

	off := snap.LineIndex.ByteOffset(pos)
	if off < 0 || off > len(snap.Text) || !restOfLineBlank(snap.Text, off) ||
		isRawOrCommentCursor(snap.Tokens, off) || isStringOrUnclosedCursor(snap.Tokens, off) {
		return nil, nil
	}

	if inJinja, _ := cursorJinjaMode(snap.Tokens, off); inJinja {
		return nil, nil
	}

	if s := jinjaCloser(snap, off); s != nil {
		return s, nil
	}

	st := inlineStatementAt(snap, off)
	if len(st.before) == 0 || st.continues {
		return nil, nil
	}

	if s := partitionFilterSuggestions(snap, st, off); s != nil {
		return s, nil
	}

	if s := boilerplateSuggestions(snap, st, off); s != nil {
		return s, nil
	}

	if s := e.groupBySuggestions(snap, st, off); s != nil {
		return s, nil
	}

	if s := unreferencedCTESuggestion(snap, st, off); s != nil {
		return s, nil
	}

	if sugg := s.uniquePrefixSuggestion(ctx, pos, off); sugg != nil {
		return sugg, nil
	}

	return closerSuggestions(snap, st, off), nil
}

// inlineStatement is the statement around the cursor, as non-trivia SQL
// tokens before the cursor.
type inlineStatement struct {
	before []syntax.Token
	// continues reports SQL tokens after the cursor in the same statement,
	// other than its semicolon: the cursor is in the middle of a statement.
	continues bool
}

func inlineStatementAt(snap *DocumentSnapshot, off int) inlineStatement {
	start, end := 0, len(snap.Text)
	// The last statement that starts at or before off; bounds are sorted.
	bounds := statementBounds(snap)
	i, _ := slices.BinarySearchFunc(bounds, off+1, func(b [2]int, t int) int { return cmp.Compare(b[0], t) })
	if i > 0 {
		start, end = bounds[i-1][0], bounds[i-1][1]
	}

	if end < off && strings.TrimSpace(snap.Text[end:off]) != "" {
		// A semicolon or other text ends the statement before the cursor:
		// a new one has not started yet. Whitespace alone keeps the cursor
		// in the statement it follows.
		return inlineStatement{}
	}

	tokIdx, _ := slices.BinarySearchFunc(snap.Tokens, start+1, func(t syntax.Token, target int) int {
		return cmp.Compare(t.End, target)
	})
	stop := max(off, end)

	var st inlineStatement
	for _, t := range snap.Tokens[tokIdx:] {
		if t.Start >= stop {
			break
		}
		if t.IsTrivia() || t.IsJinja() {
			continue
		}

		switch {
		case t.End <= off:
			st.before = append(st.before, t)
		case t.Start >= off && t.Start < end && t.Text(snap.Text) != ";":
			st.continues = true
			return st
		}
	}

	return st
}

func restOfLineBlank(src string, off int) bool {
	for i := off; i < len(src) && src[i] != '\n'; i++ {
		if src[i] != ' ' && src[i] != '\t' && src[i] != '\r' {
			return false
		}
	}

	return true
}

// lineBlankBefore reports whether the cursor's line holds only whitespace
// before the cursor.
func lineBlankBefore(src string, off int) bool {
	for i := off - 1; i >= 0 && src[i] != '\n'; i-- {
		if src[i] != ' ' && src[i] != '\t' {
			return false
		}
	}

	return true
}

func spaceBefore(src string, off int) bool {
	return off > 0 && (src[off-1] == ' ' || src[off-1] == '\t' || src[off-1] == '\n')
}

func isStringLiteralToken(tok syntax.Token) bool {
	return tok.Kind == syntax.TokenString ||
		tok.Kind == syntax.TokenBytes ||
		tok.Kind == syntax.TokenJinjaString
}

// isStringOrUnclosedCursor reports whether off lies inside a string/bytes
// literal or inside/at the end of an unclosed token.
func isStringOrUnclosedCursor(tokens []syntax.Token, off int) bool {
	if tokAt, _, hasAt := syntax.TokenAt(tokens, off); hasAt {
		if tokAt.Unclosed || (isStringLiteralToken(tokAt) && tokAt.Start < off) {
			return true
		}
	}

	if tokPrev, hasPrev := tokenAtPrev(tokens, off); hasPrev {
		if tokPrev.Unclosed || (isStringLiteralToken(tokPrev) && off < tokPrev.End) {
			return true
		}
	}

	return false
}

// --- Closers ---

// blockKeywords maps an opener to the text that closes it.
var blockClosers = map[string]string{
	"BEGIN":  "END;",
	"IF":     "END IF;",
	"LOOP":   "END LOOP;",
	"WHILE":  "END WHILE;",
	"FOR":    "END FOR;",
	"REPEAT": "END REPEAT;",
}

// scriptOpenerAfter lists the tokens after which IF, FOR, WHILE, LOOP and
// REPEAT start a script statement rather than an expression or a clause.
var scriptOpenerAfter = map[string]bool{";": true, "BEGIN": true, "THEN": true, "ELSE": true, "DO": true, "LOOP": true, "REPEAT": true}

type openBlock struct {
	kind string
	// body counts the semicolons after the opener: completed statements.
	body int
	// hasElse marks a CASE whose ELSE branch has started.
	hasElse bool
	// subquery marks a bracket that holds SELECT, FROM or WITH.
	subquery bool
	// cond is the index of the first token of a condition that awaits its
	// THEN (CASE WHEN, IF, ELSEIF) or DO (WHILE), or -1. simple marks a
	// CASE <value> WHEN, whose WHEN takes a value rather than a condition.
	cond   int
	simple bool
}

// openBlocks returns the blocks and brackets still open at the end of toks,
// innermost last.
func openBlocks(src string, toks []syntax.Token) []openBlock {
	b := &blockScan{src: src, toks: toks}
	for i := range toks {
		if !b.stepPunct(i) {
			b.stepKeyword(i)
		}
	}

	return b.stack
}

type blockScan struct {
	src   string
	toks  []syntax.Token
	stack []openBlock
}

func (b *blockScan) word(i int) string {
	if i < 0 || i >= len(b.toks) {
		return ""
	}

	return strings.ToUpper(b.toks[i].Text(b.src))
}

func (b *blockScan) top(kind string) *openBlock {
	if n := len(b.stack); n > 0 && b.stack[n-1].kind == kind {
		return &b.stack[n-1]
	}

	return nil
}

// pop closes the innermost open block of one of kinds.
// stepCondition tracks the condition a block awaits: WHEN and ELSEIF start
// one, THEN and DO end it. It reports whether word was one of them.
func (b *blockScan) stepCondition(word string, i int) bool {
	switch word {
	case "WHEN", "ELSEIF":
		if c := b.topOf("CASE", "IF"); c != nil {
			c.cond = i + 1
		}
	case "THEN", "DO":
		if c := b.topOf("CASE", "IF", "WHILE"); c != nil {
			c.cond = -1
		}
	default:
		return false
	}

	return true
}

// topOf returns the innermost open block when it is of one of kinds.
func (b *blockScan) topOf(kinds ...string) *openBlock {
	if n := len(b.stack); n > 0 && slices.Contains(kinds, b.stack[n-1].kind) {
		return &b.stack[n-1]
	}

	return nil
}

func (b *blockScan) pop(kinds ...string) {
	for i, blk := range slices.Backward(b.stack) {
		if slices.Contains(kinds, blk.kind) {
			b.stack = b.stack[:i]

			return
		}
	}
}

// stepPunct handles brackets and semicolons, reporting whether toks[i] was
// one.
func (b *blockScan) stepPunct(i int) bool {
	switch b.word(i) {
	case "(", "[":
		b.stack = append(b.stack, openBlock{kind: b.word(i), cond: -1})
	case ")":
		b.pop("(")
	case "]":
		b.pop("[")
	case ";":
		for j := range b.stack {
			b.stack[j].body++
		}
	default:
		return false
	}

	return true
}

func (b *blockScan) stepKeyword(i int) {
	word, prev := b.word(i), b.word(i-1)
	startsStatement := i == 0 || scriptOpenerAfter[prev]

	switch {
	case word == "CASE":
		b.stack = append(b.stack, openBlock{kind: "CASE", cond: -1, simple: b.word(i+1) != "WHEN"})
	case b.stepCondition(word, i):
	case word == "ELSE":
		if c := b.top("CASE"); c != nil {
			c.hasElse = true
		}
	case word == "SELECT" || word == "FROM" || word == "WITH":
		if p := b.top("("); p != nil {
			p.subquery = true
		}
	case word == "BEGIN" && b.word(i+1) != "TRANSACTION":
		b.stack = append(b.stack, openBlock{kind: "BEGIN"})
	case word == "END":
		switch next := b.word(i + 1); next {
		case "IF", "LOOP", "WHILE", "FOR", "REPEAT":
			b.pop(next)
		default:
			b.pop("CASE", "BEGIN")
		}
	case prev == "END":
		// The second word of END IF and its siblings.
	case (word == "IF" && b.word(i+1) != "(" || word == "WHILE") && startsStatement:
		b.stack = append(b.stack, openBlock{kind: word, cond: i + 1})
	case (word == "LOOP" || word == "REPEAT" || word == "FOR") && startsStatement:
		b.stack = append(b.stack, openBlock{kind: word, cond: -1})
	default:
	}
}

// operandEnd reports whether tok can end an expression: a name, a literal,
// or a closing bracket. Keywords that expect more do not.
func operandEnd(src string, toks []syntax.Token, i int) bool {
	t := toks[i]
	if t.Unclosed {
		return false
	}

	switch t.Kind {
	case syntax.TokenNumber, syntax.TokenString, syntax.TokenBytes, syntax.TokenBacktickIdent,
		syntax.TokenParam, syntax.TokenSysVar:
		return true
	case syntax.TokenIdent:
		return !continuationKeywords[strings.ToUpper(t.Text(src))]
	case syntax.TokenPunct:
		text := t.Text(src)

		return text == ")" || text == "]"
	case syntax.TokenOperator:
		return t.Text(src) == "*" && i > 0 && toks[i-1].Text(src) == "("
	default:
		return false
	}
}

// continuationKeywords cannot end an expression or a clause.
var continuationKeywords = map[string]bool{
	"SELECT": true, "FROM": true, "WHERE": true, "AND": true, "OR": true, "NOT": true, "ON": true, "AS": true,
	"IN": true, "IS": true, "BY": true, "WHEN": true, "THEN": true, "ELSE": true, "CASE": true, "JOIN": true,
	"INNER": true, "LEFT": true, "RIGHT": true, "FULL": true, "CROSS": true, "OUTER": true, "USING": true,
	"GROUP": true, "ORDER": true, "HAVING": true, "QUALIFY": true, "LIMIT": true, "OFFSET": true,
	"UNION": true, "INTERSECT": true, "EXCEPT": true, "ALL": true, "DISTINCT": true, "LIKE": true,
	"BETWEEN": true, "OVER": true, "PARTITION": true, "WINDOW": true, "WITH": true, "INTERVAL": true,
	"CAST": true, "SET": true, "INTO": true, "VALUES": true, "UPDATE": true, "DELETE": true, "INSERT": true,
	"MERGE": true, "TABLE": true, "DECLARE": true, "DEFAULT": true, "BEGIN": true, "END": true, "IF": true,
	"RETURN": true, "RETURNS": true, "EXISTS": true, "UNNEST": true, "ESCAPE": true, "AT": true,
}

func closerSuggestions(snap *DocumentSnapshot, st inlineStatement, off int) []InlineSuggestion {
	stack := openBlocks(snap.Text, st.before)
	if len(stack) == 0 {
		return nil
	}

	top := stack[len(stack)-1]
	last := len(st.before) - 1
	lastText := st.before[last].Text(snap.Text)
	opts := snap.PrintOptions

	if top.cond >= 0 && top.cond <= last && spaceBefore(snap.Text, off) &&
		conditionComplete(snap.Text, st.before[top.cond:], top.simple) {
		kw := "THEN"
		if top.kind == "WHILE" {
			kw = "DO"
		}

		return []InlineSuggestion{{Text: formatter.FormatKeyword(kw, opts)}}
	}

	switch top.kind {
	case "(", "[":
		if top.subquery || !operandEnd(snap.Text, st.before, last) {
			return nil
		}

		closing := ")"
		if top.kind == "[" {
			closing = "]"
		}

		return []InlineSuggestion{{Text: closing}}
	case "CASE":
		// After ELSE <value> the only continuation is END; after THEN, more
		// WHEN branches may follow.
		if !top.hasElse || !spaceBefore(snap.Text, off) || !operandEnd(snap.Text, st.before, last) ||
			strings.EqualFold(lastText, "ELSE") {
			return nil
		}

		return []InlineSuggestion{{Text: formatter.FormatKeyword("END", opts)}}
	default:
		closer, ok := blockClosers[top.kind]
		if !ok || top.body == 0 || lastText != ";" || !lineBlankBefore(snap.Text, off) {
			return nil
		}

		return []InlineSuggestion{{Text: formatKeywords(closer, opts)}}
	}
}

// comparisonOperators make a condition a predicate.
var comparisonOperators = map[string]bool{"=": true, "!=": true, "<>": true, "<": true, ">": true, "<=": true, ">=": true}

// conditionComplete reports whether toks can be a whole condition: it ends
// with an operand, closes its brackets, and holds a comparison or a
// predicate (IS, IN, LIKE, EXISTS, BETWEEN ... AND) at its top level, or is
// TRUE or FALSE. A bare name or call is not enough, since WHEN x usually
// goes on as WHEN x = 1; the value of a simple CASE needs only to end.
func conditionComplete(src string, toks []syntax.Token, simple bool) bool {
	if len(toks) == 0 || !operandEnd(src, toks, len(toks)-1) || openBracketsAt(src, toks) != 0 {
		return false
	}

	if simple {
		return true
	}

	if len(toks) == 1 {
		w := strings.ToUpper(toks[0].Text(src))

		return w == "TRUE" || w == "FALSE"
	}

	depth := 0
	predicate, between := false, false
	for _, t := range toks {
		txt := t.Text(src)
		switch txt {
		case "(", "[":
			depth++
			continue
		case ")", "]":
			depth--
			continue
		}
		if depth != 0 {
			continue
		}

		w := strings.ToUpper(txt)
		switch {
		case t.Kind == syntax.TokenOperator && comparisonOperators[w]:
			predicate = true
		case w == "IS" || w == "IN" || w == "LIKE" || w == "EXISTS":
			predicate = true
		case w == "BETWEEN":
			between = true
		case w == "AND" && between:
			between, predicate = false, true
		}
	}

	return predicate && !between
}

// formatKeywords applies the keyword case to a closer such as "END IF;".
func formatKeywords(text string, opts *formatter.PrintOptions) string {
	body, semi := strings.CutSuffix(text, ";")
	out := formatter.FormatKeyword(body, opts)

	if semi {
		out += ";"
	}

	return out
}

// jinjaCloser suggests the end tag of the innermost open Jinja block on a
// blank line inside its body.
func jinjaCloser(snap *DocumentSnapshot, off int) []InlineSuggestion {
	if !lineBlankBefore(snap.Text, off) {
		return nil
	}

	type open struct {
		tag  string
		line int
	}

	var stack []open

	for i, t := range snap.Tokens {
		if t.Start >= off {
			break
		}

		if t.Kind != syntax.TokenJinjaTagKeyword || i == 0 {
			continue
		}

		switch tag := strings.ToLower(t.Text(snap.Text)); tag {
		case "if", "for", "macro":
			stack = append(stack, open{tag: tag, line: strings.Count(snap.Text[:t.Start], "\n")})
		case "endif", "endfor", "endmacro":
			for j, o := range slices.Backward(stack) {
				if "end"+o.tag == tag {
					stack = stack[:j]

					break
				}
			}
		default:
		}
	}

	if len(stack) == 0 {
		return nil
	}

	top := stack[len(stack)-1]
	if curLine := strings.Count(snap.Text[:off], "\n"); curLine <= top.line+1 {
		// The body has no line yet.
		return nil
	}

	return []InlineSuggestion{{Text: "{% end" + top.tag + " %}"}}
}

// --- Partition filters ---

// partitionFilterSuggestions suggests filters on the current UTC day for
// the partitioned tables a query reads: WHERE ... at the end of its FROM
// clause, or AND ... at the end of a WHERE condition that filters some of
// them on no partition column. Only the forms checked against BigQuery to
// read exactly the partitions they name are suggested, so a partition
// filter never costs more than it says. Tables that require a partition
// filter come first.
func partitionFilterSuggestions(snap *DocumentSnapshot, st inlineStatement, off int) []InlineSuggestion {
	if !spaceBefore(snap.Text, off) || snap.Store == nil {
		return nil
	}

	r := inlineToks{src: snap.Text, toks: st.before}

	scope, ok := partitionFilterScope(r)
	if !ok {
		return nil
	}

	var tables []inlineTable
	for _, it := range scope.items {
		if statementDefinesCTE(snap.Text, st.before, it.parts) {
			continue
		}

		if t, ok := cachedTable(snap, it.parts, it.alias); ok && t.meta.TimePartitioning != nil && !scope.filters(t.meta) {
			tables = append(tables, t)
		}
	}

	slices.SortStableFunc(tables, func(a, b inlineTable) int {
		return boolRank(b.meta.RequirePartitionFilter) - boolRank(a.meta.RequirePartitionFilter)
	})

	preds := combinedPartitionPredicates(snap, tables, len(scope.items) > 1)
	if len(preds) == 0 {
		return nil
	}

	lead := formatter.FormatKeyword("WHERE", snap.PrintOptions) + " "
	switch {
	case scope.where >= 0:
		lead = formatter.FormatKeyword("AND", snap.PrintOptions) + " "
	case scope.from == 0:
		// A query that starts with FROM is pipe syntax.
		lead = "|> " + lead
	}

	out := make([]InlineSuggestion, len(preds))
	for i, p := range preds {
		out[i] = InlineSuggestion{Text: lead + p}
	}

	return out
}

func boolRank(b bool) int {
	if b {
		return 1
	}

	return 0
}

// combinedPartitionPredicates returns the k-th filter of every table joined
// by AND, for each k up to the most any table has; a table with fewer
// filters repeats its last. With several FROM items, columns are qualified
// by alias or table name.
func combinedPartitionPredicates(snap *DocumentSnapshot, tables []inlineTable, qualify bool) []string {
	zone := partitionZoneUTC(snap)

	var per [][]string

	most := 0
	for _, t := range tables {
		qual := ""
		if qualify || t.qual != t.parts[len(t.parts)-1] {
			qual = t.qual
		}

		preds := partitionPredicates(t.meta, qual, zone, snap.PrintOptions)
		if len(preds) == 0 {
			continue
		}

		per = append(per, preds)
		most = max(most, len(preds))
	}

	out := make([]string, most)
	for k := range most {
		parts := make([]string, len(per))
		for i, preds := range per {
			parts[i] = preds[min(k, len(preds)-1)]
		}

		out[k] = strings.Join(parts, " "+formatter.FormatKeyword("AND", snap.PrintOptions)+" ")
	}

	return out
}

// partitionScope is the FROM clause the cursor ends, or the WHERE
// condition after it.
type partitionScope struct {
	from  int // index of FROM
	where int // index of WHERE, or -1 at the end of the FROM clause
	items []fromItem
	r     inlineToks
	end   int
}

type fromItem struct {
	parts []string
	alias string
}

// filters reports whether the WHERE condition already names the table's
// partition column, or its ingestion-time pseudo-column.
func (s partitionScope) filters(meta *catalog.TableMeta) bool {
	if s.where < 0 {
		return false
	}

	names := []string{"_PARTITIONDATE", "_PARTITIONTIME"}
	if f := meta.TimePartitioning.Field; f != "" {
		names = []string{f}
	}

	for i := s.where + 1; i < s.end; i++ {
		for _, n := range names {
			if strings.EqualFold(strings.Trim(s.r.text(i), "`"), n) {
				return true
			}
		}
	}

	return false
}

// partitionFilterScope finds the last top-level FROM of the statement and
// checks that the cursor ends its clause, or ends a WHERE condition right
// after it, with a complete operand.
func partitionFilterScope(r inlineToks) (partitionScope, bool) {
	n := len(r.toks)
	if n < 2 || openBracketsAt(r.src, r.toks) != 0 || !operandEnd(r.src, r.toks, n-1) {
		return partitionScope{}, false
	}

	from := lastTopLevelWord(r, "FROM")
	if from < 0 {
		return partitionScope{}, false
	}

	where, ok := whereAfterFrom(r, from)
	if !ok {
		return partitionScope{}, false
	}

	clauseEnd := n
	if where >= 0 {
		clauseEnd = where
	}

	items, ok := fromClauseItems(r, from, clauseEnd)
	if !ok || !lastJoinHasCondition(r, from, clauseEnd) {
		return partitionScope{}, false
	}

	return partitionScope{from: from, where: where, items: items, r: r, end: n}, true
}

// lastTopLevelWord returns the index of the last word outside brackets, or
// -1.
func lastTopLevelWord(r inlineToks, word string) int {
	depth := 0
	last := -1
	for i := range r.toks {
		txt := r.text(i)
		switch txt {
		case "(", "[":
			depth++
		case ")", "]":
			depth--
		default:
			if depth == 0 && strings.EqualFold(txt, word) {
				last = i
			}
		}
	}

	return last
}

// whereAfterFrom returns the index of the one top-level WHERE after FROM,
// or -1 for none. It reports false when another clause, a second WHERE or
// a pipe operator follows the FROM clause.
func whereAfterFrom(r inlineToks, from int) (int, bool) {
	depth := 0
	where := -1
	for i := from + 1; i < len(r.toks); i++ {
		txt := r.text(i)
		if txt == "|>" {
			return -1, false
		}

		switch txt {
		case "(", "[":
			depth++
			continue
		case ")", "]":
			depth--
			continue
		}
		if depth != 0 {
			continue
		}

		switch strings.ToUpper(txt) {
		case "WHERE":
			if where >= 0 {
				return -1, false
			}

			where = i
		case "GROUP", "HAVING", "QUALIFY", "WINDOW", "ORDER", "LIMIT", "UNION", "INTERSECT", "EXCEPT":
			return -1, false
		}
	}

	return where, true
}

// lastJoinHasCondition reports whether the last top-level JOIN of the FROM
// clause in toks[from+1:end], unless a CROSS JOIN, has its ON or USING: a
// JOIN without one is not finished.
func lastJoinHasCondition(r inlineToks, from, end int) bool {
	depth := 0
	join := -1
	hasCond := false
	for i := from + 1; i < end; i++ {
		txt := r.text(i)
		switch txt {
		case "(", "[":
			depth++
			continue
		case ")", "]":
			depth--
			continue
		}
		if depth != 0 {
			continue
		}

		switch strings.ToUpper(txt) {
		case "JOIN":
			join = i
			hasCond = false
		case "ON", "USING":
			if join >= 0 {
				hasCond = true
			}
		}
	}

	if join < 0 || r.word(join-1) == "CROSS" {
		return true
	}

	return hasCond
}

// fromClauseItems reads the table items of the FROM clause in
// toks[from+1:end]: the paths after FROM, after top-level commas and after
// JOIN, with their aliases. Subqueries and UNNEST are not tables and are
// left out; a clause that does not read as items returns false.
func fromClauseItems(r inlineToks, from, end int) ([]fromItem, bool) {
	var items []fromItem

	depth := 0
	for i := from + 1; i < end; {
		atItem := i == from+1 || (depth == 0 && (r.text(i-1) == "," || r.word(i-1) == "JOIN"))
		if !atItem || r.text(i) == "(" || r.word(i) == "UNNEST" {
			switch r.text(i) {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			}

			i++

			continue
		}

		parts, next, ok := r.path(i)
		if !ok {
			return nil, false
		}

		alias, next := r.alias(next)
		items = append(items, fromItem{parts: parts, alias: alias})
		i = next
	}

	return items, len(items) > 0
}

func openBracketsAt(src string, toks []syntax.Token) int {
	depth := 0

	for _, t := range toks {
		switch t.Text(src) {
		case "(", "[":
			depth++
		case ")", "]":
			depth--
		}
	}

	return depth
}

// statementDefinesCTE reports a WITH entry named like a one-part path, which
// would shadow a catalog table of the same name.
func statementDefinesCTE(src string, toks []syntax.Token, parts []string) bool {
	if len(parts) != 1 {
		return false
	}

	for i := 0; i+2 < len(toks); i++ {
		if strings.EqualFold(strings.Trim(toks[i].Text(src), "`"), parts[0]) &&
			strings.EqualFold(toks[i+1].Text(src), "AS") && toks[i+2].Text(src) == "(" {
			return true
		}
	}

	return false
}

// partitionZoneUTC returns the zone argument when BQC011, which reports an
// implicit time zone, is selected for the document: the suggestion then
// names UTC so it adds no finding.
func partitionZoneUTC(snap *DocumentSnapshot) string {
	meta, ok := linter.LookupRule("BQC011")
	if !ok {
		return ""
	}

	prec := bqconfig.PrecedenceInput{FilePath: snap.FilePath}
	if snap.LoadedConfig != nil {
		prec = snap.LoadedConfig.PrecedenceInput(snap.FilePath)
	}

	prec.ClientLint, prec.ClientLintDefined = snap.ClientLint, snap.ClientLintDefined
	if bqconfig.ResolveRule(meta.RuleSpec(), prec).Enabled {
		return "'UTC'"
	}

	return ""
}

// partitionPredicates returns today's, yesterday's and the last 7 days'
// filters, or one range for monthly and yearly partitions. Hourly and
// integer-range partitions get none.
func partitionPredicates(meta *catalog.TableMeta, alias, zone string, opts *formatter.PrintOptions) []string {
	tp := meta.TimePartitioning
	fn := func(name string) string { return formatter.FormatFunction(name, opts) }
	kw := func(word string) string { return formatter.FormatKeyword(word, opts) }

	today := fn("CURRENT_DATE") + "(" + zone + ")"
	sub := func(days string) string {
		return fn("DATE_SUB") + "(" + today + ", " + kw("INTERVAL") + " " + days + " " + kw("DAY") + ")"
	}

	daily := func(lhs string) []string {
		return []string{lhs + " = " + today, lhs + " = " + sub("1"), lhs + " >= " + sub("7")}
	}

	if tp.Field == "" {
		if strings.EqualFold(tp.Type, "DAY") {
			return daily("_PARTITIONDATE")
		}

		return nil
	}

	col := tp.Field
	if alias != "" {
		col = alias + "." + col
	}

	switch partitionColumnType(meta, tp.Field) {
	case "DATE":
		switch strings.ToUpper(tp.Type) {
		case "DAY":
			return daily(col)
		case "MONTH", "YEAR":
			return []string{col + " >= " + fn("DATE_TRUNC") + "(" + today + ", " + kw(strings.ToUpper(tp.Type)) + ")"}
		}
	case "TIMESTAMP":
		if strings.EqualFold(tp.Type, "DAY") {
			arg := col
			if zone != "" {
				arg += ", " + zone
			}

			return daily(fn("DATE") + "(" + arg + ")")
		}
	case "DATETIME":
		if strings.EqualFold(tp.Type, "DAY") {
			return daily(fn("DATE") + "(" + col + ")")
		}
	}

	return nil
}

func partitionColumnType(meta *catalog.TableMeta, field string) string {
	for _, c := range meta.Schema {
		if strings.EqualFold(c.Name, field) {
			return strings.ToUpper(c.Type)
		}
	}

	return ""
}
