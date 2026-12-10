package formatter

import (
	"fmt"
	"slices"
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
	var r *placeholderInfo

	switch e.Kind {
	case ast.TemplateComment:
		r = &placeholderInfo{
			Element:     e,
			Placeholder: eraseNonNewlines(e.Image),
			Recoverable: false,
			RevertKind:  revertNone,
		}
	case ast.TemplateForBlock, ast.TemplateIfBlock:
		t.counter++
		tok := t.makeName()
		r = newControlBlockPlaceholderWithInput(e, tok, input)
	case ast.TemplateVariable, ast.TemplateRawBlock:
		t.counter++
		tok := t.makeName()

		if e.AtLineBegin() && isStandaloneStatementSlot(input, e.Start, e.End) &&
			(e.AtLineEnd() || onlyTriviaToLineEnd(input[e.End:])) {
			semi := ";"
			if startsWithSemicolon(input[e.End:]) {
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

		if e.AtLineBegin() && isStandaloneStatementSlot(input, e.Start, e.End) &&
			(e.AtLineEnd() || onlyTriviaToLineEnd(input[e.End:])) {
			semi := ";"
			if startsWithSemicolon(input[e.End:]) {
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

func startsWithClauseContinuation(suffix string) bool {
	if suffix == "" {
		return false
	}

	for _, tok := range syntax.Scan(suffix) {
		if tok.IsTrivia() {
			continue
		}

		return isClauseContinuationToken(suffix, tok)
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

func isClauseContinuationToken(src string, tok syntax.Token) bool {
	switch tok.Kind {
	case syntax.TokenOperator:
		return true
	case syntax.TokenPunct:
		switch tok.Text(src) {
		case ",", ")", "]", ".":
			return true
		default:
			return false
		}
	case syntax.TokenIdent:
		switch strings.ToUpper(tok.Text(src)) {
		case "FROM", "WHERE", "GROUP", "HAVING", "QUALIFY", "ORDER", "LIMIT",
			"WINDOW", "UNION", "INTERSECT", "EXCEPT", "JOIN", "INNER", "LEFT",
			"RIGHT", "FULL", "CROSS", "ON", "USING", "AS", "AND", "OR":
			return true
		default:
			return false
		}
	default:
		return false
	}
}

func startsWithSemicolon(suffix string) bool {
	for _, tok := range syntax.Scan(suffix) {
		if tok.IsTrivia() {
			continue
		}

		return tok.Kind == syntax.TokenPunct && tok.Text(suffix) == ";"
	}

	return false
}

func onlyTriviaToLineEnd(suffix string) bool {
	for _, tok := range syntax.Scan(suffix) {
		if tok.Kind == syntax.TokenNewline {
			return true
		}
		if !tok.IsTrivia() {
			return false
		}
	}

	return true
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
// short template element expands to a longer placeholder.
func (t *templatePlaceholders) ApplyAll(
	input string,
	elems []*extensions.TemplateElement,
	comms []*extensions.Comment,
) string {
	cumDelta := 0
	for i, e := range elems {
		origStart := e.Start - cumDelta
		origEnd := e.End - cumDelta
		preStart := e.Start
		ph := t.newWithInput(e, input)
		oldEnd := e.End

		var delta int

		input, delta = ph.applyWithDelta(input)
		ph.OrigStart = origStart
		ph.OrigEnd = origEnd
		ph.PreStart = preStart
		ph.PreEnd = oldEnd + delta
		cumDelta += delta

		if delta != 0 {
			for j := i + 1; j < len(elems); j++ {
				elems[j].Start += delta
				elems[j].End += delta
			}

			for _, c := range comms {
				if c.Start >= oldEnd {
					c.Start += delta
					c.End += delta
				}
			}
		}
	}

	return input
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

func (p *placeholderInfo) applyWithDelta(input string) (string, int) {
	start, end := p.Element.Start, p.Element.End
	size := end - start
	p.Original = input[start:end]

	rep := p.Placeholder
	compositeCont := p.RevertKind == revertInline && p.Element.Kind == ast.TemplateVariable
	if p.Recoverable && len(rep) > 0 && !compositeCont {
		if start > 0 && isIdentByte(input[start-1]) && isIdentByte(rep[0]) {
			rep = " " + rep
		}

		if len(rep) >= size && end < len(input) && isIdentByte(input[end]) && isIdentByte(rep[len(rep)-1]) {
			rep += " "
		}
	}

	if compositeCont && len(rep) < size && end < len(input) &&
		(isIdentByte(input[end]) || strings.HasPrefix(input[end:], "{{")) {
		delta := len(rep) - size

		return input[:start] + rep + input[end:], delta
	}

	if len(rep) <= size {
		pad := strings.Repeat(" ", size-len(rep))

		return input[:start] + rep + pad + input[end:], 0
	}

	delta := len(rep) - size

	return input[:start] + rep + input[end:], delta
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
		if ph, ok := byKey[strings.ToLower(txt)]; ok {
			rev.revertAt(ni, ph)

			continue
		}

		if containsFoldASCII(txt, t.prefix) {
			rev.revertCompositeInline(tok, txt, t.prefix, byKey)
		}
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

func newControlBlockPlaceholderWithInput(e *extensions.TemplateElement, tok, input string) *placeholderInfo {
	body := extractTemplateBlockBody(e.Image)
	if body == "" {
		return newInlinePlaceholder(e, tok)
	}

	if input != "" && isCTEListSlot(input, e.Start) && looksLikeCTEEntry(body) {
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

	if ph := newKeywordBlockPlaceholderWithInput(e, tok, body, input); ph != nil {
		return ph
	}

	return newInlinePlaceholder(e, tok)
}

func newKeywordBlockPlaceholderWithInput(
	e *extensions.TemplateElement,
	tok, body, input string,
) *placeholderInfo {
	w1, w2 := leadingSQLKeywords(body)
	if w1 == "" {
		return nil
	}

	if input != "" && isStatementOnlyLeadingKeyword(w1, w2, body) &&
		isStandaloneStatementSlot(input, e.Start, e.End) {
		semi := ";"
		if startsWithSemicolon(input[e.End:]) {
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
	if s == "" {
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

// extractTemplateBlockBody returns the trimmed SQL body of the first non-empty
// top-level branch inside a Jinja2 {% if %} or {% for %} block.
func extractTemplateBlockBody(img string) string {
	tokens := syntax.Scan(img)
	depth := 0
	bodyStart := -1

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Kind == syntax.TokenComment && depth > 0 {
			for _, tag := range scanLineCommentTags(img, tok) {
				if body, done := advanceBlockBranch(img, tag.kw, tag.start, tag.end, &depth, &bodyStart); done {
					return body
				}
			}

			continue
		}
		if tok.Kind != syntax.TokenJinjaBlockOpen {
			continue
		}

		tagStart := int(tok.Start)
		endIdx, kw := readTemplateTagEndAndKeyword(img, tokens, i)
		tagEnd := int(tokens[endIdx].End)

		if body, done := advanceBlockBranch(img, kw, tagStart, tagEnd, &depth, &bodyStart); done {
			return body
		}

		i = endIdx
	}

	return ""
}

type commentTemplateTag struct {
	start int
	end   int
	kw    string
}

func scanLineCommentTags(src string, tok syntax.Token) []commentTemplateTag {
	if tok.Kind != syntax.TokenComment || tok.Start >= tok.End || int(tok.End) > len(src) {
		return nil
	}
	limit := int(tok.End)
	img := src[tok.Start:limit]
	if (img[0] != '#' && !strings.HasPrefix(img, "--") && !strings.HasPrefix(img, "//")) || !strings.Contains(img, "{%") {
		return nil
	}

	pos := int(tok.Start) + 1
	if img[0] != '#' {
		pos++
	}

	var tags []commentTemplateTag
	for pos < limit {
		if src[pos] != '{' || pos+1 >= limit {
			pos++

			continue
		}

		tag, nextPos, ok := stepLineCommentJinja(src, pos, limit)
		if !ok {
			return tags
		}
		if tag.end > tag.start {
			tags = append(tags, tag)
		}
		pos = nextPos
	}

	return tags
}

func stepLineCommentJinja(src string, pos, limit int) (commentTemplateTag, int, bool) {
	switch src[pos+1] {
	case '#':
		closeRel := strings.Index(src[pos+2:limit], "#}")
		if closeRel < 0 {
			return commentTemplateTag{}, pos, false
		}

		return commentTemplateTag{}, pos + 2 + closeRel + 2, true
	case '{':
		sub := syntax.Scan(src[pos:limit])
		endIdx := skipToJinjaClose(sub, 0, syntax.TokenJinjaExprClose)

		return commentTemplateTag{}, pos + int(sub[endIdx].End), true
	case '%':
		sub := syntax.Scan(src[pos:limit])
		endIdx, kw := readTemplateTagEndAndKeyword(src[pos:limit], sub, 0)
		if sub[endIdx].Kind != syntax.TokenJinjaBlockClose {
			return commentTemplateTag{}, pos, false
		}
		tagEnd := pos + int(sub[endIdx].End)

		return commentTemplateTag{start: pos, end: tagEnd, kw: kw}, tagEnd, true
	default:
		return commentTemplateTag{}, pos + 1, true
	}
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

func advanceBlockBranch(
	img, kw string,
	tagStart, tagEnd int,
	depth, bodyStart *int,
) (string, bool) {
	switch kw {
	case "if", "for":
		*depth++
		if *depth == 1 {
			*bodyStart = tagEnd
		}
	case "elif", "else":
		if *depth == 1 && *bodyStart >= 0 {
			if body := trimTemplateBodySQL(img[*bodyStart:tagStart]); body != "" {
				return body, true
			}

			*bodyStart = tagEnd
		}
	case "endif", "endfor":
		if *depth == 1 && *bodyStart >= 0 {
			return trimTemplateBodySQL(img[*bodyStart:tagStart]), true
		}

		if *depth > 0 {
			*depth--
		}
	}

	return "", false
}

func trimTemplateBodySQL(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}

	tokens := syntax.Scan(s)
	if len(tokens) == 0 {
		return ""
	}

	lead := skipLeadingBodyTrivia(s, tokens)
	if lead >= len(tokens) {
		return ""
	}

	tail := skipTrailingBodyTrivia(s, tokens, lead)
	if tail < lead {
		return ""
	}

	trimmed := strings.TrimSpace(s[tokens[lead].Start:tokens[tail].End])
	if trimmed == "" {
		return ""
	}

	if tokens[lead].Kind == syntax.TokenJinjaBlockOpen && isSingleClosedControlBlock(s, tokens[lead:tail+1]) {
		return extractTemplateBlockBody(trimmed)
	}

	return trimmed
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

func skipLeadingBodyTrivia(s string, tokens []syntax.Token) int {
	i := 0
	for i < len(tokens) {
		tok := tokens[i]
		if tok.IsTrivia() {
			i++

			continue
		}
		if tok.Kind != syntax.TokenJinjaBlockOpen {
			break
		}

		endIdx, kw, hasAssign := readTemplateTagEndInfo(s, tokens, i)
		standalone, blockOpener, closer := isTriviaTemplateTag(kw, hasAssign)
		if standalone {
			i = endIdx + 1

			continue
		}
		if blockOpener {
			if closeEnd := findMatchingBlockCloserEnd(s, tokens, endIdx+1, kw, closer); closeEnd >= 0 {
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

func skipTrailingBodyTrivia(s string, tokens []syntax.Token, lead int) int {
	j := len(tokens) - 1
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

		_, kw, hasAssign := readTemplateTagEndInfo(s, tokens, openIdx)
		standalone, _, _ := isTriviaTemplateTag(kw, hasAssign)
		if standalone {
			j = openIdx - 1

			continue
		}
		if opener, ok := triviaCloserToOpener(kw); ok {
			if openerIdx := findMatchingBlockOpenerStart(s, tokens, lead, openIdx-1, opener, kw); openerIdx >= lead {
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
