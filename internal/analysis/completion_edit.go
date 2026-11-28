package analysis

import (
	"slices"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

// completionPrefixStart returns the byte offset in src where the word being
// completed at off begins. The word never crosses a line break.
//
// Outside quotes the word is the run of identifier characters before off, so
// after "t." or "ML." it is the last path segment only. Inside a
// backtick-quoted name it starts after the opening backtick, or after the last
// dot of a dotted quoted path.
func completionPrefixStart(src string, tokens []syntax.Token, off int) int {
	off = min(max(off, 0), len(src))
	lineStart := strings.LastIndexAny(src[:off], "\r\n") + 1

	if bt, ok := enclosingBacktickToken(tokens, off); ok {
		start := max(bt.Start+1, lineStart)
		if dot := strings.LastIndexByte(src[start:off], '.'); dot >= 0 {
			start += dot + 1
		}

		return start
	}

	start := off
	for start > lineStart && isIdentChar(src[start-1]) {
		start--
	}

	return start
}

// tablePathPrefixStart returns where the table path segment partial ends at
// off. A segment may hold characters an identifier cannot, such as the dash
// in "my-proj", so the generic word scan would stop short of it. When the
// text before off is not partial verbatim (for example, it went through a
// Jinja projection), fallback is returned.
func tablePathPrefixStart(src string, off int, partial string, fallback int) int {
	start := off - len(partial)
	if partial == "" || start < 0 || off > len(src) || src[start:off] != partial ||
		strings.ContainsAny(partial, "\r\n") {
		return fallback
	}

	return start
}

// enclosingBacktickToken returns the backtick-quoted identifier containing
// off: after its opening backtick and before its closing one, or anywhere
// after the opening backtick of one not closed yet.
func enclosingBacktickToken(tokens []syntax.Token, off int) (syntax.Token, bool) {
	for _, t := range tokens {
		if t.Start >= off {
			break
		}

		if t.Kind != syntax.TokenBacktickIdent {
			continue
		}

		if off < t.End || (t.Unclosed && off <= t.End) {
			return t, true
		}
	}

	return syntax.Token{}, false
}

// attachCompletionEdits gives every item a text edit that replaces the typed
// word [start, off) of src with the item's insert text (its label when it has
// none). Clients filter on the text inside that range, so the label, which
// starts with what the user typed, stays a valid filter text.
//
// Items whose label has several words, such as "GROUP BY", extend the range
// back over the leading words already typed, so accepting it after "GROUP B"
// does not repeat "GROUP".
func attachCompletionEdits(list *CompletionList, src string, li *syntax.LineIndex, start, off int) *CompletionList {
	if list == nil || li == nil {
		return list
	}

	base := li.RangeAt(start, off)
	for i := range list.Items {
		it := &list.Items[i]

		text := it.InsertText
		if text == "" {
			text = it.Label
		}

		rng := base
		if s := typedLeadingWordsStart(src, start, text); s < start {
			rng = li.RangeAt(s, off)
		}

		it.TextEdit = &TextEdit{Range: rng, NewText: text}
	}

	return list
}

// typedLeadingWordsStart returns where the leading words of a multi-word
// text begin when they are typed right before start on the same line,
// separated by blanks and matched case-insensitively. It returns start when
// text is a single word or its leading words are not there.
func typedLeadingWordsStart(src string, start int, text string) int {
	words := strings.Fields(text)
	if len(words) < 2 || start > len(src) {
		return start
	}

	// Try the longest run of leading words first: for "IS NOT NULL" after
	// "IS NOT N", both "IS NOT" and "NOT" could match, and "IS NOT" is right.
	for n := len(words) - 1; n >= 1; n-- {
		if s, ok := matchWordsBefore(src, start, words[:n]); ok {
			return s
		}
	}

	return start
}

// matchWordsBefore reports whether words, each followed by at least one
// blank, end at start, and returns the offset of the first word. The first
// word must begin at a word boundary.
func matchWordsBefore(src string, start int, words []string) (int, bool) {
	pos := start
	for _, w := range slices.Backward(words) {
		blanks := pos
		for blanks > 0 && (src[blanks-1] == ' ' || src[blanks-1] == '\t') {
			blanks--
		}

		if blanks == pos || blanks < len(w) || !strings.EqualFold(src[blanks-len(w):blanks], w) {
			return 0, false
		}

		pos = blanks - len(w)
	}

	if pos > 0 && isIdentChar(src[pos-1]) {
		return 0, false
	}

	return pos, true
}
