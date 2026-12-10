package lintcli

import (
	"slices"
	"sort"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
)

// noqaPlan is the result of baselining one source: the rewritten text, the
// directives added, and the findings that could not be suppressed inline.
type noqaPlan struct {
	Source  string
	Added   []noqaAddition
	Skipped []noqaSkip
}

// noqaAddition records suppression codes added for one 0-based source line
// (line numbers refer to the input of planNoqaBaseline).
type noqaAddition struct {
	Line     int
	Codes    []string
	NextLine bool // placed as a preceding "-- bqlint: ignore-next-line" comment
}

// noqaSkip records a finding left unsuppressed and why.
type noqaSkip struct {
	Line   int
	Col    int
	Code   string
	Reason string
}

const (
	skipReasonNonSuppressible = "compiler and noqa meta diagnostics cannot be suppressed"
	skipReasonUnsafeLine      = "line starts and ends inside a multi-line string, comment, or Jinja tag"
)

type noqaLine struct {
	line  int
	col   int
	codes []string
	edit  *linter.Edit // inline edit template from the first diagnostic with one
	code  string       // code embedded in edit.NewText
}

type noqaInsert struct {
	at   int
	end  int
	text string
}

// planNoqaBaseline inserts suppressions for every suppressible diagnostic in
// diags (which must come from linting src). Codes sharing a line are merged
// into one directive, or appended to an existing "-- noqa:" list on that
// line, using the linter's NoqaEdit placement. When a line ends inside a
// multi-line literal or template tag, the codes go on a new
// "-- bqlint: ignore-next-line" line above it if that position is plain SQL;
// otherwise the finding is skipped. The function is pure and deterministic.
func planNoqaBaseline(src string, diags []linter.Diagnostic) noqaPlan {
	lines, skipped := groupNoqaLines(diags)
	if len(lines) == 0 {
		return noqaPlan{Source: src, Skipped: skipped}
	}

	tokens, _ := syntax.ScanWithFlags(src)
	li := syntax.NewLineIndex(src)
	newline := "\n"
	if strings.Contains(src, "\r\n") {
		newline = "\r\n"
	}

	var (
		inserts []noqaInsert
		added   []noqaAddition
		inline  []noqaLine
	)

	for _, nl := range lines {
		if nl.edit != nil {
			inline = append(inline, nl)

			continue
		}

		at, ok := nextLineInsertPos(tokens, li, nl.line)
		if !ok {
			for _, c := range nl.codes {
				skipped = append(skipped, noqaSkip{Line: nl.line, Col: nl.col, Code: c, Reason: skipReasonUnsafeLine})
			}

			continue
		}

		indent := leadingHorizWS(src[at:li.LineEnd(nl.line)])
		inserts = append(inserts, noqaInsert{
			at:   at,
			end:  at,
			text: indent + "-- bqlint: ignore-next-line " + strings.Join(nl.codes, ", ") + newline,
		})
		added = append(added, noqaAddition{Line: nl.line, Codes: nl.codes, NextLine: true})
	}

	// ignore-next-line directives cover a whole statement when it starts on
	// the target line; drop inline codes they already suppress so the
	// baseline never produces an unused (BQL001) directive.
	covered := coverageAfterInserts(src, inserts)

	for _, nl := range inline {
		codes := slices.DeleteFunc(slices.Clone(nl.codes), func(c string) bool {
			return covered(c, nl.line)
		})
		if len(codes) == 0 {
			continue
		}

		joined := strings.Join(codes, ", ")
		inserts = append(inserts, noqaInsert{
			at:   nl.edit.Start,
			end:  nl.edit.End,
			text: strings.Replace(nl.edit.NewText, nl.code, joined, 1),
		})
		added = append(added, noqaAddition{Line: nl.line, Codes: codes})
	}

	sort.Slice(added, func(i, j int) bool { return added[i].Line < added[j].Line })
	sortSkips(skipped)

	return noqaPlan{Source: applyInserts(src, inserts), Added: added, Skipped: skipped}
}

