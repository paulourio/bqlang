package formatter

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/paulourio/bqlang/extensions"
	"github.com/paulourio/bqlang/extensions/ast"
	"github.com/paulourio/bqlang/internal/syntax"
)

type placeholderRevertKind uint8

const (
	revertNone placeholderRevertKind = iota
	revertInline
	revertLeadingComma
	revertTrailingComma
	revertLeadingCTE
	revertTrailingCTE
	revertCTE
	revertSelectStmt
	revertSetStmt
	revertPrefixKeywords
	revertWhenThen
)

type templatePlaceholders struct {
	Placeholders []*placeholderInfo
	prefix       string
	counter      int
}

type placeholderInfo struct {
	Element      *extensions.TemplateElement
	Token        string
	Placeholder  string
	Original     string
	OrigStart    int
	OrigEnd      int
	PreStart     int
	PreEnd       int
	Recoverable  bool
	RevertKind   placeholderRevertKind
	PrefixTokens []string
	IsParam      bool
}

// A standalone control block after an expression can parse as an implicit
// alias even when its body is an operator or contains its own AS. Leave the
// entire suffix conditional. An explicit AS is outside the placeholder.
func (t *templatePlaceholders) isControlSuffix(start, end int) bool {
	i := sort.Search(len(t.Placeholders), func(i int) bool {
		return t.Placeholders[i].PreEnd > start
	})
	if i == len(t.Placeholders) {
		return false
	}

	ph := t.Placeholders[i]
	return ph.PreStart <= start && end <= ph.PreEnd && end-start == len(ph.Token) &&
		(ph.RevertKind == revertInline || ph.RevertKind == revertTrailingComma) &&
		(ph.Element.Kind == ast.TemplateIfBlock || ph.Element.Kind == ast.TemplateForBlock)
}

// newTemplatePlaceholders creates a placeholder registry whose identifier
// prefix is guaranteed not to appear anywhere in input (case-insensitively).
func newTemplatePlaceholders(input string) *templatePlaceholders {
	prefix := "__bqfmt_tmpl_"
	for containsFoldASCII(input, prefix) {
		prefix += "x_"
	}

	return &templatePlaceholders{
		Placeholders: make([]*placeholderInfo, 0, 5),
		prefix:       prefix,
	}
}

// containsFoldASCII reports whether s contains lowerSub using ASCII
// case-folding without allocating. lowerSub must be lowercase ASCII.
func containsFoldASCII(s, lowerSub string) bool {
	subLen := len(lowerSub)
	if subLen == 0 {
		return true
	}

	if subLen > len(s) {
		return false
	}

	first := lowerSub[0]
	limit := len(s) - subLen

	for i := 0; i <= limit; i++ {
		if toLowerASCIIByte(s[i]) != first {
			continue
		}

		matched := true
		for j := 1; j < subLen; j++ {
			if toLowerASCIIByte(s[i+j]) != lowerSub[j] {
				matched = false

				break
			}
		}

		if matched {
			return true
		}
	}

	return false
}

func toLowerASCIIByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}

	return b
}

func (t *templatePlaceholders) newWithInput(e *extensions.TemplateElement, input string) *placeholderInfo {
	var prevByte byte
	hasPrev := false
	if e.Start > 0 && e.Start <= len(input) {
		prevByte = input[e.Start-1]
		hasPrev = true
	}

	return t.newWithContext(e, input, e.Start, e.End, prevByte, hasPrev, nil, nil, 0, 0)
}

func (t *templatePlaceholders) newWithContext(
	e *extensions.TemplateElement,
	origInput string,
	origStart, origEnd int,
	prevOutByte byte,
	hasPrevOut bool,
	tracker *prefixSlotTracker,
	origTokens []syntax.Token,
	elemLo, elemHi int,
) *placeholderInfo {
	var r *placeholderInfo

	switch e.Kind {
	case ast.TemplateComment:
		if isCompositeTemplateComment(e, origInput, origStart, origEnd, prevOutByte, hasPrevOut) {
			t.counter++
			tok := t.makeName()
			r = newInlinePlaceholder(e, tok)
		} else {
			r = &placeholderInfo{
				Element:     e,
				Placeholder: eraseNonNewlines(e.Image),
				Recoverable: false,
				RevertKind:  revertNone,
			}
		}
	case ast.TemplateForBlock, ast.TemplateIfBlock:
		t.counter++
		tok := t.makeName()
		r = newControlBlockPlaceholderWithContext(
			e, tok, origInput, origStart, origEnd, prevOutByte, hasPrevOut, tracker, origTokens, elemLo, elemHi,
		)
	case ast.TemplateVariable, ast.TemplateRawBlock:
		t.counter++
		tok := t.makeName()

		if e.AtLineBegin() && isStandaloneStatementSlotWithContext(origInput, origStart, origEnd, tracker) &&
			(e.AtLineEnd() || onlyTriviaToLineEnd(origInput[origEnd:])) {
			semi := ";"
			if startsWithSemicolon(origInput[origEnd:]) {
				semi = ""
			}
			r = &placeholderInfo{
				Element:     e,
				Token:       tok,
				Placeholder: "SELECT " + tok + semi,
				Recoverable: true,
				RevertKind:  revertSelectStmt,
			}
		} else {
			r = newInlinePlaceholder(e, tok)
		}
	case ast.TemplateSetBlock, ast.TemplateMacroBlock, ast.TemplateCallBlock, ast.TemplateDoBlock:
		t.counter++
		tok := t.makeName()

		if e.AtLineBegin() && isStandaloneStatementSlotWithContext(origInput, origStart, origEnd, tracker) &&
			(e.AtLineEnd() || onlyTriviaToLineEnd(origInput[origEnd:])) {
			semi := ";"
			if startsWithSemicolon(origInput[origEnd:]) {
				semi = ""
			}
			r = &placeholderInfo{
				Element:     e,
				Token:       tok,
				Placeholder: "SET " + tok + " = 1" + semi,
				Recoverable: true,
				RevertKind:  revertSetStmt,
			}
		} else {
			r = newInlinePlaceholder(e, tok)
		}
	default:
		panic(fmt.Sprintf("templatePlaceholders.newWithInput: unexpected kind %v (%T)",
			e.Kind.String(), e))
	}

	t.Placeholders = append(t.Placeholders, r)

	return r
}

// prefixSlotTracker incrementally maintains the lexical state of all SQL and
// substituted placeholders before the current template element in O(N) total
// time across ApplyAll.
type prefixSlotTracker struct {
	src             string
	tokens          []syntax.Token
	tokIdx          int
	parenDepth      int
	hasPrev         bool
	lastWasBoundary bool
	cteStack        []cteSlotState
}

func newPrefixSlotTracker(src string, tokens []syntax.Token) prefixSlotTracker {
	return prefixSlotTracker{
		src:      src,
		tokens:   tokens,
		cteStack: []cteSlotState{{}},
	}
}

func (tr *prefixSlotTracker) advanceTo(origOffset int) {
	for tr.tokIdx < len(tr.tokens) && int(tr.tokens[tr.tokIdx].Start) < origOffset {
		tok := tr.tokens[tr.tokIdx]
		tr.tokIdx++
		if tok.IsTrivia() {
			continue
		}
		if tok.Kind == syntax.TokenJinjaBlockOpen {
			tr.tokIdx = skipToJinjaClose(tr.tokens, tr.tokIdx-1, syntax.TokenJinjaBlockClose) + 1

			continue
		}
		if tok.Kind == syntax.TokenJinjaExprOpen {
			tr.tokIdx = skipToJinjaClose(tr.tokens, tr.tokIdx-1, syntax.TokenJinjaExprClose) + 1
			cur := &tr.cteStack[len(tr.cteStack)-1]
			cur.afterWith = false
			cur.prevUpper = ""
			tr.hasPrev = true
			tr.lastWasBoundary = false

			continue
		}

		tr.stepSQLToken(tok)
	}
}

func (tr *prefixSlotTracker) skipTokensUntil(origEnd int) (elemLo, elemHi, splitEnd int) {
	elemLo = tr.tokIdx
	for tr.tokIdx < len(tr.tokens) && int(tr.tokens[tr.tokIdx].Start) < origEnd {
		tr.tokIdx++
	}
	elemHi = tr.tokIdx
	if elemHi > elemLo && int(tr.tokens[elemHi-1].End) > origEnd {
		splitEnd = int(tr.tokens[elemHi-1].End)
	}

	return elemLo, elemHi, splitEnd
}

func (tr *prefixSlotTracker) stepSQLTail(tail string) {
	for _, tok := range syntax.Scan(tail) {
		if tok.IsTrivia() {
			continue
		}
		if tok.Kind == syntax.TokenPunct {
			tr.parenDepth = adjustBracketDepth(tr.parenDepth, tok.Text(tail))
		}
		tr.hasPrev = true
		tr.lastWasBoundary = isStatementBoundaryToken(tail, tok)
		tr.cteStack = stepCTESlotToken(tr.cteStack, tail, tok)
	}
}

