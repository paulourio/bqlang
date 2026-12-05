package directives

import (
	"strconv"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

func parseDirectiveBody(
	body string,
	bodyStart int,
	tok syntax.Token,
	li *syntax.LineIndex,
) (Directive, []Problem, bool) {
	leadWS := countAnyWS(body)
	trimmed := trimRightAnyWS(body[leadWS:])
	startOff := bodyStart + leadWS

	const prefix = "bqlang:"
	if len(trimmed) < len(prefix) || !strings.EqualFold(trimmed[:len(prefix)], prefix) {
		return Directive{}, nil, false
	}

	line := li.PositionAt(int(tok.Start)).Line
	dir := Directive{
		Line:        line,
		CommentSpan: syntax.ByteSpan{Start: int(tok.Start), End: int(tok.End)},
		PrefixSpan:  syntax.ByteSpan{Start: startOff, End: startOff + len(prefix)},
	}

	rest := trimmed[len(prefix):]
	off := startOff + len(prefix)
	ws := countHorizWS(rest)
	rest = rest[ws:]
	off += ws

	if rest == "" || isExplanationStart(rest) {
		dir.Kind = KindInvalid

		return dir, []Problem{{Span: dir.PrefixSpan, Message: "empty bqlang directive"}}, true
	}

	if d, probs, matched := parseVerbDirective(dir, rest, off); matched {
		return d, probs, true
	}

	d, probs := parseSettingsDirective(dir, rest, off)

	return d, probs, true
}

func parseVerbDirective(dir Directive, rest string, off int) (Directive, []Problem, bool) {
	lower := strings.ToLower(rest)

	switch {
	case hasPrefixWord(lower, "format"):
		return parseFormatVerb(dir, rest, lower, off)
	case hasPrefixWord(lower, "lint"):
		return parseLintVerb(dir, rest, lower, off)
	default:
		return Directive{}, nil, false
	}
}

func parseFormatVerb(dir Directive, rest, lower string, off int) (Directive, []Problem, bool) {
	afterFmt := rest[len("format"):]
	if strings.HasPrefix(afterFmt, ".") {
		return Directive{}, nil, false
	}

	ws := countHorizWS(afterFmt)
	subOff := off + len("format") + ws
	lowerSub := lower[len("format")+ws:]

	switch {
	case hasWordOrExplain(lowerSub, "skip"):
		dir.Kind = KindFormatSkip
		dir.VerbSpan = syntax.ByteSpan{Start: off, End: subOff + len("skip")}

		return dir, nil, true
	case hasWordOrExplain(lowerSub, "off"):
		dir.Kind = KindFormatOff
		dir.VerbSpan = syntax.ByteSpan{Start: off, End: subOff + len("off")}

		return dir, nil, true
	case hasWordOrExplain(lowerSub, "on"):
		dir.Kind = KindFormatOn
		dir.VerbSpan = syntax.ByteSpan{Start: off, End: subOff + len("on")}

		return dir, nil, true
	default:
		dir.Kind = KindInvalid
		span := syntax.ByteSpan{Start: off, End: off + len(rest)}
		dir.VerbSpan = span

		return dir, []Problem{{
			Span:    span,
			Message: "unknown format directive (expected `format skip`, `format off`, `format on`, or `format.<key> = <value>`)",
		}}, true
	}
}

func parseLintVerb(dir Directive, rest, lower string, off int) (Directive, []Problem, bool) {
	afterLint := rest[len("lint"):]
	if strings.HasPrefix(afterLint, ".") {
		return Directive{}, nil, false
	}

	ws := countHorizWS(afterLint)
	sub := afterLint[ws:]
	subOff := off + len("lint") + ws
	lowerSub := lower[len("lint")+ws:]

	switch {
	case hasWordOrExplain(lowerSub, "skip"):
		dir.Kind = KindLintSkip
		dir.VerbSpan = syntax.ByteSpan{Start: off, End: subOff + len("skip")}

		return dir, nil, true
	case hasKeywordArg(lowerSub, "ignore"):
		arg, argOff := stripKeywordArg(sub, subOff, "ignore")
		dir.Kind = KindLintIgnore
		dir.VerbSpan = syntax.ByteSpan{Start: off, End: subOff + len("ignore")}
		dir.ArgText = arg
		dir.ArgSpan = syntax.ByteSpan{Start: argOff, End: argOff + len(arg)}

		return dir, nil, true
	case hasKeywordOrEmpty(lowerSub, "ignore-next-line"):
		arg, argOff := stripNextLineArg(sub, subOff, "ignore-next-line")
		dir.Kind = KindLintIgnoreNext
		dir.VerbSpan = syntax.ByteSpan{Start: off, End: subOff + len("ignore-next-line")}
		dir.ArgText = arg
		dir.ArgSpan = syntax.ByteSpan{Start: argOff, End: argOff + len(arg)}

		return dir, nil, true
	case hasKeywordOrEmpty(lowerSub, "disable-next-line"):
		arg, argOff := stripNextLineArg(sub, subOff, "disable-next-line")
		dir.Kind = KindLintIgnoreNext
		dir.VerbSpan = syntax.ByteSpan{Start: off, End: subOff + len("disable-next-line")}
		dir.ArgText = arg
		dir.ArgSpan = syntax.ByteSpan{Start: argOff, End: argOff + len(arg)}

		return dir, nil, true
	case hasKeywordArg(lowerSub, "disable"):
		arg, argOff := stripKeywordArg(sub, subOff, "disable")
		dir.Kind = KindLintDisable
		dir.VerbSpan = syntax.ByteSpan{Start: off, End: subOff + len("disable")}
		dir.ArgText = arg
		dir.ArgSpan = syntax.ByteSpan{Start: argOff, End: argOff + len(arg)}

		return dir, nil, true
	case hasKeywordArg(lowerSub, "enable"):
		arg, argOff := stripKeywordArg(sub, subOff, "enable")
		dir.Kind = KindLintEnable
		dir.VerbSpan = syntax.ByteSpan{Start: off, End: subOff + len("enable")}
		dir.ArgText = arg
		dir.ArgSpan = syntax.ByteSpan{Start: argOff, End: argOff + len(arg)}

		return dir, nil, true
	default:
		dir.Kind = KindInvalid
		span := syntax.ByteSpan{Start: off, End: off + len(rest)}
		dir.VerbSpan = span

		return dir, []Problem{{
			Span:    span,
			Message: "unknown lint directive (expected `lint skip`, `lint ignore`, `lint disable`, `lint enable`, `lint ignore-next-line`, or `lint.<key> = <value>`)",
		}}, true
	}
}

func parseSettingsDirective(dir Directive, rest string, off int) (Directive, []Problem) {
	parts := splitAssignments(rest, off)
	if len(parts) == 0 {
		dir.Kind = KindInvalid

		return dir, []Problem{{
			Span:    syntax.ByteSpan{Start: off, End: off + len(rest)},
			Message: "expected `key = value` assignment or directive verb",
		}}
	}

	dir.Kind = KindSettings
	var probs []Problem
	dir.Settings = make([]Setting, 0, len(parts))

	for _, part := range parts {
		s, errMsg := parseOneSetting(part.text, part.offset)
		if errMsg != "" {
			probs = append(probs, Problem{
				Span:    syntax.ByteSpan{Start: part.offset, End: part.offset + len(part.text)},
				Message: errMsg,
			})

			continue
		}

		dir.Settings = append(dir.Settings, s)
	}

	return dir, probs
}

type textSpan struct {
	text   string
	offset int
}

type assignScanner struct {
	depth   int
	quote   byte
	escaped bool
}

func (s *assignScanner) step(ch byte) bool {
	if s.quote != 0 {
		switch {
		case s.escaped:
			s.escaped = false
		case ch == '\\' && s.quote == '"':
			s.escaped = true
		case ch == s.quote:
			s.quote = 0
		}

		return true
	}

	switch ch {
	case '"', '\'':
		s.quote = ch

		return true
	case '[':
		s.depth++

		return true
	case ']':
		if s.depth > 0 {
			s.depth--
		}

		return true
	default:
		return false
	}
}

func splitAssignments(rest string, baseOff int) []textSpan {
	var out []textSpan
	var sc assignScanner

	start := 0
	appendSeg := func(end int) {
		if seg := trimSpan(rest[start:end], baseOff+start); seg.text != "" {
			out = append(out, seg)
		}
	}

	for i := range len(rest) {
		if sc.step(rest[i]) || sc.depth > 0 {
			continue
		}

		if rest[i] == ',' {
			appendSeg(i)
			start = i + 1

			continue
		}

		if isTrailingExplanationAt(rest, i) {
			appendSeg(i)

			return out
		}
	}

	appendSeg(len(rest))

	return out
}

func isTrailingExplanationAt(s string, i int) bool {
	if i > 0 && !isHorizWS(s[i-1]) {
		return false
	}

	return isExplanationStart(s[i:])
}

func parseOneSetting(raw string, off int) (Setting, string) {
	eqIdx := strings.IndexByte(raw, '=')
	if eqIdx < 0 {
		return Setting{}, "expected `key = value` assignment"
	}

	keySeg := trimSpan(raw[:eqIdx], off)
	valSeg := trimSpan(raw[eqIdx+1:], off+eqIdx+1)
	if keySeg.text == "" {
		return Setting{}, "missing setting key before `=`"
	}

	if valSeg.text == "" {
		return Setting{}, "missing value for `" + keySeg.text + "`"
	}

	val, quoted, errMsg := parseValue(valSeg.text)
	if errMsg != "" {
		return Setting{}, errMsg
	}

	return Setting{
		Key:       normalizeKey(keySeg.text),
		KeySpan:   syntax.ByteSpan{Start: keySeg.offset, End: keySeg.offset + len(keySeg.text)},
		RawValue:  valSeg.text,
		ValueSpan: syntax.ByteSpan{Start: valSeg.offset, End: valSeg.offset + len(valSeg.text)},
		Value:     val,
		Quoted:    quoted,
	}, ""
}

func normalizeKey(raw string) string {
	head, rest, ok := strings.Cut(raw, ".")
	if !ok {
		return strings.ToLower(raw)
	}

	sec := strings.ToLower(head)

	switch sec {
	case "format", "cost":
		return sec + "." + strings.ToLower(rest)
	case "labels":
		return sec + "." + rest
	case "lint":
		if sub, tail, hasSub := strings.Cut(rest, "."); hasSub {
			return "lint." + strings.ToLower(sub) + "." + tail
		}

		return "lint." + strings.ToLower(rest)
	default:
		return strings.ToLower(raw)
	}
}

func parseValue(raw string) (any, bool, string) {
	if raw == "" {
		return nil, false, "empty value"
	}

	switch raw[0] {
	case '"':
		if len(raw) < 2 || raw[len(raw)-1] != '"' {
			return nil, false, "unclosed double-quoted string"
		}

		s, err := strconv.Unquote(raw)
		if err != nil {
			return nil, false, "invalid quoted string: " + err.Error()
		}

		return s, true, ""
	case '\'':
		if len(raw) < 2 || raw[len(raw)-1] != '\'' {
			return nil, false, "unclosed single-quoted string"
		}

		return raw[1 : len(raw)-1], true, ""
	case '[':
		v, errMsg := parseListValue(raw)

		return v, false, errMsg
	default:
		return parseScalarToken(raw), false, ""
	}
}

func parseListValue(raw string) ([]string, string) {
	if len(raw) < 2 || raw[len(raw)-1] != ']' {
		return nil, "unclosed list value"
	}

	inner := strings.TrimSpace(raw[1 : len(raw)-1])
	if inner == "" {
		return []string{}, ""
	}

	parts := splitListItems(inner)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}

		v, _, errMsg := parseValue(p)
		if errMsg != "" {
			return nil, errMsg
		}

		if s, ok := v.(string); ok {
			out = append(out, s)
		} else {
			out = append(out, p)
		}
	}

	return out, ""
}

