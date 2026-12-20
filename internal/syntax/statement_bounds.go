package syntax

import "slices"

// StatementBounds returns the byte bounds [start, end) of the top-level
// statements of src, in source order: each runs from its first to its last
// non-trivia token, so comments around a statement and its terminating ';'
// are outside it, and empty statements are left out. tokens must be Scan(src);
// when nil, StatementBounds scans src itself.
func StatementBounds(src string, tokens []Token) [][2]int {
	if src == "" {
		return nil
	}

	if tokens == nil {
		tokens = Scan(src)
	}

	spans := SplitStatements(src, tokens)
	out := make([][2]int, 0, len(spans))

	for _, sp := range spans {
		if start, end := trimStatementBounds(src, tokens, sp); start < end {
			out = append(out, [2]int{start, end})
		}
	}

	return out
}

// EachStatementBound calls yield with the bounds StatementBounds returns, in
// the same order, without holding the statements in between. tokens must be
// Scan(src); when nil, EachStatementBound scans src itself.
func EachStatementBound(src string, tokens []Token, yield func(start, end int)) {
	if src == "" {
		return
	}

	if tokens == nil {
		tokens = Scan(src)
	}

	sp := stmtSplitter{
		src:         src,
		tokens:      tokens,
		stmtStart:   -1,
		atStmtStart: true,
		emit: func(span StatementSpan) {
			if start, end := trimStatementBounds(src, tokens, span); start < end {
				yield(start, end)
			}
		},
	}
	sp.run()
}

func trimStatementBounds(src string, tokens []Token, sp StatementSpan) (int, int) {
	rawStart := max(0, min(sp.Start, len(src)))
	rawEnd := max(rawStart, min(sp.End, len(src)))

	if sp.HasSemicolon && rawEnd > rawStart && src[rawEnd-1] == ';' {
		rawEnd--
	}

	startIdx := FirstTokenAtOrAfter(tokens, rawStart)
	endIdx := LastTokenEndingAtOrBefore(tokens, rawEnd)
	if startIdx < 0 || endIdx < startIdx {
		return 0, 0
	}

	// If SplitStatements stopped before a closing Jinja block tag that closes a
	// block opened inside this statement (when there was no trailing ';'),
	// extend endIdx through the matching closing tag.
	if !sp.HasSemicolon {
		endIdx = extendForUnclosedJinjaBlocks(src, tokens, startIdx, endIdx)
	}

	for startIdx <= endIdx && tokens[startIdx].IsTrivia() {
		startIdx++
	}

	for endIdx >= startIdx && tokens[endIdx].IsTrivia() {
		endIdx--
	}

	if startIdx > endIdx {
		return 0, 0
	}

	return int(tokens[startIdx].Start), int(tokens[endIdx].End)
}

// FirstTokenAtOrAfter returns the index of the first token that ends after
// offset, or -1 when none does.
func FirstTokenAtOrAfter(tokens []Token, offset int) int {
	lo, hi := 0, len(tokens)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if int(tokens[mid].End) <= offset {
			lo = mid + 1
		} else {
			hi = mid
		}
	}

	if lo >= len(tokens) {
		return -1
	}

	return lo
}

// LastTokenEndingAtOrBefore returns the index of the last token that starts
// before offset, or -1 when none does.
func LastTokenEndingAtOrBefore(tokens []Token, offset int) int {
	lo, hi := 0, len(tokens)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if int(tokens[mid].Start) < offset {
			lo = mid + 1
		} else {
			hi = mid
		}
	}

	return lo - 1
}

var stmtJinjaEndToOpen = map[string]string{
	"endif":     "if",
	"endfor":    "for",
	"endmacro":  "macro",
	"endcall":   "call",
	"endfilter": "filter",
	"endwith":   "with",
	"endraw":    "raw",
	"endset":    "set",
}

func extendForUnclosedJinjaBlocks(src string, tokens []Token, startIdx, endIdx int) int {
	var stack []string
	for i := startIdx; i <= endIdx; i++ {
		if tokens[i].Kind != TokenJinjaBlockOpen {
			continue
		}

		closeIdx, kw, hasAssign := inspectJinjaBlockTag(src, tokens, i)
		stack = stepJinjaBlockStack(stack, kw, hasAssign)
		if closeIdx > i {
			i = closeIdx
		}
	}

	if len(stack) == 0 {
		return endIdx
	}

	extended := endIdx
	for i := endIdx + 1; i < len(tokens) && len(stack) > 0; i++ {
		tok := tokens[i]
		if tok.Mode == ModeSQL && tok.Kind == TokenPunct && src[tok.Start] == ';' {
			break
		}

		if tok.Kind != TokenJinjaBlockOpen {
			continue
		}

		closeIdx, kw, hasAssign := inspectJinjaBlockTag(src, tokens, i)
		prevLen := len(stack)
		stack = stepJinjaBlockStack(stack, kw, hasAssign)
		if len(stack) < prevLen && closeIdx >= i {
			extended = closeIdx
		}

		if closeIdx > i {
			i = closeIdx
		}
	}

	return extended
}

func inspectJinjaBlockTag(src string, tokens []Token, openIdx int) (closeIdx int, kw string, hasAssign bool) {
	closeIdx = openIdx
	for i := openIdx + 1; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Kind == TokenJinjaBlockClose {
			closeIdx = i
			break
		}

		if tok.Mode != ModeJinjaTag {
			closeIdx = i - 1
			break
		}

		if tok.Kind == TokenJinjaTagKeyword && kw == "" {
			kw = tok.Text(src)
		} else if tok.Kind == TokenJinjaOperator && tok.Text(src) == "=" {
			hasAssign = true
		}

		closeIdx = i
	}

	return closeIdx, kw, hasAssign
}

func stepJinjaBlockStack(stack []string, kw string, hasAssign bool) []string {
	switch kw {
	case "if", "for", "macro", "call", "filter", "with", "raw":
		return append(stack, kw)
	case "set":
		if !hasAssign {
			return append(stack, kw)
		}

		return stack
	default:
		opener, isEnd := stmtJinjaEndToOpen[kw]
		if !isEnd {
			return stack
		}

		for i, item := range slices.Backward(stack) {
			if item == opener {
				return stack[:i]
			}
		}

		return stack
	}
}