func (tr *prefixSlotTracker) stepSQLToken(tok syntax.Token) {
	if tok.Kind == syntax.TokenPunct {
		tr.parenDepth = adjustBracketDepth(tr.parenDepth, tok.Text(tr.src))
	}
	tr.hasPrev = true
	tr.lastWasBoundary = isStatementBoundaryToken(tr.src, tok)
	tr.cteStack = stepCTESlotToken(tr.cteStack, tr.src, tok)
}

func (tr *prefixSlotTracker) applyPlaceholder(ph *placeholderInfo) {
	if ph == nil || ph.RevertKind == revertNone {
		return
	}

	tr.hasPrev = true
	tr.lastWasBoundary = false

	switch ph.RevertKind {
	case revertSelectStmt:
		cur := &tr.cteStack[len(tr.cteStack)-1]
		cur.inWithCTE = false
		cur.afterWith = false
		cur.inInsertTarget = false
		cur.prevUpper = ph.Token
		if strings.HasSuffix(ph.Placeholder, ";") {
			tr.resetAtSemicolon()
		}
	case revertSetStmt:
		cur := &tr.cteStack[len(tr.cteStack)-1]
		cur.afterWith = false
		cur.prevUpper = ""
		if strings.HasSuffix(ph.Placeholder, ";") {
			tr.resetAtSemicolon()
		}
	case revertLeadingCTE, revertCTE:
		cur := &tr.cteStack[len(tr.cteStack)-1]
		cur.afterWith = false
		cur.prevUpper = ")"
	case revertTrailingCTE:
		cur := &tr.cteStack[len(tr.cteStack)-1]
		cur.afterWith = false
		cur.prevUpper = ","
	case revertTrailingComma:
		cur := &tr.cteStack[len(tr.cteStack)-1]
		cur.afterWith = false
		cur.prevUpper = ","
	case revertPrefixKeywords:
		cur := &tr.cteStack[len(tr.cteStack)-1]
		for _, w := range ph.PrefixTokens {
			if w == "SELECT" {
				cur.inWithCTE = false
				cur.inInsertTarget = false
			}
		}
		cur.afterWith = false
		cur.prevUpper = ph.Token
	default:
		cur := &tr.cteStack[len(tr.cteStack)-1]
		cur.afterWith = false
		cur.prevUpper = ph.Token
	}
}

func (tr *prefixSlotTracker) resetAtSemicolon() {
	tr.lastWasBoundary = true
	for k := range tr.cteStack {
		tr.cteStack[k] = cteSlotState{}
	}
}

func (tr *prefixSlotTracker) atStatementBoundary() bool {
	return tr.parenDepth == 0 && (!tr.hasPrev || tr.lastWasBoundary)
}

func (tr *prefixSlotTracker) inWithCTE() bool {
	return tr.cteStack[len(tr.cteStack)-1].inWithCTE
}

func isStandaloneStatementSlotWithContext(
	input string,
	start, end int,
	tracker *prefixSlotTracker,
) bool {
	if tracker != nil {
		if !tracker.atStatementBoundary() {
			return false
		}

		return !startsWithClauseContinuation(input[end:])
	}

	return isStandaloneStatementSlot(input, start, end)
}

// isStandaloneStatementSlot reports whether byte span [start, end) sits at a
// top-level or procedural-block statement boundary rather than inside an open
// SQL query or parenthesized expression.
func isStandaloneStatementSlot(input string, start, end int) bool {
	if input == "" {
		return true
	}

	start = max(0, min(start, len(input)))
	end = max(start, min(end, len(input)))

	lastTok, hasPrev, parenDepth := scanPrecedingSlotState(input[:start])
	if parenDepth > 0 || (hasPrev && !isStatementBoundaryToken(input, lastTok)) {
		return false
	}

	return !startsWithClauseContinuation(input[end:])
}

func scanPrecedingSlotState(prefix string) (lastTok syntax.Token, hasPrev bool, parenDepth int) {
	for _, tok := range syntax.Scan(prefix) {
		if tok.IsTrivia() {
			continue
		}

		if tok.Kind == syntax.TokenPunct {
			parenDepth = adjustBracketDepth(parenDepth, tok.Text(prefix))
		}

		lastTok = tok
		hasPrev = true
	}

	return lastTok, hasPrev, parenDepth
}

func adjustBracketDepth(depth int, text string) int {
	switch text {
	case "(", "[":
		return depth + 1
	case ")", "]":
		if depth > 0 {
			return depth - 1
		}
	default:
	}

	return depth
}

func skipLeadingSQLTrivia(s string, stopAtNewline bool) int {
	i := 0
	for i < len(s) {
		next, advanced := stepLeadingSQLTrivia(s, i, stopAtNewline)
		if !advanced {
			return next
		}
		i = next
	}

	return i
}

func stepLeadingSQLTrivia(s string, i int, stopAtNewline bool) (int, bool) {
	switch s[i] {
	case ' ', '\t', '\f', '\v':
		return i + 1, true
	case '\n', '\r':
		if stopAtNewline {
			return i, false
		}

		return i + 1, true
	case '#':
		return skipToLineEnd(s, i+1), true
	case '-':
		if i+1 < len(s) && s[i+1] == '-' {
			return skipToLineEnd(s, i+2), true
		}

		return i, false
	case '/':
		return stepSlashCommentTrivia(s, i)
	case '{':
		if i+1 < len(s) && s[i+1] == '#' {
			return skipDelimitedTrivia(s, i+2, "#}"), true
		}

		return i, false
	default:
		return i, false
	}
}

func stepSlashCommentTrivia(s string, i int) (int, bool) {
	if i+1 >= len(s) {
		return i, false
	}
	if s[i+1] == '/' {
		return skipToLineEnd(s, i+2), true
	}
	if s[i+1] == '*' {
		return skipDelimitedTrivia(s, i+2, "*/"), true
	}

	return i, false
}

func skipToLineEnd(s string, i int) int {
	for i < len(s) && s[i] != '\n' && s[i] != '\r' {
		i++
	}

	return i
}

func skipDelimitedTrivia(s string, i int, closing string) int {
	if closeRel := strings.Index(s[i:], closing); closeRel >= 0 {
		return i + closeRel + len(closing)
	}

	return len(s)
}

func startsWithClauseContinuation(suffix string) bool {
	i := skipLeadingSQLTrivia(suffix, false)
	if i >= len(suffix) {
		return false
	}

	b := suffix[i]
	switch b {
	case ',', ')', ']':
		return true
	case '.':
		return i+1 >= len(suffix) || suffix[i+1] < '0' || suffix[i+1] > '9'
	case '+', '-', '*', '/', '%', '=', '<', '>', '&', '|', '^', '~', '!':
		return true
	}

	if isAlphaByte(b) || b == '_' {
		end := i + 1
		for end < len(suffix) && isIdentByte(suffix[end]) {
			end++
		}

		return isClauseContinuationWord(suffix[i:end])
	}

	return false
}

func isStatementBoundaryToken(src string, tok syntax.Token) bool {
	if tok.Kind == syntax.TokenPunct && tok.Text(src) == ";" {
		return true
	}

	if tok.Kind != syntax.TokenIdent {
		return false
	}

	switch strings.ToUpper(tok.Text(src)) {
	case "BEGIN", "THEN", "ELSE", "DO", "LOOP", "REPEAT", "EXCEPTION":
		return true
	default:
		return false
	}
}

func isClauseContinuationWord(word string) bool {
	switch strings.ToUpper(word) {
	case "FROM", "WHERE", "GROUP", "HAVING", "QUALIFY", "ORDER", "LIMIT",
		"WINDOW", "UNION", "INTERSECT", "EXCEPT", "JOIN", "INNER", "LEFT",
		"RIGHT", "FULL", "CROSS", "ON", "USING", "AS", "AND", "OR":
		return true
	default:
		return false
	}
}

func startsWithSemicolon(suffix string) bool {
	i := skipLeadingSQLTrivia(suffix, false)

	return i < len(suffix) && suffix[i] == ';'
}

func onlyTriviaToLineEnd(suffix string) bool {
	i := skipLeadingSQLTrivia(suffix, true)

	return i >= len(suffix) || suffix[i] == '\n' || suffix[i] == '\r'
}

func newInlinePlaceholder(e *extensions.TemplateElement, tok string) *placeholderInfo {
	return &placeholderInfo{
		Element:     e,
		Token:       tok,
		Placeholder: tok,
		Recoverable: true,
		RevertKind:  revertInline,
	}
}

func eraseNonNewlines(s string) string {
	buf := []byte(s)
	for i, b := range buf {
		if b != '\n' && b != '\r' {
			buf[i] = ' '
		}
	}

	return string(buf)
}

// ApplyAll replaces all template elements in input with valid SQL placeholders,
// shifting byte offsets of subsequent template elements and comments whenever a
// template element expands or shrinks relative to its placeholder.
func (t *templatePlaceholders) ApplyAll(
	input string,
	elems []*extensions.TemplateElement,
	comms []*extensions.Comment,
) string {
	out, _ := t.ApplyAllWithComments(input, elems, comms)

	return out
}