// groupNoqaLines buckets suppressible diagnostics by start line with sorted,
// de-duplicated codes and reports non-suppressible ones as skipped.
func groupNoqaLines(diags []linter.Diagnostic) ([]noqaLine, []noqaSkip) {
	byLine := make(map[int]*noqaLine)
	var skipped []noqaSkip

	for i := range diags {
		d := &diags[i]
		line, col := d.Range.Start.Line, d.Range.Start.Character
		if linter.IsNonSuppressibleCode(d.Code) {
			skipped = append(skipped, noqaSkip{Line: line, Col: col, Code: d.Code, Reason: skipReasonNonSuppressible})

			continue
		}

		nl, ok := byLine[line]
		if !ok {
			nl = &noqaLine{line: line, col: col}
			byLine[line] = nl
		}

		if !slices.Contains(nl.codes, d.Code) {
			nl.codes = append(nl.codes, d.Code)
		}

		if nl.edit == nil && d.NoqaEdit != nil && strings.Contains(d.NoqaEdit.NewText, d.Code) {
			ed := *d.NoqaEdit
			nl.edit, nl.code = &ed, d.Code
		}
	}

	out := make([]noqaLine, 0, len(byLine))
	for _, nl := range byLine {
		slices.Sort(nl.codes)
		out = append(out, *nl)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].line < out[j].line })

	return out, skipped
}

// nextLineInsertPos returns where a "-- bqlint: ignore-next-line" comment for
// line can be inserted: the line start, provided the preceding line break is
// plain SQL (not inside a literal, comment, or Jinja tag) and the first
// non-trivia token after it lies on line, so the directive targets it.
func nextLineInsertPos(tokens []syntax.Token, li *syntax.LineIndex, line int) (int, bool) {
	at := li.LineStart(line)
	if at > 0 {
		tok, _, ok := syntax.TokenAt(tokens, at-1)
		if !ok || tok.Mode != syntax.ModeSQL || (tok.Kind != syntax.TokenNewline && tok.Kind != syntax.TokenWhitespace) {
			return 0, false
		}
	}

	_, idx, ok := syntax.TokenAt(tokens, at)
	if !ok {
		return 0, false
	}

	for ; idx < len(tokens); idx++ {
		if !tokens[idx].IsTrivia() {
			return at, li.PositionAt(int(tokens[idx].Start)).Line == line
		}
	}

	return 0, false
}

// coverageAfterInserts reports whether code on original line would already be
// suppressed by the inserted ignore-next-line directives, using the linter's
// own suppression semantics on the rewritten source.
func coverageAfterInserts(src string, inserts []noqaInsert) func(code string, line int) bool {
	if len(inserts) == 0 {
		return func(string, int) bool { return false }
	}

	rewritten := applyInserts(src, inserts)
	tokens, mask := syntax.ScanWithFlags(rewritten)
	idx := linter.ParseSuppressions(rewritten, tokens, mask, nil, nil)
	li := syntax.NewLineIndex(src)

	return func(code string, line int) bool {
		shift := 0
		lineStart := li.LineStart(line)
		for _, in := range inserts {
			if in.at <= lineStart {
				shift++
			}
		}

		return idx.MatchAndMark(code, line+shift)
	}
}

func applyInserts(src string, inserts []noqaInsert) string {
	if len(inserts) == 0 {
		return src
	}

	sorted := slices.Clone(inserts)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].at != sorted[j].at {
			return sorted[i].at < sorted[j].at
		}

		return sorted[i].end < sorted[j].end
	})

	var b strings.Builder
	b.Grow(len(src) + 32*len(sorted))
	prev := 0
	for _, in := range sorted {
		b.WriteString(src[prev:in.at])
		b.WriteString(in.text)
		prev = max(prev, in.end)
	}

	b.WriteString(src[prev:])

	return b.String()
}

func leadingHorizWS(s string) string {
	n := 0
	for n < len(s) && (s[n] == ' ' || s[n] == '\t') {
		n++
	}

	return s[:n]
}

func sortSkips(s []noqaSkip) {
	sort.Slice(s, func(i, j int) bool {
		if s[i].Line != s[j].Line {
			return s[i].Line < s[j].Line
		}

		if s[i].Col != s[j].Col {
			return s[i].Col < s[j].Col
		}

		return s[i].Code < s[j].Code
	})
}
