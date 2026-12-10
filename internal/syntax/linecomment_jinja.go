package syntax

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// LineCommentJinjaTag describes a well-formed Jinja {% ... %} block tag
// embedded inside a SQL line comment (--, //, or #).
type LineCommentJinjaTag struct {
	Start     int
	End       int
	Keyword   string
	HasAssign bool
}

// LineCommentJinjaErrorKind classifies malformed Jinja syntax encountered while
// scanning a SQL line comment.
type LineCommentJinjaErrorKind uint8

const (
	// LineCommentJinjaOK indicates scanning completed without syntax errors.
	LineCommentJinjaOK LineCommentJinjaErrorKind = iota
	// LineCommentJinjaUnclosedExpr indicates an unclosed {{ ... expression.
	LineCommentJinjaUnclosedExpr
	// LineCommentJinjaUnclosedBlock indicates an unclosed {% ... block tag.
	LineCommentJinjaUnclosedBlock
	// LineCommentJinjaEmptyBlock indicates an empty {% %} block tag.
	LineCommentJinjaEmptyBlock
)

// IsSQLLineCommentToken reports whether tok is a SQL line comment token
// starting with #, --, or // within src.
func IsSQLLineCommentToken(src string, tok Token) bool {
	if tok.Kind != TokenComment || tok.Start >= tok.End || int(tok.End) > len(src) {
		return false
	}
	img := src[tok.Start:tok.End]

	return img[0] == '#' || strings.HasPrefix(img, "--") || strings.HasPrefix(img, "//")
}

// WalkLineCommentJinjaTags scans a SQL line comment token in a single O(|tok|)
// pass without allocating a token slice, invoking yield for each well-formed
// {% ... %} block tag. Scanning stops early if yield returns false or a
// malformed Jinja construct is encountered.
func WalkLineCommentJinjaTags(
	src string,
	tok Token,
	yield func(LineCommentJinjaTag) bool,
) (errOffset int, errKind LineCommentJinjaErrorKind) {
	if !IsSQLLineCommentToken(src, tok) {
		return 0, LineCommentJinjaOK
	}
	limit := int(tok.End)
	if !strings.Contains(src[tok.Start:limit], "{%") {
		return 0, LineCommentJinjaOK
	}

	pos := int(tok.Start) + 1
	if src[tok.Start] != '#' {
		pos++
	}

	for pos < limit {
		rel := strings.IndexByte(src[pos:limit], '{')
		if rel < 0 || pos+rel+1 >= limit {
			return 0, LineCommentJinjaOK
		}
		pos += rel

		nextPos, stop, kind := stepLineCommentJinjaAt(src, pos, limit, yield)
		if kind != LineCommentJinjaOK {
			return pos, kind
		}
		if stop {
			return 0, LineCommentJinjaOK
		}
		pos = nextPos
	}

	return 0, LineCommentJinjaOK
}

func stepLineCommentJinjaAt(
	src string,
	pos, limit int,
	yield func(LineCommentJinjaTag) bool,
) (nextPos int, stop bool, errKind LineCommentJinjaErrorKind) {
	switch src[pos+1] {
	case '#':
		closeRel := strings.Index(src[pos+2:limit], "#}")
		if closeRel < 0 {
			return pos, true, LineCommentJinjaOK
		}

		return pos + 2 + closeRel + 2, false, LineCommentJinjaOK
	case '{':
		end, ok := scanLineCommentJinjaExpr(src, pos, limit)
		if !ok {
			return pos, true, LineCommentJinjaUnclosedExpr
		}

		return end, false, LineCommentJinjaOK
	case '%':
		tag, kind := scanLineCommentJinjaBlock(src, pos, limit)
		if kind != LineCommentJinjaOK {
			return pos, true, kind
		}
		if !yield(tag) {
			return tag.End, true, LineCommentJinjaOK
		}
		if tag.Keyword == "raw" {
			endRawPos := findEndRawTag(src[:limit], tag.End)
			if endRawPos < 0 {
				return limit, true, LineCommentJinjaOK
			}

			return endRawPos, false, LineCommentJinjaOK
		}

		return tag.End, false, LineCommentJinjaOK
	default:
		return pos + 1, false, LineCommentJinjaOK
	}
}

// scanLineCommentJinjaExpr advances past a single {{ ... }} expression within
// src[start:limit] in O(tag length) without heap allocations for typical nesting.
func scanLineCommentJinjaExpr(src string, start, limit int) (int, bool) {
	seg := src[:limit]
	p := advanceJinjaOpenTrim(seg, start+2)

	var stackBuf [16]byte
	brackets := stackBuf[:0]
	var counts [3]int

	for p < limit {
		if closeEnd, ok := matchJinjaExprClose(seg, p, brackets); ok {
			return closeEnd, true
		}

		b := seg[p]
		if b == '\'' || b == '"' {
			end, unclosed := scanMultilineJinjaString(seg, p+1, b)
			if unclosed {
				return limit, false
			}
			p = end

			continue
		}

		brackets = updateLineCommentBrackets(brackets, &counts, b)
		p++
	}

	return limit, false
}