// ApplyAllWithComments behaves like ApplyAll and also filters out inline
// Jinja comments ({# ... #}) that were promoted into composite-identifier
// placeholders so the comment printer does not emit them a second time.
func (t *templatePlaceholders) ApplyAllWithComments(
	input string,
	elems []*extensions.TemplateElement,
	comms []*extensions.Comment,
) (string, []*extensions.Comment) {
	if len(elems) == 0 {
		return input, comms
	}

	origInput := input
	origTokens := syntax.Scan(origInput)
	tracker := newPrefixSlotTracker(origInput, origTokens)

	var out strings.Builder
	out.Grow(len(origInput) + len(elems)*16)

	origCursor := 0
	cumDelta := 0
	var lastOutByte byte
	hasLastOut := false
	prevWasPlaceholder := false
	hasPromotedComment := false

	for _, e := range elems {
		origStart := e.Start
		origEnd := e.End
		preStart := origStart + cumDelta

		if origStart > origCursor {
			chunk := origInput[origCursor:origStart]
			out.WriteString(chunk)
			lastOutByte = chunk[len(chunk)-1]
			hasLastOut = true
			prevWasPlaceholder = false
		}

		tracker.advanceTo(origStart)
		elemLo, elemHi, splitEnd := tracker.skipTokensUntil(origEnd)
		tokLo, tokHi := elemLo, elemHi
		if splitEnd > origEnd {
			// Element closed inside a SQL line comment token (e.g. `-- note{% endif %};`);
			// fall back to scanning e.Image so trailing SQL past origEnd is excluded.
			tokLo, tokHi = 0, 0
		}

		ph := t.newWithContext(
			e, origInput, origStart, origEnd, lastOutByte, prevWasPlaceholder && hasLastOut,
			&tracker, origTokens, tokLo, tokHi,
		)
		ph.Original = origInput[origStart:origEnd]
		if e.Kind == ast.TemplateComment && ph.Recoverable {
			hasPromotedComment = true
		}

		written, padCount, delta := ph.formatReplacement(origEnd-origStart, lastOutByte, hasLastOut, origInput[origEnd:])
		out.WriteString(written)
		if padCount > 0 {
			writeSpaces(&out, padCount)
			lastOutByte = ' '
			hasLastOut = true
			prevWasPlaceholder = false
		} else if len(written) > 0 {
			lastOutByte = written[len(written)-1]
			hasLastOut = true
			prevWasPlaceholder = ph.RevertKind == revertInline
		}

		e.Start = preStart
		e.End = origEnd + cumDelta + delta
		ph.OrigStart = origStart
		ph.OrigEnd = origEnd
		ph.PreStart = preStart
		ph.PreEnd = e.End

		tracker.applyPlaceholder(ph)
		if splitEnd > origEnd {
			tracker.stepSQLTail(origInput[origEnd:splitEnd])
		}
		origCursor = origEnd
		cumDelta += delta
	}

	if origCursor < len(origInput) {
		out.WriteString(origInput[origCursor:])
	}

	if hasPromotedComment {
		comms = t.filterPromotedComments(comms)
	}
	if cumDelta != 0 || t.hasAnyDelta() {
		t.shiftComments(comms)
	}

	return out.String(), comms
}

func (t *templatePlaceholders) filterPromotedComments(comms []*extensions.Comment) []*extensions.Comment {
	if len(comms) == 0 {
		return comms
	}

	promoted := make(map[int]struct{})
	for _, ph := range t.Placeholders {
		if ph.Element != nil && ph.Element.Kind == ast.TemplateComment && ph.Recoverable {
			promoted[ph.OrigStart] = struct{}{}
		}
	}
	if len(promoted) == 0 {
		return comms
	}

	filtered := make([]*extensions.Comment, 0, len(comms))
	for _, c := range comms {
		if _, skip := promoted[c.Start]; skip {
			continue
		}
		filtered = append(filtered, c)
	}

	return filtered
}

func (t *templatePlaceholders) hasAnyDelta() bool {
	for _, ph := range t.Placeholders {
		if ph.PreEnd-ph.PreStart != ph.OrigEnd-ph.OrigStart {
			return true
		}
	}

	return false
}

func (t *templatePlaceholders) shiftComments(comms []*extensions.Comment) {
	if len(comms) == 0 || len(t.Placeholders) == 0 {
		return
	}

	phIdx := 0
	cumShift := 0
	for i, c := range comms {
		if i > 0 && c.Start < comms[i-1].Start {
			phIdx = 0
			cumShift = 0
		}
		for phIdx < len(t.Placeholders) && t.Placeholders[phIdx].OrigEnd <= c.Start {
			ph := t.Placeholders[phIdx]
			cumShift = ph.PreEnd - ph.OrigEnd
			phIdx++
		}
		c.Start += cumShift
		c.End += cumShift
	}
}

func (t *templatePlaceholders) preToOrigStart(preOff int) int {
	if t == nil || len(t.Placeholders) == 0 {
		return preOff
	}

	delta := 0
	for _, ph := range t.Placeholders {
		if preOff <= ph.PreStart {
			return preOff - delta
		}
		if preOff < ph.PreEnd {
			return ph.OrigStart
		}
		delta = ph.PreEnd - ph.OrigEnd
	}

	return preOff - delta
}

func (t *templatePlaceholders) preToOrigEnd(preOff int) int {
	if t == nil || len(t.Placeholders) == 0 {
		return preOff
	}

	delta := 0
	for _, ph := range t.Placeholders {
		if preOff < ph.PreStart {
			return preOff - delta
		}
		if preOff <= ph.PreEnd {
			if preOff == ph.PreStart {
				return ph.OrigStart
			}

			return ph.OrigEnd
		}
		delta = ph.PreEnd - ph.OrigEnd
	}

	return preOff - delta
}

func (t *templatePlaceholders) origToPre(origOff int) int {
	if t == nil || len(t.Placeholders) == 0 {
		return origOff
	}

	delta := 0
	for _, ph := range t.Placeholders {
		if origOff <= ph.OrigStart {
			return origOff + delta
		}
		if origOff <= ph.OrigEnd {
			return ph.PreEnd
		}
		delta = ph.PreEnd - ph.OrigEnd
	}

	return origOff + delta
}

func (t *templatePlaceholders) endsAtStandaloneElement(origOff int) bool {
	if t == nil {
		return false
	}

	for _, ph := range t.Placeholders {
		if ph.OrigEnd == origOff && (ph.RevertKind == revertSelectStmt || ph.RevertKind == revertSetStmt) {
			return true
		}
	}

	return false
}

func (t *templatePlaceholders) makeName() string {
	return t.prefix + strconv.Itoa(t.counter) + "__"
}

func (p *placeholderInfo) isInlineComposite(prevByte byte, hasPrev bool, suffix string) bool {
	if p.RevertKind != revertInline {
		return false
	}

	switch p.Element.Kind {
	case ast.TemplateVariable:
		return true
	case ast.TemplateIfBlock, ast.TemplateForBlock, ast.TemplateRawBlock, ast.TemplateComment:
		if strings.ContainsAny(p.Original, "\r\n") {
			return false
		}

		return (hasPrev && isIdentByte(prevByte)) || isIdentOrTagStart(suffix)
	default:
		return false
	}
}

func isIdentOrTagStart(suffix string) bool {
	if len(suffix) == 0 {
		return false
	}

	return isIdentByte(suffix[0]) ||
		strings.HasPrefix(suffix, "{{") ||
		strings.HasPrefix(suffix, "{%") ||
		strings.HasPrefix(suffix, "{#")
}

func hasNonKeywordIdentPrefix(origInput string, origStart int, prevOutByte byte, prevWasPlaceholder bool) bool {
	if origStart > 0 && origStart <= len(origInput) && isIdentByte(origInput[origStart-1]) {
		i := origStart - 1
		for i > 0 && isIdentByte(origInput[i-1]) {
			i--
		}
		word := origInput[i:origStart]
		if !isAlphaByte(word[0]) && word[0] != '_' {
			return false
		}

		return !syntax.IsReservedKeyword(word)
	}

	return prevWasPlaceholder && isIdentByte(prevOutByte)
}

func hasNonKeywordIdentSuffix(origInput string, origEnd int) bool {
	if origEnd < 0 || origEnd >= len(origInput) || !isIdentByte(origInput[origEnd]) {
		return false
	}
	i := origEnd + 1
	for i < len(origInput) && isIdentByte(origInput[i]) {
		i++
	}

	return !syntax.IsReservedKeyword(origInput[origEnd:i])
}

func isCompositeIdentBody(body string) bool {
	if body == "" {
		return false
	}
	for i := 0; i < len(body); {
		if isIdentByte(body[i]) {
			i++

			continue
		}
		if strings.HasPrefix(body[i:], "{{") {
			closeRel := strings.Index(body[i+2:], "}}")
			if closeRel < 0 {
				return false
			}
			i += 2 + closeRel + 2

			continue
		}

		return false
	}

	return true
}

