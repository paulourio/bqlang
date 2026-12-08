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

	if bt, ok := inspectCursorBacktick(src, tokens, off); ok {
		if dot := strings.LastIndexByte(bt.inner, '.'); dot >= 0 {
			return bt.open + 1 + dot + 1
		}

		return bt.open + 1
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

// tablePathFullStart returns the byte offset in src where the entire table path
// preceding off starts (e.g. "sales.a" in "FROM sales.a|", or right after the
// opening backtick in "FROM `sales.a|"). Falls back to fallback if the text
// cannot be mapped verbatim (such as through a Jinja projection).
func tablePathFullStart(src string, off int, stmtSQL string, localOff int, tpCtx tablePathContext, fallback int) int {
	if tpCtx.pathStartLocal < 0 || tpCtx.pathStartLocal > localOff || localOff > len(stmtSQL) {
		return fallback
	}

	raw := stmtSQL[tpCtx.pathStartLocal:localOff]
	start := off - len(raw)
	if start < 0 || off > len(src) || src[start:off] != raw || strings.ContainsAny(raw, "\r\n") {
		return fallback
	}

	return start
}

// cursorBacktick describes the backtick-quoted SQL identifier enclosing a
// cursor byte offset.
type cursorBacktick struct {
	open     int    // byte offset of the opening '`'
	close    int    // byte offset past the closing '`' when !unclosed; equals off when unclosed
	inner    string // raw text in src[open+1 : off] before the cursor
	unclosed bool   // true when the opening '`' has no matching closing '`' on its line
}

func lineBacktickScanStart(src string, tokens []syntax.Token, off int) int {
	lineStart := strings.LastIndexAny(src[:off], "\r\n") + 1
	if len(tokens) == 0 {
		return 0
	}

	if tok, _, ok := syntax.TokenAt(tokens, lineStart); ok && int(tok.Start) < lineStart {
		return int(tok.Start)
	}

	return lineStart
}

// isAfterClosedBacktick reports whether off sits immediately after a closed
// SQL backtick-quoted identifier (e.g. "FROM `table`|" or "SELECT `col`|").
// Typing the closing backtick fires the "`" trigger character, where no
// identifier, function, or keyword can follow without "." or whitespace.
func isAfterClosedBacktick(src string, tokens []syntax.Token, off int) bool {
	if off <= 0 || off > len(src) || src[off-1] != '`' {
		return false
	}

	scanStart := lineBacktickScanStart(src, tokens, off)
	prefixToks := syntax.Scan(src[scanStart:off])
	if len(prefixToks) == 0 {
		return false
	}

	last := prefixToks[len(prefixToks)-1]

	return last.Mode == syntax.ModeSQL &&
		last.Kind == syntax.TokenBacktickIdent &&
		!last.Unclosed &&
		scanStart+int(last.End) == off
}

// inspectCursorBacktick reports whether off lies inside a backtick-quoted SQL
// identifier in src and whether that opening backtick is closed on its line.
// Scanning src up to off first distinguishes an unmatched backtick typed at the
// cursor from a later backticked table reference on the same line (such as
// "SELECT s.` FROM `p.d.t` AS s"), where full-line scanning would pair the two.
func inspectCursorBacktick(src string, tokens []syntax.Token, off int) (cursorBacktick, bool) {
	off = min(max(off, 0), len(src))
	scanStart := lineBacktickScanStart(src, tokens, off)

	prefixToks := syntax.Scan(src[scanStart:off])
	if len(prefixToks) == 0 {
		return cursorBacktick{}, false
	}

	last := prefixToks[len(prefixToks)-1]
	if last.Mode != syntax.ModeSQL || last.Kind != syntax.TokenBacktickIdent || !last.Unclosed {
		return cursorBacktick{}, false
	}

	btOpen := scanStart + int(last.Start)
	lineEnd := len(src)
	if nl := strings.IndexAny(src[off:], "\r\n"); nl >= 0 {
		lineEnd = off + nl
	}

	rawLineToks := syntax.Scan(src[scanStart:lineEnd])
	closedLineToks := syntax.Scan(src[scanStart:off] + "`" + src[off:lineEnd])
	rawTok, _, hasRawTok := syntax.TokenAt(rawLineToks, btOpen-scanStart)

	unclosed := !hasRawTok ||
		rawTok.Kind != syntax.TokenBacktickIdent ||
		rawTok.Unclosed ||
		countUnclosedTokens(closedLineToks) < countUnclosedTokens(rawLineToks)

	btClose := off
	if !unclosed {
		btClose = scanStart + int(rawTok.End)
	}

	return cursorBacktick{
		open:     btOpen,
		close:    btClose,
		inner:    src[btOpen+1 : off],
		unclosed: unclosed,
	}, true
}

func countUnclosedTokens(tokens []syntax.Token) int {
	n := 0
	for _, t := range tokens {
		if t.Unclosed {
			n++
		}
	}

	return n
}

// splitExpressionBacktickPath splits a dotted prefix inside an expression
// backtick (such as "s." or "s.user_ctx.fi" in "`s.|" or "`s.user_ctx.fi|")
// into its completed unescaped qualifier segments before the last dot.
func splitExpressionBacktickPath(inner string) ([]string, bool) {
	dot := strings.LastIndexByte(inner, '.')
	if dot <= 0 {
		return nil, false
	}

	rawSegs := strings.Split(inner[:dot], ".")
	segs := make([]string, 0, len(rawSegs))
	for _, raw := range rawSegs {
		if raw == "" {
			return nil, false
		}

		unesc, valid := syntax.UnescapeGoogleSQL(raw)
		if !valid || unesc == "" {
			return nil, false
		}

		segs = append(segs, unesc)
	}

	return segs, true
}

func quoteBacktickPathSegments(segs []string) string {
	var b strings.Builder
	for i, seg := range segs {
		if i > 0 {
			b.WriteByte('.')
		}

		b.WriteString(syntax.QuoteBacktick(seg))
	}

	return b.String()
}

func quoteBacktickInner(ident string) string {
	q := syntax.QuoteBacktick(ident)

	return q[1 : len(q)-1]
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
		if it.TextEdit != nil {
			continue
		}

		text := it.InsertText
		if text == "" {
			text = it.Label
		}

		rng := base
		if !strings.HasPrefix(text, "`") {
			if s := typedLeadingWordsStart(src, start, text); s < start {
				rng = li.RangeAt(s, off)
			}
		}

		it.TextEdit = &TextEdit{Range: rng, NewText: text}
	}

	return list
}

