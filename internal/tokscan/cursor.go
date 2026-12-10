// Package tokscan provides stack-allocated, single-pass O(M) token scanning
// primitives shared across analysis features (completion, hover, navigation,
// signature help, document tables, and inline completion).
package tokscan

import (
	"sort"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

// Cursor is a lightweight stack-allocated cursor over a SQL source string and
// its scanned token slice.
type Cursor struct {
	src  string
	toks []syntax.Token
	pos  int
}

// NewCursor returns a Cursor positioned at token index 0.
func NewCursor(src string, toks []syntax.Token) Cursor {
	return Cursor{src: src, toks: toks}
}

// NonTrivia returns a slice containing only non-trivia tokens from toks.
func NonTrivia(toks []syntax.Token) []syntax.Token {
	out := make([]syntax.Token, 0, len(toks))
	for _, t := range toks {
		if !t.IsTrivia() {
			out = append(out, t)
		}
	}

	return out
}

// IsIdentOrBacktick reports whether tok is an unquoted or backtick-quoted identifier.
func IsIdentOrBacktick(tok syntax.Token) bool {
	return tok.Kind == syntax.TokenIdent || tok.Kind == syntax.TokenBacktickIdent
}

// IdentValue returns the unquoted text of an identifier or complete backtick
// identifier token.
func IdentValue(src string, tok syntax.Token) (string, bool) {
	switch tok.Kind {
	case syntax.TokenIdent:
		return tok.Text(src), true
	case syntax.TokenBacktickIdent:
		if tok.Unclosed {
			return "", false
		}
		raw := tok.Text(src)
		if len(raw) < 2 || raw[0] != '`' || raw[len(raw)-1] != '`' {
			return "", false
		}

		return syntax.UnquoteBacktick(raw)
	default:
		return "", false
	}
}

// Src returns the underlying SQL source string.
func (c *Cursor) Src() string { return c.src }

// Tokens returns the underlying token slice.
func (c *Cursor) Tokens() []syntax.Token { return c.toks }

// Len returns the number of tokens in the cursor.
func (c *Cursor) Len() int { return len(c.toks) }

// Pos returns the current token index.
func (c *Cursor) Pos() int { return c.pos }

// SetPos moves the cursor to i, clamped to [0, len(toks)].
func (c *Cursor) SetPos(i int) {
	if i < 0 {
		i = 0
	} else if i > len(c.toks) {
		i = len(c.toks)
	}
	c.pos = i
}

// Done reports whether the cursor is at or past the end of its token slice.
func (c *Cursor) Done() bool { return c.pos >= len(c.toks) }

// At returns the token at index i.
func (c *Cursor) At(i int) (syntax.Token, bool) {
	if i < 0 || i >= len(c.toks) {
		return syntax.Token{}, false
	}

	return c.toks[i], true
}

// TextAt returns the source text of token i, or "" if out of range.
func (c *Cursor) TextAt(i int) string {
	if i < 0 || i >= len(c.toks) {
		return ""
	}

	return c.toks[i].Text(c.src)
}

// UpperAt returns the uppercased source text of token i, or "" if out of range.
func (c *Cursor) UpperAt(i int) string {
	if i < 0 || i >= len(c.toks) {
		return ""
	}

	return strings.ToUpper(c.toks[i].Text(c.src))
}

// EqualFoldAt reports whether token i is an unquoted identifier matching word
// case-insensitively.
func (c *Cursor) EqualFoldAt(i int, word string) bool {
	if i < 0 || i >= len(c.toks) || c.toks[i].Kind != syntax.TokenIdent {
		return false
	}

	return strings.EqualFold(c.toks[i].Text(c.src), word)
}

// IsPunctAt reports whether token i is a punctuation token equal to p.
func (c *Cursor) IsPunctAt(i int, p string) bool {
	if i < 0 || i >= len(c.toks) || c.toks[i].Kind != syntax.TokenPunct {
		return false
	}

	return c.toks[i].Text(c.src) == p
}

// IsIdentAt reports whether token i is an unquoted or backtick identifier.
func (c *Cursor) IsIdentAt(i int) bool {
	if i < 0 || i >= len(c.toks) {
		return false
	}

	return IsIdentOrBacktick(c.toks[i])
}

// NextNonTrivia returns the index of the first non-trivia token at or after
// from, or -1 if none exists.
func (c *Cursor) NextNonTrivia(from int) int {
	if from < 0 {
		from = 0
	}
	for i := from; i < len(c.toks); i++ {
		if !c.toks[i].IsTrivia() {
			return i
		}
	}

	return -1
}

// PrevNonTrivia returns the index of the last non-trivia token at or before
// from, or -1 if none exists.
func (c *Cursor) PrevNonTrivia(from int) int {
	if from >= len(c.toks) {
		from = len(c.toks) - 1
	}
	for i := from; i >= 0; i-- {
		if !c.toks[i].IsTrivia() {
			return i
		}
	}

	return -1
}

// Peek returns the next non-trivia token at or after Pos without advancing Pos.
func (c *Cursor) Peek() (syntax.Token, bool) {
	idx := c.NextNonTrivia(c.pos)
	if idx < 0 {
		return syntax.Token{}, false
	}

	return c.toks[idx], true
}

// Next returns the next non-trivia token and advances Pos past it.
func (c *Cursor) Next() (syntax.Token, bool) {
	idx := c.NextNonTrivia(c.pos)
	if idx < 0 {
		c.pos = len(c.toks)

		return syntax.Token{}, false
	}
	c.pos = idx + 1

	return c.toks[idx], true
}

// TokenAtOffset finds the token covering byte offset off in O(log M) time.
// When off equals len(src) and the last token ends at off, it returns the last
// token index.
func (c *Cursor) TokenAtOffset(off int) (int, bool) {
	n := len(c.toks)
	if n == 0 || off < 0 {
		return -1, false
	}

	idx := sort.Search(n, func(i int) bool {
		return int(c.toks[i].End) > off
	})
	if idx < n && off >= int(c.toks[idx].Start) && off < int(c.toks[idx].End) {
		return idx, true
	}

	if off == len(c.src) && int(c.toks[n-1].End) == off {
		return n - 1, true
	}

	return -1, false
}

// PrevNonTrivia is a convenience helper returning the last non-trivia token
// index at or before from, or -1 if none exists.
func PrevNonTrivia(toks []syntax.Token, from int) int {
	c := Cursor{toks: toks}

	return c.PrevNonTrivia(from)
}

// NextNonTrivia is a convenience helper returning the first non-trivia token
// index at or after from, or -1 if none exists.
func NextNonTrivia(toks []syntax.Token, from int) int {
	c := Cursor{toks: toks}

	return c.NextNonTrivia(from)
}

// IsFollowedByOpenParen reports whether the first non-trivia token in src at
// or after byteEnd is '('.
func IsFollowedByOpenParen(src string, byteEnd int) bool {
	if byteEnd < 0 || byteEnd >= len(src) {
		return false
	}

	tail := src[byteEnd:]
	toks := syntax.Scan(tail)
	c := NewCursor(tail, toks)
	idx := c.NextNonTrivia(0)

	return idx >= 0 && c.IsPunctAt(idx, "(")
}