func isCompositeTemplateComment(
	e *extensions.TemplateElement,
	origInput string,
	origStart, origEnd int,
	prevOutByte byte,
	prevWasPlaceholder bool,
) bool {
	if origInput == "" || strings.ContainsAny(e.Image, "\r\n") {
		return false
	}
	left := hasNonKeywordIdentPrefix(origInput, origStart, prevOutByte, prevWasPlaceholder)
	right := hasNonKeywordIdentSuffix(origInput, origEnd) ||
		(origEnd < len(origInput) && (strings.HasPrefix(origInput[origEnd:], "{{") || strings.HasPrefix(origInput[origEnd:], "{%")))

	return left && right
}

func isAttachedCompositeControlBlock(
	e *extensions.TemplateElement,
	body, origInput string,
	origStart, origEnd int,
	prevOutByte byte,
	prevWasPlaceholder bool,
) bool {
	if origInput == "" || strings.ContainsAny(e.Image, "\r\n") || !isCompositeIdentBody(body) {
		return false
	}

	return hasNonKeywordIdentPrefix(origInput, origStart, prevOutByte, prevWasPlaceholder) ||
		hasNonKeywordIdentSuffix(origInput, origEnd)
}

func (p *placeholderInfo) formatReplacement(
	size int,
	prevByte byte,
	hasPrev bool,
	suffix string,
) (written string, padCount, delta int) {
	rep := p.Placeholder
	compositeCont := p.isInlineComposite(prevByte, hasPrev, suffix)
	if p.Recoverable && len(rep) > 0 && !compositeCont {
		if hasPrev && isIdentByte(prevByte) && isIdentByte(rep[0]) {
			rep = " " + rep
		}

		if len(rep) >= size && len(suffix) > 0 && isIdentByte(suffix[0]) && isIdentByte(rep[len(rep)-1]) {
			rep += " "
		}
	}

	if compositeCont && len(rep) < size && isIdentOrTagStart(suffix) {
		return rep, 0, len(rep) - size
	}

	if len(rep) <= size {
		return rep, size - len(rep), 0
	}

	return rep, 0, len(rep) - size
}

type templateEdit struct {
	start       int
	end         int
	replacement string
}

type templateReverter struct {
	result    string
	tokens    []syntax.Token
	nonTrivia []int
	used      []bool
	edits     []templateEdit
}

// RevertAll restores all recoverable template placeholders in result using a
// single lexical pass over the formatted SQL, preserving any SQL or Jinja
// comments that the formatter placed adjacent to synthetic commas or keywords.
func (t *templatePlaceholders) RevertAll(result string) string {
	if t == nil {
		return result
	}

	byKey := t.recoverablePlaceholderMap()
	if len(byKey) == 0 {
		return result
	}

	rev := newTemplateReverter(result, len(byKey))
	for ni, tokIdx := range rev.nonTrivia {
		if rev.used[ni] {
			continue
		}

		tok := rev.tokens[tokIdx]
		if tok.Kind != syntax.TokenIdent && tok.Kind != syntax.TokenParam {
			continue
		}

		txt := tok.Text(result)
		if !containsFoldASCII(txt, t.prefix) {
			continue
		}

		if ph, ok := byKey[strings.ToLower(txt)]; ok {
			rev.revertAt(ni, ph)

			continue
		}

		rev.revertCompositeInline(tok, txt, t.prefix, byKey)
	}

	return applyTemplateEdits(result, rev.edits)
}

func (r *templateReverter) revertCompositeInline(
	tok syntax.Token,
	txt, prefix string,
	byKey map[string]*placeholderInfo,
) {
	pLen := len(prefix)
	matched := false
	for pos := 0; pos+pLen <= len(txt); {
		rel := indexFoldASCII(txt[pos:], prefix)
		if rel < 0 {
			break
		}

		startRel := pos + rel
		digitsStart := startRel + pLen
		digitsEnd := digitsStart
		for digitsEnd < len(txt) && txt[digitsEnd] >= '0' && txt[digitsEnd] <= '9' {
			digitsEnd++
		}

		if digitsEnd > digitsStart && digitsEnd+2 <= len(txt) && txt[digitsEnd:digitsEnd+2] == "__" {
			endRel := digitsEnd + 2
			cand := strings.ToLower(txt[startRel:endRel])
			if ph, ok := byKey[cand]; ok && ph.RevertKind == revertInline {
				r.edits = append(r.edits, templateEdit{
					start:       int(tok.Start) + startRel,
					end:         int(tok.Start) + endRel,
					replacement: ph.Original,
				})
				matched = true
				pos = endRel

				continue
			}
		}

		pos = startRel + pLen
	}

	if matched {
		_ = tok
	}
}

func indexFoldASCII(s, lowerSub string) int {
	subLen := len(lowerSub)
	if subLen == 0 {
		return 0
	}
	if subLen > len(s) {
		return -1
	}

	first := lowerSub[0]
	limit := len(s) - subLen
	for i := 0; i <= limit; i++ {
		if toLowerASCIIByte(s[i]) != first {
			continue
		}
		matched := true
		for j := 1; j < subLen; j++ {
			if toLowerASCIIByte(s[i+j]) != lowerSub[j] {
				matched = false

				break
			}
		}
		if matched {
			return i
		}
	}

	return -1
}

func (t *templatePlaceholders) recoverablePlaceholderMap() map[string]*placeholderInfo {
	if len(t.Placeholders) == 0 {
		return nil
	}

	byKey := make(map[string]*placeholderInfo, len(t.Placeholders))
	for _, ph := range t.Placeholders {
		if !ph.Recoverable || ph.Token == "" {
			continue
		}

		key := strings.ToLower(ph.Token)
		if ph.IsParam {
			key = "@" + key
		}

		byKey[key] = ph
	}

	return byKey
}

func newTemplateReverter(result string, capEdits int) *templateReverter {
	tokens := syntax.Scan(result)
	nonTrivia := make([]int, 0, len(tokens))

	for i, tok := range tokens {
		if !tok.IsTrivia() {
			nonTrivia = append(nonTrivia, i)
		}
	}

	return &templateReverter{
		result:    result,
		tokens:    tokens,
		nonTrivia: nonTrivia,
		used:      make([]bool, len(nonTrivia)),
		edits:     make([]templateEdit, 0, capEdits),
	}
}

func applyTemplateEdits(result string, edits []templateEdit) string {
	if len(edits) == 0 {
		return result
	}

	slices.SortFunc(edits, func(a, b templateEdit) int {
		if a.start != b.start {
			return a.start - b.start
		}

		return a.end - b.end
	})

	var b strings.Builder
	b.Grow(len(result))

	cursor := 0
	for _, ed := range edits {
		if ed.start < cursor {
			continue
		}

		b.WriteString(result[cursor:ed.start])
		b.WriteString(ed.replacement)
		cursor = ed.end
	}

	b.WriteString(result[cursor:])

	return b.String()
}

func (r *templateReverter) tokenText(ni int) string {
	return r.tokens[r.nonTrivia[ni]].Text(r.result)
}

func (r *templateReverter) matchAt(ni int, want string) bool {
	return ni >= 0 && ni < len(r.nonTrivia) && !r.used[ni] && strings.EqualFold(r.tokenText(ni), want)
}

func (r *templateReverter) revertAt(ni int, ph *placeholderInfo) {
	if r.tryStructuredRevert(ni, ph) {
		return
	}

	if ph.RevertKind == revertNone {
		return
	}

	// Safety net: never leak a placeholder identifier into the output.
	tok := r.tokens[r.nonTrivia[ni]]
	r.used[ni] = true
	r.edits = append(r.edits, templateEdit{start: int(tok.Start), end: int(tok.End), replacement: ph.Original})
}

func (r *templateReverter) tryStructuredRevert(ni int, ph *placeholderInfo) bool {
	switch ph.RevertKind {
	case revertInline:
		tok := r.tokens[r.nonTrivia[ni]]
		r.used[ni] = true
		r.edits = append(r.edits, templateEdit{start: int(tok.Start), end: int(tok.End), replacement: ph.Original})

		return true
	case revertLeadingComma:
		return r.tryRevertLeadingComma(ni, ph)
	case revertTrailingComma:
		return r.tryRevertTrailingComma(ni, ph)
	case revertLeadingCTE:
		return r.tryRevertLeadingCTE(ni, ph)
	case revertTrailingCTE:
		return r.tryRevertTrailingCTE(ni, ph)
	case revertCTE:
		return r.tryRevertCTE(ni, ph)
	case revertSelectStmt:
		return r.tryRevertSelectStmt(ni, ph)
	case revertSetStmt:
		return r.tryRevertSetStmt(ni, ph)
	case revertPrefixKeywords:
		return r.tryRevertPrefixKeywords(ni, ph)
	case revertWhenThen:
		return r.tryRevertWhenThen(ni, ph)
	case revertNone:
		return true
	default:
		return false
	}
}

