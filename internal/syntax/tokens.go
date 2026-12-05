package syntax

import (
	"sort"
	"strings"
)

// IsSQLCode reports whether t is a non-trivia SQL token.
func (t Token) IsSQLCode() bool {
	return t.Mode == ModeSQL && !t.IsTrivia()
}

// IsSQLWord reports whether t is an unquoted SQL identifier or keyword equal
// to word (case-insensitive).
func (t Token) IsSQLWord(src, word string) bool {
	return t.Mode == ModeSQL && t.Kind == TokenIdent && strings.EqualFold(t.Text(src), word)
}

// IsSQLPunct reports whether t is the SQL punctuation token punct.
func (t Token) IsSQLPunct(src, punct string) bool {
	return t.Mode == ModeSQL && t.Kind == TokenPunct && t.Text(src) == punct
}

// IsJinjaOpen reports whether t opens a Jinja2 expression (`{{`) or block (`{%`).
func (t Token) IsJinjaOpen() bool {
	return t.Kind == TokenJinjaExprOpen || t.Kind == TokenJinjaBlockOpen
}

// IsJinjaClose reports whether t closes a Jinja2 expression (`}}`) or block (`%}`).
func (t Token) IsJinjaClose() bool {
	return t.Kind == TokenJinjaExprClose || t.Kind == TokenJinjaBlockClose
}

// JinjaCommentInnerSpan returns the byte bounds [start, end) inside a closed
// Jinja comment token (`{# ... #}`, `{#- ... -#}`, `{#+ ... +#}`), excluding
// the opening and closing delimiters and optional trim markers.
func (t Token) JinjaCommentInnerSpan(src string) (start, end int, ok bool) {
	if t.Kind != TokenJinjaComment || t.Unclosed {
		return 0, 0, false
	}

	raw := t.Text(src)

	var openLen int
	switch {
	case strings.HasPrefix(raw, "{#-"), strings.HasPrefix(raw, "{#+"):
		openLen = 3
	case strings.HasPrefix(raw, "{#"):
		openLen = 2
	default:
		return 0, 0, false
	}

	rest := raw[openLen:]

	var closeLen int
	switch {
	case strings.HasSuffix(rest, "-#}"), strings.HasSuffix(rest, "+#}"):
		closeLen = 3
	case strings.HasSuffix(rest, "#}"):
		closeLen = 2
	default:
		return 0, 0, false
	}

	innerStart := int(t.Start) + openLen
	innerEnd := int(t.End) - closeLen
	if innerEnd < innerStart {
		return 0, 0, false
	}

	return innerStart, innerEnd, true
}

// TokenIndexFrom returns the index of the first token in tokens whose End is
// strictly greater than offset (or len(tokens) if none).
func TokenIndexFrom(tokens []Token, offset int) int {
	return sort.Search(len(tokens), func(i int) bool { return int(tokens[i].End) > offset })
}

// FirstCodeToken returns the first non-trivia token fully inside [start, end).
func FirstCodeToken(tokens []Token, start, end int) (Token, bool) {
	for i := TokenIndexFrom(tokens, start); i < len(tokens); i++ {
		tok := tokens[i]
		if int(tok.Start) >= end {
			break
		}

		if int(tok.Start) >= start && !tok.IsTrivia() {
			return tok, int(tok.End) <= end
		}
	}

	return Token{}, false
}

// LastCodeToken returns the last non-trivia token fully inside [start, end).
func LastCodeToken(tokens []Token, start, end int) (Token, bool) {
	var (
		last  Token
		found bool
	)

	for i := TokenIndexFrom(tokens, start); i < len(tokens); i++ {
		tok := tokens[i]
		if int(tok.End) > end {
			break
		}

		if int(tok.Start) >= start && !tok.IsTrivia() {
			last = tok
			found = true
		}
	}

	return last, found
}

// PrevNonTriviaToken returns the index of the last non-trivia token with
// Start >= minOff and End <= beforeOff, or -1 if none exists.
func PrevNonTriviaToken(tokens []Token, beforeOff, minOff int) int {
	if beforeOff <= minOff || len(tokens) == 0 {
		return -1
	}

	_, idx, ok := TokenBefore(tokens, beforeOff-1)
	if !ok {
		return -1
	}

	for i := idx; i >= 0; i-- {
		tok := tokens[i]
		if int(tok.Start) < minOff {
			break
		}

		if int(tok.End) <= beforeOff && !tok.IsTrivia() {
			return i
		}
	}

	return -1
}

// NextNonTriviaToken returns the index of the first non-trivia token with
// Start >= afterOff and End <= maxOff, or -1 if none exists.
func NextNonTriviaToken(tokens []Token, afterOff, maxOff int) int {
	if afterOff >= maxOff || len(tokens) == 0 {
		return -1
	}

	_, idx, ok := TokenAt(tokens, afterOff)
	if !ok {
		return -1
	}

	for i := idx; i < len(tokens); i++ {
		tok := tokens[i]
		if int(tok.End) > maxOff {
			break
		}

		if int(tok.Start) >= afterOff && !tok.IsTrivia() {
			return i
		}
	}

	return -1
}

// FindSQLWord returns the first unquoted SQL identifier/keyword token equal to
// word (case-insensitive) whose Start lies in [start, end).
func FindSQLWord(tokens []Token, src string, start, end int, word string) (Token, bool) {
	for i := TokenIndexFrom(tokens, start); i < len(tokens); i++ {
		tok := tokens[i]
		if int(tok.Start) >= end {
			break
		}

		if int(tok.Start) >= start && tok.IsSQLWord(src, word) {
			return tok, true
		}
	}

	return Token{}, false
}

// FindSQLCodeToken returns the first non-trivia SQL token whose text equals
// want (case-insensitive) within [start, end).
func FindSQLCodeToken(tokens []Token, src string, start, end int, want string) (Token, bool) {
	for i := TokenIndexFrom(tokens, start); i < len(tokens); i++ {
		tok := tokens[i]
		if int(tok.Start) >= end {
			break
		}

		if tok.IsSQLCode() && strings.EqualFold(tok.Text(src), want) {
			return tok, true
		}
	}

	return Token{}, false
}

// FindMatchingJinjaClose returns the index of the closing Jinja delimiter
// matching tokens[openIdx] (TokenJinjaExprOpen -> TokenJinjaExprClose,
// TokenJinjaBlockOpen -> TokenJinjaBlockClose), or -1 if unclosed or nested.
func FindMatchingJinjaClose(tokens []Token, openIdx int) int {
	if openIdx < 0 || openIdx >= len(tokens) {
		return -1
	}

	var closeKind TokenKind
	switch tokens[openIdx].Kind {
	case TokenJinjaExprOpen:
		closeKind = TokenJinjaExprClose
	case TokenJinjaBlockOpen:
		closeKind = TokenJinjaBlockClose
	default:
		return -1
	}

	for j := openIdx + 1; j < len(tokens); j++ {
		k := tokens[j].Kind
		if k == closeKind {
			return j
		}

		if k == TokenJinjaExprOpen || k == TokenJinjaBlockOpen {
			return -1
		}
	}

	return -1
}

// HasJinjaDelimiters reports whether s contains any Jinja2 opening delimiter
// (`{{`, `{%`, or `{#`).
func HasJinjaDelimiters(s string) bool {
	return strings.Contains(s, "{{") || strings.Contains(s, "{%") || strings.Contains(s, "{#")
}
