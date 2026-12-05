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

// hasPrefixFoldASCII reports whether s starts with lowerPrefix using ASCII
// case-folding without allocating. lowerPrefix must be lowercase ASCII.
func hasPrefixFoldASCII(s, lowerPrefix string) bool {
	if len(s) < len(lowerPrefix) {
		return false
	}

	for i := range len(lowerPrefix) {
		if toLowerASCIIByte(s[i]) != lowerPrefix[i] {
			return false
		}
	}

	return true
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
		r = newControlBlockPlaceholder(e, tok)
	case ast.TemplateVariable, ast.TemplateRawBlock:
		t.counter++
		tok := t.makeName()

		atColZero := e.AtLineBegin() && (input == "" || e.Start <= 0 || (e.Start <= len(input) && input[e.Start-1] == '\n'))
		if atColZero && e.AtLineEnd() && isStandaloneStatementSlot(input, e.Start, e.End) {
			r = &placeholderInfo{
				Element:     e,
				Token:       tok,
				Placeholder: "SELECT " + tok + ";",
				Recoverable: true,
				RevertKind:  revertSelectStmt,
			}
		} else {
			r = newInlinePlaceholder(e, tok)
		}
	case ast.TemplateSetBlock, ast.TemplateMacroBlock, ast.TemplateCallBlock, ast.TemplateDoBlock:
		t.counter++
		tok := t.makeName()

		if e.AtLineBegin() && e.AtLineEnd() && isStandaloneStatementSlot(input, e.Start, e.End) {
			r = &placeholderInfo{
				Element:     e,
				Token:       tok,
				Placeholder: "SET " + tok + " = 1;",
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
		if b != '\n' {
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
	for i, e := range elems {
		ph := t.newWithInput(e, input)
		oldEnd := e.End

		var delta int

		input, delta = ph.applyWithDelta(input)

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

func (t *templatePlaceholders) makeName() string {
	return t.prefix + strconv.Itoa(t.counter) + "__"
}

func (p *placeholderInfo) applyWithDelta(input string) (string, int) {
	start, end := p.Element.Start, p.Element.End
	size := end - start
	p.Original = input[start:end]

	rep := p.Placeholder
	if p.Recoverable && len(rep) > 0 {
		if start > 0 && isIdentByte(input[start-1]) && isIdentByte(rep[0]) {
			rep = " " + rep
		}

		if len(rep) >= size && end < len(input) && isIdentByte(input[end]) && isIdentByte(rep[len(rep)-1]) {
			rep += " "
		}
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
		if !t.couldBePlaceholder(tok.Kind, txt) {
			continue
		}

		if ph, ok := byKey[strings.ToLower(txt)]; ok {
			rev.revertAt(ni, ph)
		}
	}

	return applyTemplateEdits(result, rev.edits)
}

func (t *templatePlaceholders) couldBePlaceholder(kind syntax.TokenKind, txt string) bool {
	if kind == syntax.TokenParam {
		return len(txt) > len(t.prefix) && txt[0] == '@' && hasPrefixFoldASCII(txt[1:], t.prefix)
	}

	return hasPrefixFoldASCII(txt, t.prefix)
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
	if !strings.Contains(ws, "\n") {
		ws = " "
	}

	r.edits = append(r.edits, templateEdit{start: int(commaTok.Start), end: int(tok.End), replacement: ws + ph.Original})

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
	if r.matchAt(ni+1, ";") {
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
	if r.matchAt(ni+3, ";") {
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

	for lineStart > 0 && s[lineStart-1] != '\n' {
		lineStart--
	}

	indentEnd := lineStart
	for indentEnd < offset && (s[indentEnd] == ' ' || s[indentEnd] == '\t') {
		indentEnd++
	}

	return s[lineStart:indentEnd]
}

func newControlBlockPlaceholder(e *extensions.TemplateElement, tok string) *placeholderInfo {
	body := extractTemplateBlockBody(e.Image)
	if body == "" {
		return newInlinePlaceholder(e, tok)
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

	if ph := newKeywordBlockPlaceholder(e, tok, body); ph != nil {
		return ph
	}

	return newInlinePlaceholder(e, tok)
}

func newKeywordBlockPlaceholder(
	e *extensions.TemplateElement,
	tok, body string,
) *placeholderInfo {
	w1, w2 := leadingSQLKeywords(body)
	if w1 == "" {
		return nil
	}

	return keywordBlockPlaceholder(e, w1, w2, tok)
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
		if tokens[i].Kind != syntax.TokenJinjaBlockOpen {
			continue
		}

		tagStart := int(tokens[i].Start)
		endIdx, kw := readTemplateTagEndAndKeyword(img, tokens, i)
		tagEnd := int(tokens[endIdx].End)

		if body, done := advanceBlockBranch(img, kw, tagStart, tagEnd, &depth, &bodyStart); done {
			return body
		}

		i = endIdx
	}

	return ""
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

func jinjaTagKeyword(tag string) string {
	inner := strings.TrimPrefix(tag, "{%")
	inner = strings.TrimSuffix(inner, "%}")
	if len(inner) > 0 && (inner[0] == '-' || inner[0] == '+') {
		inner = inner[1:]
	}

	if len(inner) > 0 && (inner[len(inner)-1] == '-' || inner[len(inner)-1] == '+') {
		inner = inner[:len(inner)-1]
	}

	fields := strings.Fields(inner)
	if len(fields) == 0 {
		return ""
	}

	return strings.ToLower(fields[0])
}

func trimTemplateBodySQL(s string) string {
	for {
		s = strings.TrimSpace(s)
		next, stripped := stripLeadingTrivia(s)
		if !stripped {
			break
		}

		s = next
	}

	return strings.TrimSpace(s)
}

func stripLeadingTrivia(s string) (string, bool) {
	switch {
	case strings.HasPrefix(s, "{#"):
		if idx := strings.Index(s[2:], "#}"); idx >= 0 {
			return s[idx+4:], true
		}
	case strings.HasPrefix(s, "{%"):
		tagEnd := findJinjaTagEnd(s)
		if tagEnd > 0 && jinjaTagKeyword(s[:tagEnd]) == "set" {
			return s[tagEnd:], true
		}
	case strings.HasPrefix(s, "/*"):
		if idx := strings.Index(s[2:], "*/"); idx >= 0 {
			return s[idx+4:], true
		}
	case strings.HasPrefix(s, "--"), strings.HasPrefix(s, "#"), strings.HasPrefix(s, "//"):
		if _, after, ok := strings.Cut(s, "\n"); ok {
			return after, true
		}

		return "", true
	}

	return s, false
}

// findJinjaTagEnd returns the byte offset immediately after the closing "%}" of
// a Jinja tag starting at s[0:], respecting single- and double-quoted strings
// inside the tag (e.g. '%}' inside quotes), or -1 if unclosed.
func findJinjaTagEnd(s string) int {
	var quote byte

	for i := 2; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == '\\' && i+1 < len(s) {
				i++

				continue
			}

			if ch == quote {
				quote = 0
			}

			continue
		}

		switch ch {
		case '\'', '"':
			quote = ch
		case '%':
			if i+1 < len(s) && s[i+1] == '}' {
				return i + 2
			}
		default:
		}
	}

	return -1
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