func (r *templateReverter) tryRevertLeadingComma(ni int, ph *placeholderInfo) bool {
	if !r.matchAt(ni-1, ",") {
		return false
	}

	commaIdx := r.nonTrivia[ni-1]
	tokIdx := r.nonTrivia[ni]
	commaTok := r.tokens[commaIdx]
	tok := r.tokens[tokIdx]
	r.used[ni-1] = true
	r.used[ni] = true

	if spanHasComments(r.tokens, commaIdx+1, tokIdx) {
		r.edits = append(r.edits,
			templateEdit{start: int(commaTok.Start), end: int(commaTok.End), replacement: ""},
			templateEdit{start: int(tok.Start), end: int(tok.End), replacement: ph.Original},
		)

		return true
	}

	ws := r.result[commaTok.End:tok.Start]
	if !strings.ContainsAny(ws, "\r\n") {
		ws = " "
	}

	r.edits = append(r.edits, templateEdit{start: int(commaTok.Start), end: int(tok.End), replacement: ws + ph.Original})

	return true
}

func (r *templateReverter) tryRevertLeadingCTE(ni int, ph *placeholderInfo) bool {
	if !r.matchAt(ni-1, ",") ||
		!r.matchAt(ni+1, "AS") ||
		!r.matchAt(ni+2, "(") ||
		!r.matchAt(ni+3, "SELECT") ||
		!r.matchAt(ni+4, "1") ||
		!r.matchAt(ni+5, ")") {
		return false
	}

	commaTok := r.tokens[r.nonTrivia[ni-1]]
	tok := r.tokens[r.nonTrivia[ni]]
	closeTok := r.tokens[r.nonTrivia[ni+5]]
	markUsedRange(r.used, ni-1, ni+5)

	ws := r.result[commaTok.End:tok.Start]
	if !strings.ContainsAny(ws, "\r\n") {
		ws = " "
	}

	r.edits = append(r.edits, templateEdit{start: int(commaTok.Start), end: int(closeTok.End), replacement: ws + ph.Original})

	return true
}

func (r *templateReverter) tryRevertTrailingCTE(ni int, ph *placeholderInfo) bool {
	if !r.matchAt(ni+1, "AS") ||
		!r.matchAt(ni+2, "(") ||
		!r.matchAt(ni+3, "SELECT") ||
		!r.matchAt(ni+4, "1") ||
		!r.matchAt(ni+5, ")") ||
		!r.matchAt(ni+6, ",") {
		return false
	}

	r.emitRangeEdit(ni, ni+6, ph.Original)

	return true
}

func (r *templateReverter) tryRevertCTE(ni int, ph *placeholderInfo) bool {
	if !r.matchAt(ni+1, "AS") ||
		!r.matchAt(ni+2, "(") ||
		!r.matchAt(ni+3, "SELECT") ||
		!r.matchAt(ni+4, "1") ||
		!r.matchAt(ni+5, ")") {
		return false
	}

	r.emitRangeEdit(ni, ni+5, ph.Original)

	return true
}

func (r *templateReverter) tryRevertTrailingComma(ni int, ph *placeholderInfo) bool {
	if !r.matchAt(ni+1, ",") {
		return false
	}

	tokIdx := r.nonTrivia[ni]
	commaIdx := r.nonTrivia[ni+1]
	tok := r.tokens[tokIdx]
	commaTok := r.tokens[commaIdx]
	r.used[ni] = true
	r.used[ni+1] = true

	if spanHasComments(r.tokens, tokIdx+1, commaIdx) {
		r.edits = append(r.edits,
			templateEdit{start: int(tok.Start), end: int(tok.End), replacement: ph.Original},
			templateEdit{start: int(commaTok.Start), end: int(commaTok.End), replacement: ""},
		)

		return true
	}

	r.edits = append(r.edits, templateEdit{start: int(tok.Start), end: int(commaTok.End), replacement: ph.Original})

	return true
}

func (r *templateReverter) tryRevertSelectStmt(ni int, ph *placeholderInfo) bool {
	if !r.matchAt(ni-1, "SELECT") {
		return false
	}

	lastNI := ni
	if strings.HasSuffix(ph.Placeholder, ";") && r.matchAt(ni+1, ";") {
		lastNI = ni + 1
	}

	r.emitRangeEdit(ni-1, lastNI, ph.Original)

	return true
}

func (r *templateReverter) tryRevertSetStmt(ni int, ph *placeholderInfo) bool {
	if !r.matchAt(ni-1, "SET") || !r.matchAt(ni+1, "=") || !r.matchAt(ni+2, "1") {
		return false
	}

	lastNI := ni + 2
	if strings.HasSuffix(ph.Placeholder, ";") && r.matchAt(ni+3, ";") {
		lastNI = ni + 3
	}

	r.emitRangeEdit(ni-1, lastNI, ph.Original)

	return true
}

func (r *templateReverter) tryRevertPrefixKeywords(ni int, ph *placeholderInfo) bool {
	k := len(ph.PrefixTokens)
	if k == 0 || ni < k {
		return false
	}

	firstNI := ni - k
	for i, w := range ph.PrefixTokens {
		if !r.matchAt(firstNI+i, w) {
			return false
		}
	}

	r.emitRangeEdit(firstNI, ni, ph.Original)

	return true
}

func (r *templateReverter) tryRevertWhenThen(ni int, ph *placeholderInfo) bool {
	if !r.matchAt(ni-1, "WHEN") || !r.matchAt(ni+1, "THEN") || !r.matchAt(ni+2, ph.Token) {
		return false
	}

	r.emitRangeEdit(ni-1, ni+2, ph.Original)

	return true
}

func (r *templateReverter) emitRangeEdit(firstNI, lastNI int, original string) {
	markUsedRange(r.used, firstNI, lastNI)
	r.edits = append(r.edits, revertSpanPreservingComments(
		r.result, r.tokens, r.nonTrivia[firstNI], r.nonTrivia[lastNI], original,
	))
}

func markUsedRange(used []bool, firstNI, lastNI int) {
	for i := firstNI; i <= lastNI; i++ {
		used[i] = true
	}
}

func spanHasComments(tokens []syntax.Token, fromIdx, toIdx int) bool {
	for i := fromIdx; i < toIdx; i++ {
		if tokens[i].IsComment() {
			return true
		}
	}

	return false
}

func revertSpanPreservingComments(
	result string,
	tokens []syntax.Token,
	firstTokIdx, lastTokIdx int,
	original string,
) templateEdit {
	start := int(tokens[firstTokIdx].Start)
	end := int(tokens[lastTokIdx].End)

	if !spanHasComments(tokens, firstTokIdx+1, lastTokIdx) {
		return templateEdit{start: start, end: end, replacement: original}
	}

	indent := lineIndentAt(result, start)

	var b strings.Builder

	for i := firstTokIdx + 1; i < lastTokIdx; i++ {
		tok := tokens[i]
		if !tok.IsComment() {
			continue
		}

		ct := tok.Text(result)
		b.WriteString(ct)

		if isSQLLineCommentText(ct) {
			b.WriteByte('\n')
			b.WriteString(indent)
		} else {
			b.WriteByte(' ')
		}
	}

	b.WriteString(original)

	return templateEdit{start: start, end: end, replacement: b.String()}
}

func isSQLLineCommentText(s string) bool {
	return len(s) > 0 && (s[0] == '#' || strings.HasPrefix(s, "--") || strings.HasPrefix(s, "//"))
}

func lineIndentAt(s string, offset int) string {
	offset = max(0, min(offset, len(s)))
	lineStart := offset

	for lineStart > 0 && s[lineStart-1] != '\n' && s[lineStart-1] != '\r' {
		lineStart--
	}

	indentEnd := lineStart
	for indentEnd < offset && (s[indentEnd] == ' ' || s[indentEnd] == '\t') {
		indentEnd++
	}

	return s[lineStart:indentEnd]
}