func advanceJinjaOpenTrim(seg string, p int) int {
	if p < len(seg) && (seg[p] == '-' || seg[p] == '+') {
		return p + 1
	}

	return p
}

func matchJinjaExprClose(seg string, p int, brackets []byte) (int, bool) {
	if len(brackets) > 0 && brackets[len(brackets)-1] == '}' {
		return 0, false
	}
	if hasPrefixAt(seg, p, "-}}") {
		return p + 3, true
	}
	if hasPrefixAt(seg, p, "}}") {
		return p + 2, true
	}

	return 0, false
}

func updateLineCommentBrackets(brackets []byte, counts *[3]int, b byte) []byte {
	switch b {
	case '(':
		counts[0]++

		return append(brackets, ')')
	case '[':
		counts[1]++

		return append(brackets, ']')
	case '{':
		counts[2]++

		return append(brackets, '}')
	case ')', ']', '}':
		return popLineCommentBracket(brackets, counts, b)
	default:
		return brackets
	}
}

func popLineCommentBracket(brackets []byte, counts *[3]int, b byte) []byte {
	slot := bracketSlot(b)
	if counts[slot] == 0 {
		n := len(brackets)
		if n > 0 && b != '}' {
			if s := bracketSlot(brackets[n-1]); s >= 0 {
				counts[s]--
			}

			return brackets[:n-1]
		}

		return brackets
	}

	for idx, ch := range slices.Backward(brackets) {
		if ch != b {
			continue
		}
		for _, popped := range brackets[idx:] {
			if s := bracketSlot(popped); s >= 0 {
				counts[s]--
			}
		}

		return brackets[:idx]
	}

	return brackets
}

type lineCommentBlockState struct {
	kw        string
	depth     int
	hasAssign bool
}

// scanLineCommentJinjaBlock scans a single {% ... %} block tag within
// src[start:limit] in O(tag length) without allocating a token slice.
func scanLineCommentJinjaBlock(src string, start, limit int) (LineCommentJinjaTag, LineCommentJinjaErrorKind) {
	seg := src[:limit]
	p := advanceJinjaOpenTrim(seg, start+2)
	var st lineCommentBlockState

	for p < limit {
		if closeLen := matchJinjaBlockCloseLen(seg, p); closeLen > 0 {
			if st.kw == "" {
				return LineCommentJinjaTag{}, LineCommentJinjaEmptyBlock
			}

			return LineCommentJinjaTag{
				Start:     start,
				End:       p + closeLen,
				Keyword:   st.kw,
				HasAssign: st.hasAssign,
			}, LineCommentJinjaOK
		}

		nextP, ok := st.step(seg, p)
		if !ok {
			return LineCommentJinjaTag{}, LineCommentJinjaUnclosedBlock
		}
		p = nextP
	}

	return LineCommentJinjaTag{}, LineCommentJinjaUnclosedBlock
}

func matchJinjaBlockCloseLen(seg string, p int) int {
	if hasPrefixAt(seg, p, "-%}") || hasPrefixAt(seg, p, "+%}") {
		return 3
	}
	if hasPrefixAt(seg, p, "%}") {
		return 2
	}

	return 0
}

func (st *lineCommentBlockState) step(seg string, p int) (int, bool) {
	b := seg[p]
	if isLineCommentSpace(b) {
		return p + 1, true
	}
	if b == '\'' || b == '"' {
		end, unclosed := scanMultilineJinjaString(seg, p+1, b)

		return end, !unclosed
	}
	if p+1 < len(seg) && isJinjaTwoCharOp(b, seg[p+1]) {
		return p + 2, true
	}
	if st.stepDelimiterOrAssign(b) {
		return p + 1, true
	}
	if end, ok := st.scanWord(seg, p); ok {
		return end, true
	}

	return p + 1, true
}

func isLineCommentSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f' || b == '\v'
}

func (st *lineCommentBlockState) stepDelimiterOrAssign(b byte) bool {
	switch b {
	case '=':
		if st.depth == 0 {
			st.hasAssign = true
		}

		return true
	case '(', '[', '{':
		st.depth++

		return true
	case ')', ']', '}':
		if st.depth > 0 {
			st.depth--
		}

		return true
	default:
		return false
	}
}

func (st *lineCommentBlockState) scanWord(seg string, p int) (int, bool) {
	b := seg[p]
	if isASCIIIdentStart(b) {
		end := p + 1
		for end < len(seg) && isASCIIIdentCont(seg[end]) {
			end++
		}
		if st.kw == "" {
			st.kw = strings.ToLower(seg[p:end])
		}

		return end, true
	}
	if b < 0x80 {
		return p, false
	}

	r, size := utf8.DecodeRuneInString(seg[p:])
	if !unicode.IsLetter(r) {
		return p + max(size, 1), true
	}
	end := p + size
	for end < len(seg) {
		nr, nsize := utf8.DecodeRuneInString(seg[end:])
		if nr != '_' && !unicode.IsLetter(nr) && !unicode.IsDigit(nr) {
			break
		}
		end += nsize
	}
	if st.kw == "" {
		st.kw = strings.ToLower(seg[p:end])
	}

	return end, true
}