func splitListItems(inner string) []string {
	var out []string

	start := 0
	var quote byte
	escaped := false

	for i := range len(inner) {
		ch := inner[i]
		if quote != 0 {
			if escaped {
				escaped = false

				continue
			}

			if ch == '\\' && quote == '"' {
				escaped = true
			} else if ch == quote {
				quote = 0
			}

			continue
		}

		switch ch {
		case '"', '\'':
			quote = ch
		case ',':
			out = append(out, strings.TrimSpace(inner[start:i]))
			start = i + 1
		default:
		}
	}

	out = append(out, strings.TrimSpace(inner[start:]))

	return out
}

func parseScalarToken(raw string) any {
	switch strings.ToLower(raw) {
	case "true":
		return true
	case "false":
		return false
	default:
	}

	if iv, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return iv
	}

	if strings.ContainsAny(raw, ".eE") {
		if fv, err := strconv.ParseFloat(raw, 64); err == nil {
			return fv
		}
	}

	return raw
}

func trimSpan(s string, off int) textSpan {
	lead := countAnyWS(s)
	trimmed := trimRightAnyWS(s[lead:])

	return textSpan{text: trimmed, offset: off + lead}
}

func isAnyWS(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func countAnyWS(s string) int {
	i := 0
	for i < len(s) && isAnyWS(s[i]) {
		i++
	}

	return i
}

func trimRightAnyWS(s string) string {
	end := len(s)
	for end > 0 && isAnyWS(s[end-1]) {
		end--
	}

	return s[:end]
}

func isHorizWS(b byte) bool {
	return b == ' ' || b == '\t'
}

func countHorizWS(s string) int {
	i := 0
	for i < len(s) && isHorizWS(s[i]) {
		i++
	}

	return i
}

func isExplanationStart(s string) bool {
	if s == "" {
		return false
	}

	if strings.HasPrefix(s, "--") || strings.HasPrefix(s, "//") || s[0] == '#' || s[0] == '(' {
		return true
	}

	return len(s) >= len("reason=") && strings.EqualFold(s[:len("reason=")], "reason=")
}

func hasPrefixWord(lower, kw string) bool {
	if !strings.HasPrefix(lower, kw) {
		return false
	}

	if len(lower) == len(kw) {
		return true
	}

	return isHorizWS(lower[len(kw)])
}

func hasWordOrExplain(lower, kw string) bool {
	if !strings.HasPrefix(lower, kw) {
		return false
	}

	if len(lower) == len(kw) {
		return true
	}

	next := lower[len(kw)]

	return isHorizWS(next) || isExplanationStart(lower[len(kw):])
}

func hasKeywordArg(lower, kw string) bool {
	if !strings.HasPrefix(lower, kw) || len(lower) == len(kw) {
		return false
	}

	next := lower[len(kw)]

	return next == '=' || isHorizWS(next)
}

func stripKeywordArg(raw string, off int, kw string) (string, int) {
	rest := raw[len(kw):]
	off += len(kw)
	ws := countHorizWS(rest)
	rest = rest[ws:]
	off += ws
	if strings.HasPrefix(rest, "=") {
		rest = rest[1:]
		off++
	}

	ws = countHorizWS(rest)

	return rest[ws:], off + ws
}

func hasKeywordOrEmpty(lower, kw string) bool {
	if !strings.HasPrefix(lower, kw) {
		return false
	}

	if len(lower) == len(kw) {
		return true
	}

	next := lower[len(kw)]

	return isHorizWS(next) || next == ':' || next == '='
}

func stripNextLineArg(raw string, off int, kw string) (string, int) {
	rest := raw[len(kw):]
	off += len(kw)
	ws := countHorizWS(rest)
	rest = rest[ws:]
	off += ws
	if strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, "=") {
		rest = rest[1:]
		off++
	}

	ws = countHorizWS(rest)

	return rest[ws:], off + ws
}