// attachBacktickCompletionEdits gives every expression completion item inside a
// backtick-quoted identifier a text edit ending at off.
//
// For single-segment backticks (such as "s.`|" or "`|"), the edit replaces
// [bt.open+1, off) and appends a closing backtick when bt is unclosed. For
// dotted backticks in expressions (such as "`s.|" or "`s.col|"), GoogleSQL
// treats "`s.col`" as one literal identifier rather than column "col" of "s",
// so the edit replaces [bt.open, off) with separately quoted segments
// "`s`.`col`" (omitting the final backtick when a closing backtick already
// follows off) and sets FilterText to match the typed "`s." prefix.
func attachBacktickCompletionEdits(
	list *CompletionList,
	src string,
	li *syntax.LineIndex,
	bt cursorBacktick,
	off int,
) *CompletionList {
	if list == nil || li == nil {
		return list
	}

	if segs, dotted := splitExpressionBacktickPath(bt.inner); dotted {
		leadPrefix := quoteBacktickPathSegments(segs) + "."
		dotOff := bt.open + 1 + strings.LastIndexByte(bt.inner, '.') + 1
		filterPrefix := src[bt.open:dotOff]
		rng := li.RangeAt(bt.open, off)

		for i := range list.Items {
			it := &list.Items[i]
			rawName := it.Label

			var newText string
			if bt.unclosed {
				newText = leadPrefix + syntax.QuoteBacktick(rawName)
			} else {
				newText = leadPrefix + "`" + quoteBacktickInner(rawName)
			}

			it.FilterText = filterPrefix + it.Label
			it.InsertText = newText
			it.TextEdit = &TextEdit{Range: rng, NewText: newText}
		}

		return list
	}

	rng := li.RangeAt(bt.open+1, off)
	for i := range list.Items {
		it := &list.Items[i]
		inner := quoteBacktickInner(it.Label)
		newText := inner
		if bt.unclosed {
			newText = inner + "`"
		}

		it.InsertText = newText
		it.TextEdit = &TextEdit{Range: rng, NewText: newText}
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