func newControlBlockPlaceholderWithContext(
	e *extensions.TemplateElement,
	tok, input string,
	origStart, origEnd int,
	prevOutByte byte,
	prevWasPlaceholder bool,
	tracker *prefixSlotTracker,
	origTokens []syntax.Token,
	elemLo, elemHi int,
) *placeholderInfo {
	var body string
	if origTokens != nil && elemLo < elemHi {
		body = extractTemplateBlockBodyTokens(input, origTokens, elemLo, elemHi)
	} else {
		body = extractTemplateBlockBody(e.Image)
	}
	if body == "" {
		if input != "" && e.AtLineBegin() &&
			isStandaloneStatementSlotWithContext(input, origStart, origEnd, tracker) &&
			(e.AtLineEnd() || onlyTriviaToLineEnd(input[origEnd:])) {
			semi := ";"
			if startsWithSemicolon(input[origEnd:]) {
				semi = ""
			}

			return &placeholderInfo{
				Element:     e,
				Token:       tok,
				Placeholder: "SELECT " + tok + semi,
				Recoverable: true,
				RevertKind:  revertSelectStmt,
			}
		}

		return newInlinePlaceholder(e, tok)
	}

	if isAttachedCompositeControlBlock(e, body, input, origStart, origEnd, prevOutByte, prevWasPlaceholder) {
		return newInlinePlaceholder(e, tok)
	}

	if input != "" && looksLikeCTEEntry(body) && isCTEListSlotWithContext(input, origStart, tracker) {
		switch {
		case strings.HasPrefix(body, ","):
			return &placeholderInfo{
				Element:     e,
				Token:       tok,
				Placeholder: ", " + tok + " AS (SELECT 1)",
				Recoverable: true,
				RevertKind:  revertLeadingCTE,
			}
		case strings.HasSuffix(body, ","):
			return &placeholderInfo{
				Element:     e,
				Token:       tok,
				Placeholder: tok + " AS (SELECT 1),",
				Recoverable: true,
				RevertKind:  revertTrailingCTE,
			}
		default:
			return &placeholderInfo{
				Element:     e,
				Token:       tok,
				Placeholder: tok + " AS (SELECT 1)",
				Recoverable: true,
				RevertKind:  revertCTE,
			}
		}
	}

	if strings.HasPrefix(body, ",") {
		return &placeholderInfo{
			Element:     e,
			Token:       tok,
			Placeholder: ", " + tok,
			Recoverable: true,
			RevertKind:  revertLeadingComma,
		}
	}

	if strings.HasSuffix(body, ",") {
		return &placeholderInfo{
			Element:     e,
			Token:       tok,
			Placeholder: tok + ",",
			Recoverable: true,
			RevertKind:  revertTrailingComma,
		}
	}

	if ph := newKeywordBlockPlaceholderWithContext(e, tok, body, input, origStart, origEnd, tracker); ph != nil {
		return ph
	}

	return newInlinePlaceholder(e, tok)
}

func isCTEListSlotWithContext(input string, start int, tracker *prefixSlotTracker) bool {
	if tracker != nil {
		return tracker.inWithCTE()
	}

	return isCTEListSlot(input, start)
}

func newKeywordBlockPlaceholderWithContext(
	e *extensions.TemplateElement,
	tok, body, input string,
	origStart, origEnd int,
	tracker *prefixSlotTracker,
) *placeholderInfo {
	w1, w2 := leadingSQLKeywords(body)
	if w1 == "" {
		return nil
	}

	if input != "" && isStatementOnlyLeadingKeyword(w1, w2, body) &&
		isStandaloneStatementSlotWithContext(input, origStart, origEnd, tracker) {
		semi := ";"
		if startsWithSemicolon(input[origEnd:]) {
			semi = ""
		}

		return &placeholderInfo{
			Element:     e,
			Token:       tok,
			Placeholder: "SELECT " + tok + semi,
			Recoverable: true,
			RevertKind:  revertSelectStmt,
		}
	}

	return keywordBlockPlaceholder(e, w1, w2, tok)
}

func isStatementOnlyLeadingKeyword(w1, w2, body string) bool {
	if isClauseOnlyBlockKeyword(w1, w2) {
		return false
	}

	switch w1 {
	case "SELECT", "WITH", "FROM":
		return strings.HasSuffix(body, ";") || !isSubqueryOnlyContext(w1)
	case "CREATE", "INSERT", "UPDATE", "DELETE", "MERGE", "DROP", "ALTER", "TRUNCATE",
		"DECLARE", "SET", "CALL", "EXPORT", "LOAD", "EXECUTE", "RAISE", "RETURN",
		"ASSERT", "BEGIN", "IF", "WHILE", "LOOP", "FOR", "REPEAT", "CASE",
		"GRANT", "REVOKE", "COMMIT", "ROLLBACK", "START":
		return true
	default:
		return strings.HasSuffix(body, ";")
	}
}

func isSubqueryOnlyContext(string) bool {
	return false
}

func isClauseOnlyBlockKeyword(w1, w2 string) bool {
	switch w1 {
	case "AND", "OR", "WHERE", "HAVING", "QUALIFY", "LIMIT", "UNION", "INTERSECT", "EXCEPT", "WHEN":
		return true
	case "GROUP", "ORDER":
		return w2 == "BY"
	default:
		return isJoinLeadingKeywords(w1, w2)
	}
}

type cteSlotState struct {
	inWithCTE      bool
	afterWith      bool
	inInsertTarget bool
	prevUpper      string
}

func isCTEListSlot(input string, start int) bool {
	if start <= 0 || start > len(input) {
		return false
	}

	stack := []cteSlotState{{}}
	tokens := syntax.Scan(input[:start])

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.IsTrivia() {
			continue
		}
		if tok.Kind == syntax.TokenJinjaBlockOpen {
			i = skipToJinjaClose(tokens, i, syntax.TokenJinjaBlockClose)

			continue
		}
		if tok.Kind == syntax.TokenJinjaExprOpen {
			i = skipToJinjaClose(tokens, i, syntax.TokenJinjaExprClose)
			cur := &stack[len(stack)-1]
			cur.afterWith = false
			cur.prevUpper = ""

			continue
		}

		stack = stepCTESlotToken(stack, input, tok)
	}

	return stack[len(stack)-1].inWithCTE
}

func skipToJinjaClose(tokens []syntax.Token, i int, closeKind syntax.TokenKind) int {
	for i+1 < len(tokens) && tokens[i].Kind != closeKind {
		i++
	}

	return i
}

func stepCTESlotToken(stack []cteSlotState, input string, tok syntax.Token) []cteSlotState {
	cur := &stack[len(stack)-1]

	switch tok.Kind {
	case syntax.TokenPunct:
		return stepCTESlotPunct(stack, tok.Text(input))
	case syntax.TokenOperator:
		cur.afterWith = false
		cur.prevUpper = tok.Text(input)
	case syntax.TokenIdent:
		upper := strings.ToUpper(tok.Text(input))
		switch upper {
		case "WITH":
			if isWithCTEPredecessor(cur.prevUpper) || cur.inInsertTarget {
				cur.inWithCTE = true
				cur.afterWith = true
			}
			cur.inInsertTarget = false
		case "RECURSIVE":
			cur.afterWith = false
		case "INSERT":
			cur.inWithCTE = false
			cur.afterWith = false
			cur.inInsertTarget = true
		case "SELECT", "UPDATE", "DELETE", "MERGE", "FROM", "VALUES":
			cur.inWithCTE = false
			cur.afterWith = false
			cur.inInsertTarget = false
		default:
			cur.afterWith = false
		}
		cur.prevUpper = upper
	default:
		cur.afterWith = false
		cur.prevUpper = ""
	}

	return stack
}

func isWithCTEPredecessor(prevUpper string) bool {
	switch prevUpper {
	case "", ";", "(", "|>", "AS", "BEGIN", "THEN", "ELSE", "DO", "LOOP", "REPEAT", ":":
		return true
	default:
		return false
	}
}

func stepCTESlotPunct(stack []cteSlotState, text string) []cteSlotState {
	cur := &stack[len(stack)-1]
	switch text {
	case "(":
		if cur.afterWith {
			// Inline WITH(...) expression, not a CTE clause.
			cur.inWithCTE = false
		}
		cur.afterWith = false
		cur.prevUpper = "("
		stack = append(stack, cteSlotState{})
	case ")":
		if len(stack) > 1 {
			stack = stack[:len(stack)-1]
		}
		stack[len(stack)-1].afterWith = false
		stack[len(stack)-1].prevUpper = ")"
	case ";":
		for k := range stack {
			stack[k] = cteSlotState{}
		}
	default:
		cur.afterWith = false
		cur.prevUpper = text
	}

	return stack
}

func looksLikeCTEEntry(body string) bool {
	s := strings.TrimSpace(strings.TrimPrefix(body, ","))
	s = strings.TrimSpace(s)
	if s == "" || !strings.Contains(s, "(") {
		return false
	}

	tokens := syntax.Scan(s)
	idx := skipCTENameTokens(tokens)
	if idx < 0 {
		return false
	}

	var rest []syntax.Token
	for i := idx; i < len(tokens) && len(rest) < 2; i++ {
		if !tokens[i].IsTrivia() {
			rest = append(rest, tokens[i])
		}
	}

	return len(rest) == 2 &&
		rest[0].Kind == syntax.TokenIdent &&
		strings.EqualFold(rest[0].Text(s), "AS") &&
		rest[1].Kind == syntax.TokenPunct &&
		rest[1].Text(s) == "("
}

func skipCTENameTokens(tokens []syntax.Token) int {
	if len(tokens) == 0 {
		return -1
	}

	i := 0
	lastEnd := int32(0)
	consumed := false

	for i < len(tokens) {
		tok := tokens[i]
		if consumed && tok.Start != lastEnd {
			break
		}

		switch tok.Kind {
		case syntax.TokenIdent, syntax.TokenBacktickIdent:
			if consumed && tok.Kind == syntax.TokenBacktickIdent {
				return -1
			}
			lastEnd = tok.End
			consumed = true
			i++
		case syntax.TokenJinjaExprOpen:
			closeIdx := skipToJinjaClose(tokens, i, syntax.TokenJinjaExprClose)
			if tokens[closeIdx].Kind != syntax.TokenJinjaExprClose {
				return -1
			}
			lastEnd = tokens[closeIdx].End
			consumed = true
			i = closeIdx + 1
		default:
			if !consumed {
				return -1
			}

			return i
		}
	}

	if !consumed {
		return -1
	}

	return i
}

