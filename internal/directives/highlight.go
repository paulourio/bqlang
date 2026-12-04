package directives

import (
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

// CommentHighlights holds the minimal semantic highlight spans for one
// directive comment (`-- bqlang:`, `-- bqlint:`, or `-- noqa`).
// Prefix is highlighted as macro; each entry in Keys (verbs or config keys) is
// highlighted as property. Everything else stays rendered as a muted comment.
type CommentHighlights struct {
	Prefix syntax.ByteSpan
	Keys   []syntax.ByteSpan
}

// HighlightComment extracts minimal highlight spans from a single SQL or Jinja
// comment token, returning false when the comment is not a directive.
func HighlightComment(raw string, tok syntax.Token) (CommentHighlights, bool) {
	body, bodyStart := stripCommentDelimiters(raw, tok)
	if body == "" {
		return CommentHighlights{}, false
	}

	leadWS := countAnyWS(body)
	trimmed := trimRightAnyWS(body[leadWS:])
	startOff := bodyStart + leadWS
	lower := strings.ToLower(trimmed)

	switch {
	case strings.HasPrefix(lower, "bqlang:"):
		return highlightBqlang(trimmed, startOff), true
	case strings.HasPrefix(lower, "bqlint:"):
		return highlightBqlint(trimmed, lower, startOff), true
	case strings.HasPrefix(lower, "noqa"):
		return highlightNoqa(trimmed, lower, startOff)
	default:
		return CommentHighlights{}, false
	}
}

func highlightBqlang(trimmed string, startOff int) CommentHighlights {
	const prefix = "bqlang:"
	out := CommentHighlights{
		Prefix: syntax.ByteSpan{Start: startOff, End: startOff + len(prefix)},
	}

	rest := trimmed[len(prefix):]
	off := startOff + len(prefix)
	ws := countHorizWS(rest)
	rest = rest[ws:]
	off += ws
	if rest == "" || isExplanationStart(rest) {
		return out
	}

	if d, _, matched := parseVerbDirective(Directive{}, rest, off); matched {
		if d.Kind != KindInvalid && d.VerbSpan.End > d.VerbSpan.Start {
			out.Keys = []syntax.ByteSpan{d.VerbSpan}
		}

		return out
	}

	for _, part := range splitAssignments(rest, off) {
		eqIdx := strings.IndexByte(part.text, '=')
		if eqIdx <= 0 {
			continue
		}

		keySeg := trimSpan(part.text[:eqIdx], part.offset)
		if keySeg.text != "" {
			out.Keys = append(out.Keys, syntax.ByteSpan{
				Start: keySeg.offset,
				End:   keySeg.offset + len(keySeg.text),
			})
		}
	}

	return out
}

func highlightBqlint(trimmed, lower string, startOff int) CommentHighlights {
	const prefix = "bqlint:"
	out := CommentHighlights{
		Prefix: syntax.ByteSpan{Start: startOff, End: startOff + len(prefix)},
	}

	rest := trimmed[len(prefix):]
	off := startOff + len(prefix)
	ws := countHorizWS(rest)
	lowerRest := lower[len(prefix)+ws:]
	off += ws

	for _, kw := range []string{"ignore-next-line", "disable-next-line", "skip", "ignore", "disable", "enable"} {
		if matchVerbPrefix(lowerRest, kw) {
			out.Keys = []syntax.ByteSpan{{Start: off, End: off + len(kw)}}

			break
		}
	}

	return out
}

func highlightNoqa(trimmed, lower string, startOff int) (CommentHighlights, bool) {
	if len(lower) > 4 && !isHorizWS(lower[4]) && lower[4] != ':' {
		return CommentHighlights{}, false
	}

	end := startOff + 4
	rest := trimmed[4:]
	off := startOff + 4
	ws := countHorizWS(rest)
	rest = rest[ws:]
	off += ws

	if strings.HasPrefix(rest, ":") {
		end = off + 1
		rest = rest[1:]
		off++
	}

	out := CommentHighlights{
		Prefix: syntax.ByteSpan{Start: startOff, End: end},
	}

	ws = countHorizWS(rest)
	lowerRest := strings.ToLower(rest[ws:])
	off += ws

	for _, kw := range []string{"next-line", "disable", "enable"} {
		if matchVerbPrefix(lowerRest, kw) {
			out.Keys = []syntax.ByteSpan{{Start: off, End: off + len(kw)}}

			break
		}
	}

	return out, true
}

func matchVerbPrefix(lower, kw string) bool {
	if !strings.HasPrefix(lower, kw) {
		return false
	}

	if len(lower) == len(kw) {
		return true
	}

	c := lower[len(kw)]

	return isHorizWS(c) || c == '=' || c == ':' || isExplanationStart(lower[len(kw):])
}
