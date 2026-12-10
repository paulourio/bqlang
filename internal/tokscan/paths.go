package tokscan

import (
	"slices"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

// DottedPath describes a parsed sequence of dot-separated identifier segments.
type DottedPath struct {
	Parts       []string
	Start       int
	End         int
	StartIdx    int
	NextIdx     int
	LastName    string
	LastStart   int
	LastEnd     int
	LastTokIdx  int
	FirstQuoted bool
	TrailingDot bool
}

// ReadDottedPath reads a dot-separated identifier/backtick path starting at
// cur.Pos() over non-trivia tokens and advances cur past the path.
// If isStopIdent is non-nil, an unquoted first token matching isStopIdent is
// rejected, and an unquoted post-dot token separated by whitespace matching
// isStopIdent stops the path with TrailingDot=true.
func ReadDottedPath(cur *Cursor, isStopIdent func(string) bool) (DottedPath, bool) {
	return ReadDottedPathInto(cur, nil, isStopIdent)
}

// ReadDottedPathInto reads a dot-separated identifier/backtick path like
// ReadDottedPath, appending path segments into partsDst when capacity allows.
func ReadDottedPathInto(cur *Cursor, partsDst []string, isStopIdent func(string) bool) (DottedPath, bool) {
	start := cur.pos
	tok, ok := cur.At(start)
	if !ok || !validPathStart(cur.src, tok, isStopIdent) {
		return DottedPath{}, false
	}

	baseLen := len(partsDst)
	parts := appendSegmentParts(partsDst, cur.src, tok)
	if len(parts) == baseLen {
		return DottedPath{}, false
	}

	parts = parts[baseLen:]
	lastName := parts[len(parts)-1]
	out := DottedPath{
		Parts:       parts,
		Start:       int(tok.Start),
		End:         int(tok.End),
		StartIdx:    start,
		NextIdx:     start + 1,
		LastName:    lastName,
		LastStart:   int(tok.Start),
		LastEnd:     int(tok.End),
		LastTokIdx:  start,
		FirstQuoted: tok.Kind == syntax.TokenBacktickIdent,
	}

	idx := start + 1
	for idx < len(cur.toks) && cur.IsPunctAt(idx, ".") {
		dotTok := cur.toks[idx]
		if idx+1 >= len(cur.toks) || !IsIdentOrBacktick(cur.toks[idx+1]) {
			out.TrailingDot = true
			break
		}

		seg := cur.toks[idx+1]
		if seg.Kind == syntax.TokenIdent && isStopIdent != nil && int(seg.Start) > int(dotTok.End) && isStopIdent(seg.Text(cur.src)) {
			out.TrailingDot = true
			break
		}

		prevLen := len(out.Parts)
		out.Parts = appendSegmentParts(out.Parts, cur.src, seg)
		if len(out.Parts) == prevLen {
			out.TrailingDot = true
			break
		}

		out.End = int(seg.End)
		out.LastName = out.Parts[len(out.Parts)-1]
		out.LastStart = int(seg.Start)
		out.LastEnd = int(seg.End)
		out.LastTokIdx = idx + 1
		idx += 2
	}

	out.NextIdx = idx
	cur.pos = idx

	return out, true
}

func validPathStart(src string, tok syntax.Token, isStopIdent func(string) bool) bool {
	if tok.Kind == syntax.TokenBacktickIdent {
		val, ok := IdentValue(src, tok)

		return ok && val != ""
	}
	if tok.Kind != syntax.TokenIdent {
		return false
	}

	return isStopIdent == nil || !isStopIdent(tok.Text(src))
}

func appendSegmentParts(dst []string, src string, tok syntax.Token) []string {
	if tok.Kind == syntax.TokenBacktickIdent {
		raw, ok := IdentValue(src, tok)
		if !ok || raw == "" {
			return dst
		}
		for seg := range strings.SplitSeq(raw, ".") {
			if seg != "" {
				dst = append(dst, seg)
			}
		}

		return dst
	}

	return append(dst, tok.Text(src))
}

// ReadDottedPathBackward reads a dot-separated identifier path ending at
// endIdx (which may be in a raw token slice containing trivia) and returns
// its segments in forward order along with the index of the first segment token.
func ReadDottedPathBackward(src string, toks []syntax.Token, endIdx int) ([]string, int) {
	c := NewCursor(src, toks)
	idx := c.PrevNonTrivia(endIdx)
	if idx < 0 || !c.IsIdentAt(idx) {
		return nil, -1
	}

	firstSeg, ok := IdentValue(src, toks[idx])
	if !ok {
		return nil, -1
	}

	parts := []string{firstSeg}
	firstIdx := idx

	for {
		dotIdx := c.PrevNonTrivia(firstIdx - 1)
		if dotIdx < 0 || !c.IsPunctAt(dotIdx, ".") {
			break
		}

		segIdx := c.PrevNonTrivia(dotIdx - 1)
		if segIdx < 0 || !c.IsIdentAt(segIdx) {
			break
		}

		segVal, ok := IdentValue(src, toks[segIdx])
		if !ok {
			break
		}

		parts = append(parts, segVal)
		firstIdx = segIdx
	}

	slices.Reverse(parts)

	return parts, firstIdx
}

// ReadDottedPathAround finds the identifier at byteOff in toks (raw token slice)
// and expands left and right across adjacent '.' tokens.
func ReadDottedPathAround(src string, toks []syntax.Token, byteOff int) (DottedPath, bool) {
	if byteOff < 0 || byteOff > len(src) {
		return DottedPath{}, false
	}

	c := NewCursor(src, toks)
	curIdx, ok := c.TokenAtOffset(byteOff)
	if !ok || !c.IsIdentAt(curIdx) {
		return DottedPath{}, false
	}
	if _, ok := IdentValue(src, toks[curIdx]); !ok {
		return DottedPath{}, false
	}

	lo := curIdx
	for lo >= 2 && c.IsPunctAt(lo-1, ".") && c.IsIdentAt(lo-2) {
		if _, ok := IdentValue(src, toks[lo-2]); !ok {
			break
		}
		lo -= 2
	}

	hi := curIdx
	for hi+2 < len(toks) && c.IsPunctAt(hi+1, ".") && c.IsIdentAt(hi+2) {
		if _, ok := IdentValue(src, toks[hi+2]); !ok {
			break
		}
		hi += 2
	}

	parts := make([]string, 0, (hi-lo)/2+1)
	for i := lo; i <= hi; i += 2 {
		val, _ := IdentValue(src, toks[i])
		parts = append(parts, val)
	}

	return DottedPath{
		Parts:       parts,
		Start:       int(toks[lo].Start),
		End:         int(toks[hi].End),
		StartIdx:    lo,
		NextIdx:     hi + 1,
		LastName:    parts[len(parts)-1],
		LastStart:   int(toks[hi].Start),
		LastEnd:     int(toks[hi].End),
		LastTokIdx:  hi,
		FirstQuoted: toks[lo].Kind == syntax.TokenBacktickIdent,
	}, true
}

// ReadTablePath reads a BigQuery table path starting at start in nonTrivia,
// supporting backtick-quoted multi-part names (`proj.ds.tbl`), separately
// quoted segments (`proj`.`ds`.`tbl`), and contiguous unquoted hyphenated
// project IDs (my-proj.ds.tbl, acme-analytics-419203.raw.events, corp-2a.raw.events).
// Incomplete paths with a trailing dot return nil.
func ReadTablePath(
	src string,
	nonTrivia []syntax.Token,
	start int,
	isNonTableKW func(string) bool,
) (parts []string, next int, firstQuoted bool) {
	idx := start
	afterDot := false

	for idx < len(nonTrivia) {
		segParts, nextIdx, quoted, endedWithDot, ok := readTablePathSegment(src, nonTrivia, idx)
		if !ok {
			if idx == start || afterDot {
				return nil, start, false
			}

			return parts, idx, firstQuoted
		}

		if afterDot && !quoted && len(segParts) == 1 && isNonTableKW != nil && isNonTableKW(segParts[0]) {
			return nil, start, false
		}

		if idx == start {
			firstQuoted = quoted
		}

		parts = append(parts, segParts...)
		idx = nextIdx

		if endedWithDot {
			afterDot = true
			continue
		}

		if idx < len(nonTrivia) && nonTrivia[idx].Kind == syntax.TokenPunct && nonTrivia[idx].Text(src) == "." {
			idx++
			afterDot = true
			continue
		}

		afterDot = false
		break
	}

	if afterDot {
		return nil, start, false
	}

	return parts, idx, firstQuoted
}

func readTablePathSegment(
	src string,
	nonTrivia []syntax.Token,
	idx int,
) (parts []string, next int, quoted, endedWithDot, ok bool) {
	tok := nonTrivia[idx]
	switch tok.Kind {
	case syntax.TokenBacktickIdent:
		inner, valid := IdentValue(src, tok)
		if !valid || inner == "" {
			return nil, idx, false, false, false
		}

		return strings.Split(inner, "."), idx + 1, true, false, true
	case syntax.TokenIdent:
		segParts, nextIdx, dotEnd := readHyphenatedIdent(src, nonTrivia, idx)

		return segParts, nextIdx, false, dotEnd, true
	default:
		return nil, idx, false, false, false
	}
}

func readHyphenatedIdent(src string, nonTrivia []syntax.Token, idx int) (parts []string, nextIdx int, endedWithDot bool) {
	end := int(nonTrivia[idx].End)
	nextIdx = idx + 1
	if !hasContiguousHyphenTail(src, nonTrivia, nextIdx, end) {
		return []string{nonTrivia[idx].Text(src)}, nextIdx, false
	}

	var b strings.Builder
	b.WriteString(nonTrivia[idx].Text(src))

	for hasContiguousHyphenTail(src, nonTrivia, nextIdx, end) {
		tail := nonTrivia[nextIdx+1]
		tailText := tail.Text(src)
		end = int(tail.End)
		nextIdx += 2

		b.WriteByte('-')

		if tail.Kind == syntax.TokenNumber {
			if before, rest, hasDot := strings.Cut(tailText, "."); hasDot {
				b.WriteString(before)
				if rest == "" {
					return []string{b.String()}, nextIdx, true
				}

				firstSeg := b.String()
				var second strings.Builder
				second.WriteString(rest)
				if nextIdx < len(nonTrivia) && nonTrivia[nextIdx].Kind == syntax.TokenIdent && int(nonTrivia[nextIdx].Start) == end {
					second.WriteString(nonTrivia[nextIdx].Text(src))
					nextIdx++
				}

				return []string{firstSeg, second.String()}, nextIdx, false
			}
		}

		b.WriteString(tailText)

		if tail.Kind == syntax.TokenNumber &&
			nextIdx < len(nonTrivia) &&
			nonTrivia[nextIdx].Kind == syntax.TokenIdent &&
			int(nonTrivia[nextIdx].Start) == end {
			b.WriteString(nonTrivia[nextIdx].Text(src))
			end = int(nonTrivia[nextIdx].End)
			nextIdx++
		}
	}

	return []string{b.String()}, nextIdx, false
}

func hasContiguousHyphenTail(src string, nonTrivia []syntax.Token, idx, prevEnd int) bool {
	if idx+1 >= len(nonTrivia) {
		return false
	}

	dash := nonTrivia[idx]
	tail := nonTrivia[idx+1]

	return (dash.Kind == syntax.TokenOperator || dash.Kind == syntax.TokenPunct) &&
		dash.Text(src) == "-" &&
		int(dash.Start) == prevEnd &&
		(tail.Kind == syntax.TokenIdent || tail.Kind == syntax.TokenNumber) &&
		int(tail.Start) == int(dash.End)
}