func keywordBlockPlaceholder(e *extensions.TemplateElement, w1, w2, tok string) *placeholderInfo {
	switch w1 {
	case "SELECT", "WITH":
		return &placeholderInfo{
			Element:      e,
			Token:        tok,
			Placeholder:  "SELECT " + tok,
			Recoverable:  true,
			RevertKind:   revertPrefixKeywords,
			PrefixTokens: []string{"SELECT"},
		}
	case "AND", "OR", "WHERE", "HAVING", "QUALIFY":
		return &placeholderInfo{
			Element:      e,
			Token:        tok,
			Placeholder:  w1 + " " + tok,
			Recoverable:  true,
			RevertKind:   revertPrefixKeywords,
			PrefixTokens: []string{w1},
		}
	case "GROUP":
		if w2 == "BY" {
			return &placeholderInfo{
				Element:      e,
				Token:        tok,
				Placeholder:  "GROUP BY " + tok,
				Recoverable:  true,
				RevertKind:   revertPrefixKeywords,
				PrefixTokens: []string{"GROUP", "BY"},
			}
		}
	case "ORDER":
		if w2 == "BY" {
			return &placeholderInfo{
				Element:      e,
				Token:        tok,
				Placeholder:  "ORDER BY " + tok,
				Recoverable:  true,
				RevertKind:   revertPrefixKeywords,
				PrefixTokens: []string{"ORDER", "BY"},
			}
		}
	case "LIMIT":
		return &placeholderInfo{
			Element:      e,
			Token:        tok,
			Placeholder:  "LIMIT @" + tok,
			Recoverable:  true,
			RevertKind:   revertPrefixKeywords,
			PrefixTokens: []string{"LIMIT"},
			IsParam:      true,
		}
	case "UNION", "INTERSECT", "EXCEPT":
		return &placeholderInfo{
			Element:      e,
			Token:        tok,
			Placeholder:  "UNION ALL SELECT " + tok,
			Recoverable:  true,
			RevertKind:   revertPrefixKeywords,
			PrefixTokens: []string{"UNION", "ALL", "SELECT"},
		}
	case "WHEN":
		return &placeholderInfo{
			Element:     e,
			Token:       tok,
			Placeholder: "WHEN " + tok + " THEN " + tok,
			Recoverable: true,
			RevertKind:  revertWhenThen,
		}
	default:
		if isJoinLeadingKeywords(w1, w2) {
			return &placeholderInfo{
				Element:      e,
				Token:        tok,
				Placeholder:  "CROSS JOIN " + tok,
				Recoverable:  true,
				RevertKind:   revertPrefixKeywords,
				PrefixTokens: []string{"CROSS", "JOIN"},
			}
		}
	}

	return nil
}

func isJoinLeadingKeywords(w1, w2 string) bool {
	if w1 == "JOIN" {
		return true
	}

	switch w1 {
	case "INNER", "LEFT", "RIGHT", "FULL", "CROSS":
		return w2 == "JOIN" || w2 == "OUTER"
	}

	return false
}

const (
	// maxTemplateBlockNestingDepth caps recursive unwrapping of nested
	// {% if %}/{% for %} blocks in extractTemplateBlockBody. Blocks nested
	// deeper than this limit fall back to an opaque inline placeholder.
	maxTemplateBlockNestingDepth = 32
	// maxTemplateBlockUnwrapSteps bounds total branch unwrapping work across
	// branching trees of empty control blocks.
	maxTemplateBlockUnwrapSteps = 64
)

// extractTemplateBlockBody returns the trimmed SQL body of the first non-empty
// top-level branch inside a Jinja2 {% if %} or {% for %} block, unwrapping
// nested control blocks up to maxTemplateBlockNestingDepth.
func extractTemplateBlockBody(img string) string {
	tokens := syntax.Scan(img)

	return extractTemplateBlockBodyTokens(img, tokens, 0, len(tokens))
}

func extractTemplateBlockBodyTokens(img string, tokens []syntax.Token, lo, hi int) string {
	steps := 0
	body, _ := unwrapTemplateBlockBody(img, tokens, lo, hi, 1, &steps)

	return body
}

func unwrapTemplateBlockBody(
	img string,
	tokens []syntax.Token,
	lo, hi int,
	nestDepth int,
	steps *int,
) (string, bool) {
	if nestDepth > maxTemplateBlockNestingDepth || *steps >= maxTemplateBlockUnwrapSteps {
		return "", true
	}
	*steps++

	blockDepth := 0
	bodyStartTok := -1
	bodyStartByte := -1

	for i := lo; i < hi; i++ {
		tok := tokens[i]
		if tok.Kind == syntax.TokenComment && blockDepth > 0 {
			var foundBody string
			var found, hitLimit bool
			syntax.WalkLineCommentJinjaTags(img, tok, func(tag syntax.LineCommentJinjaTag) bool {
				body, done, lim := advanceBlockBranchComment(
					img, tag.Keyword, tag.Start, tag.End,
					&blockDepth, &bodyStartTok, &bodyStartByte, nestDepth, steps,
				)
				if done {
					foundBody = body
					found = true
					hitLimit = lim

					return false
				}

				return true
			})
			if found {
				return foundBody, hitLimit
			}

			continue
		}
		if tok.Kind != syntax.TokenJinjaBlockOpen {
			continue
		}

		tagStart := int(tok.Start)
		endIdx, kw := readTemplateTagEndAndKeyword(img, tokens, i)
		tagEnd := int(tokens[endIdx].End)

		if body, done, lim := advanceBlockBranchTokens(
			img, tokens, kw, i, endIdx, tagStart, tagEnd,
			&blockDepth, &bodyStartTok, &bodyStartByte, nestDepth, steps,
		); done {
			return body, lim
		}

		i = endIdx
	}

	return "", false
}

func readTemplateTagEndAndKeyword(img string, tokens []syntax.Token, openIdx int) (endIdx int, kw string) {
	endIdx = openIdx

	for i := openIdx + 1; i < len(tokens); i++ {
		tok := tokens[i]
		endIdx = i

		switch tok.Kind {
		case syntax.TokenJinjaBlockClose:
			return endIdx, kw
		case syntax.TokenJinjaTagKeyword, syntax.TokenJinjaIdent, syntax.TokenJinjaKeyword:
			if kw == "" {
				kw = strings.ToLower(tok.Text(img))
			}
		default:
			if tok.Mode != syntax.ModeJinjaTag {
				return i - 1, kw
			}
		}
	}

	return endIdx, kw
}

func advanceBlockBranchTokens(
	img string,
	tokens []syntax.Token,
	kw string,
	openIdx, endIdx, tagStart, tagEnd int,
	blockDepth, bodyStartTok, bodyStartByte *int,
	nestDepth int,
	steps *int,
) (string, bool, bool) {
	switch kw {
	case "if", "for":
		*blockDepth++
		if *blockDepth == 1 {
			*bodyStartTok = endIdx + 1
			*bodyStartByte = tagEnd
		}
	case "elif", "else":
		if *blockDepth == 1 && *bodyStartByte >= 0 {
			body, hitLimit := evalBranchBody(img, tokens, *bodyStartTok, openIdx, *bodyStartByte, tagStart, nestDepth, steps)
			if hitLimit || body != "" {
				return body, true, hitLimit
			}

			*bodyStartTok = endIdx + 1
			*bodyStartByte = tagEnd
		}
	case "endif", "endfor":
		if *blockDepth == 1 && *bodyStartByte >= 0 {
			body, hitLimit := evalBranchBody(img, tokens, *bodyStartTok, openIdx, *bodyStartByte, tagStart, nestDepth, steps)

			return body, true, hitLimit
		}

		if *blockDepth > 0 {
			*blockDepth--
		}
	}

	return "", false, false
}

func advanceBlockBranchComment(
	img, kw string,
	tagStart, tagEnd int,
	blockDepth, bodyStartTok, bodyStartByte *int,
	nestDepth int,
	steps *int,
) (string, bool, bool) {
	switch kw {
	case "if", "for":
		*blockDepth++
		if *blockDepth == 1 {
			*bodyStartTok = -1
			*bodyStartByte = tagEnd
		}
	case "elif", "else":
		if *blockDepth == 1 && *bodyStartByte >= 0 {
			body, hitLimit := trimTemplateBodySQLDepth(img[*bodyStartByte:tagStart], nestDepth, steps)
			if hitLimit || body != "" {
				return body, true, hitLimit
			}

			*bodyStartTok = -1
			*bodyStartByte = tagEnd
		}
	case "endif", "endfor":
		if *blockDepth == 1 && *bodyStartByte >= 0 {
			body, hitLimit := trimTemplateBodySQLDepth(img[*bodyStartByte:tagStart], nestDepth, steps)

			return body, true, hitLimit
		}

		if *blockDepth > 0 {
			*blockDepth--
		}
	}

	return "", false, false
}

func evalBranchBody(
	img string,
	tokens []syntax.Token,
	bodyStartTok, bodyEndTok, bodyStartByte, bodyEndByte int,
	nestDepth int,
	steps *int,
) (string, bool) {
	if bodyStartTok >= 0 {
		return trimTemplateBodyTokens(img, tokens, bodyStartTok, bodyEndTok, nestDepth, steps)
	}

	return trimTemplateBodySQLDepth(img[bodyStartByte:bodyEndByte], nestDepth, steps)
}

func trimTemplateBodySQLDepth(s string, nestDepth int, steps *int) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}

	tokens := syntax.Scan(s)
	if len(tokens) == 0 {
		return "", false
	}

	return trimTemplateBodyTokens(s, tokens, 0, len(tokens), nestDepth, steps)
}

func trimTemplateBodyTokens(
	s string,
	tokens []syntax.Token,
	lo, hi int,
	nestDepth int,
	steps *int,
) (string, bool) {
	if lo >= hi {
		return "", false
	}

	lead := skipLeadingBodyTriviaRange(s, tokens, lo, hi)
	if lead >= hi {
		return "", false
	}

	tail := skipTrailingBodyTriviaRange(s, tokens, lead, hi)
	if tail < lead {
		return "", false
	}

	if tokens[lead].Kind == syntax.TokenJinjaBlockOpen &&
		tokens[tail].Kind == syntax.TokenJinjaBlockClose &&
		isSingleClosedControlBlock(s, tokens[lead:tail+1]) {
		return unwrapTemplateBlockBody(s, tokens, lead, tail+1, nestDepth+1, steps)
	}

	return strings.TrimSpace(s[tokens[lead].Start:tokens[tail].End]), false
}

func readTemplateTagEndInfo(src string, tokens []syntax.Token, openIdx int) (endIdx int, kw string, hasAssign bool) {
	endIdx = openIdx
	depth := 0
	for i := openIdx + 1; i < len(tokens); i++ {
		tok := tokens[i]
		endIdx = i
		switch tok.Kind {
		case syntax.TokenJinjaBlockClose:
			return endIdx, kw, hasAssign
		case syntax.TokenJinjaTagKeyword, syntax.TokenJinjaIdent, syntax.TokenJinjaKeyword:
			if kw == "" {
				kw = strings.ToLower(tok.Text(src))
			}
		case syntax.TokenJinjaPunct:
			switch tok.Text(src) {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				if depth > 0 {
					depth--
				}
			}
		case syntax.TokenJinjaOperator:
			if depth == 0 && tok.Text(src) == "=" {
				hasAssign = true
			}
		default:
			if tok.Mode != syntax.ModeJinjaTag {
				return i - 1, kw, hasAssign
			}
		}
	}

	return endIdx, kw, hasAssign
}

func isTriviaTemplateTag(kw string, hasAssign bool) (standalone, blockOpener bool, closer string) {
	switch kw {
	case "set":
		if hasAssign {
			return true, false, ""
		}

		return false, true, "endset"
	case "do", "import", "from", "include", "extends", "break", "continue", "print", "debug":
		return true, false, ""
	case "macro":
		return false, true, "endmacro"
	case "raw":
		return false, true, "endraw"
	case "filter":
		return false, true, "endfilter"
	case "call":
		return false, true, "endcall"
	case "with":
		return false, true, "endwith"
	case "block":
		return false, true, "endblock"
	default:
		return false, false, ""
	}
}

func skipLeadingBodyTriviaRange(s string, tokens []syntax.Token, lo, hi int) int {
	i := lo
	for i < hi {
		tok := tokens[i]
		if tok.IsTrivia() {
			i++

			continue
		}
		if tok.Kind != syntax.TokenJinjaBlockOpen {
			break
		}

		endIdx, kw, hasAssign := readTemplateTagEndInfo(s, tokens[:hi], i)
		standalone, blockOpener, closer := isTriviaTemplateTag(kw, hasAssign)
		if standalone {
			i = endIdx + 1

			continue
		}
		if blockOpener {
			if closeEnd := findMatchingBlockCloserEnd(s, tokens[:hi], endIdx+1, kw, closer); closeEnd >= 0 {
				i = closeEnd + 1

				continue
			}
		}

		break
	}

	return i
}

func findMatchingBlockCloserEnd(s string, tokens []syntax.Token, from int, opener, closer string) int {
	depth := 1
	for i := from; i < len(tokens); i++ {
		if tokens[i].Kind != syntax.TokenJinjaBlockOpen {
			continue
		}
		endIdx, kw, hasAssign := readTemplateTagEndInfo(s, tokens, i)
		if kw == opener && (opener != "set" || !hasAssign) {
			depth++
		} else if kw == closer {
			depth--
			if depth == 0 {
				return endIdx
			}
		}
		i = endIdx
	}

	return -1
}

func skipTrailingBodyTriviaRange(s string, tokens []syntax.Token, lead, hi int) int {
	j := hi - 1
	for j >= lead {
		tok := tokens[j]
		if tok.IsTrivia() {
			j--

			continue
		}
		if tok.Kind != syntax.TokenJinjaBlockClose {
			break
		}

		openIdx := findBlockOpenBackward(tokens, lead, j)
		if openIdx < lead {
			break
		}

		_, kw, hasAssign := readTemplateTagEndInfo(s, tokens[:hi], openIdx)
		standalone, _, _ := isTriviaTemplateTag(kw, hasAssign)
		if standalone {
			j = openIdx - 1

			continue
		}
		if opener, ok := triviaCloserToOpener(kw); ok {
			if openerIdx := findMatchingBlockOpenerStart(s, tokens[:hi], lead, openIdx-1, opener, kw); openerIdx >= lead {
				j = openerIdx - 1

				continue
			}
		}

		break
	}

	return j
}

func findBlockOpenBackward(tokens []syntax.Token, lead, closeIdx int) int {
	for i := closeIdx - 1; i >= lead; i-- {
		if tokens[i].Kind == syntax.TokenJinjaBlockOpen {
			return i
		}
		if tokens[i].Mode != syntax.ModeJinjaTag {
			return -1
		}
	}

	return -1
}

func triviaCloserToOpener(closer string) (string, bool) {
	switch closer {
	case "endset":
		return "set", true
	case "endmacro":
		return "macro", true
	case "endraw":
		return "raw", true
	case "endfilter":
		return "filter", true
	case "endcall":
		return "call", true
	case "endwith":
		return "with", true
	case "endblock":
		return "block", true
	default:
		return "", false
	}
}

func findMatchingBlockOpenerStart(s string, tokens []syntax.Token, lead, from int, opener, closer string) int {
	depth := 1
	for i := from; i >= lead; i-- {
		if tokens[i].Kind != syntax.TokenJinjaBlockClose {
			continue
		}
		openIdx := findBlockOpenBackward(tokens, lead, i)
		if openIdx < lead {
			return -1
		}
		_, kw, hasAssign := readTemplateTagEndInfo(s, tokens, openIdx)
		if kw == closer {
			depth++
		} else if kw == opener && (opener != "set" || !hasAssign) {
			depth--
			if depth == 0 {
				return openIdx
			}
		}
		i = openIdx
	}

	return -1
}

func isSingleClosedControlBlock(s string, slice []syntax.Token) bool {
	if len(slice) < 2 || slice[0].Kind != syntax.TokenJinjaBlockOpen || slice[len(slice)-1].Kind != syntax.TokenJinjaBlockClose {
		return false
	}

	depth := 0
	for i := 0; i < len(slice); i++ {
		if slice[i].Kind != syntax.TokenJinjaBlockOpen {
			continue
		}
		endIdx, kw, _ := readTemplateTagEndInfo(s, slice, i)
		switch kw {
		case "if", "for":
			depth++
		case "endif", "endfor":
			depth--
			if depth == 0 {
				return endIdx == len(slice)-1
			}
			if depth < 0 {
				return false
			}
		}
		i = endIdx
	}

	return false
}

func leadingSQLKeywords(s string) (string, string) {
	w1, rest := nextSQLWord(s)
	if w1 == "" {
		return "", ""
	}

	w2, _ := nextSQLWord(rest)

	return strings.ToUpper(w1), strings.ToUpper(w2)
}

func nextSQLWord(s string) (string, string) {
	s = strings.TrimSpace(s)
	if len(s) == 0 || !isAlphaByte(s[0]) {
		return "", s
	}

	end := 1
	for end < len(s) && isIdentByte(s[end]) {
		end++
	}

	return s[:end], s[end:]
}

func isAlphaByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isIdentByte(b byte) bool {
	return isAlphaByte(b) || (b >= '0' && b <= '9') || b == '_'
}
