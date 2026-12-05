package lsp

import (
	"strings"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

// Syntax repair quick fixes. They are keyed off the compiler's "syntax"
// diagnostic rather than a lint rule, because GoogleSQL rejects the input
// before any rule runs, and they never come with a noqa action: a syntax
// error cannot be suppressed.

// setOpRepair is one keyword insertion that completes a bare set operation.
type setOpRepair struct {
	title     string
	edit      ByteEdit
	preferred bool
}

// bareSetOpMessages are the parser messages for a set operation that lacks
// its mandatory ALL or DISTINCT modifier. The second form is the one
// GoogleSQL reports for a bare EXCEPT, which it reads as a possible
// SELECT * EXCEPT (...) column list.
var bareSetOpMessages = []string{
	"Expected keyword ALL or keyword DISTINCT",
	"must be followed by ALL, DISTINCT",
}

func isBareSetOpError(d analysis.Diagnostic) bool {
	if d.Code != analysis.DiagCodeSyntax {
		return false
	}

	for _, m := range bareSetOpMessages {
		if strings.Contains(d.Message, m) {
			return true
		}
	}

	return false
}

// bareSetOpRepairs returns the repairs for a bare UNION, INTERSECT, or EXCEPT
// syntax error in text. UNION gets both ALL and DISTINCT, since only the
// author knows whether duplicate rows matter, and neither is preferred.
// INTERSECT and EXCEPT get only DISTINCT, the one form BigQuery accepts,
// which is preferred. Inserted keywords follow the keyword_style of opts, or
// the case of the written operator when the style keeps case as written.
func bareSetOpRepairs(text string, li *syntax.LineIndex, d analysis.Diagnostic, opts *formatter.PrintOptions) []setOpRepair {
	if !isBareSetOpError(d) || li == nil {
		return nil
	}

	op, ok := bareSetOpToken(text, li.ByteOffset(d.Range.Start))
	if !ok {
		return nil
	}

	written := op.Text(text)
	opName := strings.ToUpper(written)
	keyword := func(kw string) string { return setOpKeywordCase(kw, written, opts) }

	repair := func(modifier string, preferred bool) setOpRepair {
		return setOpRepair{
			title:     "Use " + opName + " " + modifier,
			edit:      ByteEdit{Start: int(op.End), End: int(op.End), NewText: " " + keyword(modifier)},
			preferred: preferred,
		}
	}

	if opName == "UNION" {
		return []setOpRepair{repair("ALL", false), repair("DISTINCT", false)}
	}

	return []setOpRepair{repair("DISTINCT", true)}
}

// bareSetOpToken finds the set operation keyword a bare-set-operation error
// at byte offset at refers to. The parser reports the token after the
// operator (UNION, INTERSECT, and pipe operators) or the operator itself
// (EXCEPT), so the token starting at offset is tried first, then the
// previous significant token. Operators inside Jinja tags never qualify.
func bareSetOpToken(text string, at int) (syntax.Token, bool) {
	tokens := syntax.Scan(text)

	prev := -1
	for i, tok := range tokens {
		if int(tok.Start) >= at {
			if int(tok.Start) == at && isSetOpKeyword(text, tok) {
				return tok, true
			}

			break
		}

		if !tok.IsTrivia() {
			prev = i
		}
	}

	if prev < 0 || int(tokens[prev].End) > at || !isSetOpKeyword(text, tokens[prev]) {
		return syntax.Token{}, false
	}

	return tokens[prev], true
}

func isSetOpKeyword(text string, tok syntax.Token) bool {
	if tok.Kind != syntax.TokenIdent || tok.IsJinja() {
		return false
	}

	switch strings.ToUpper(tok.Text(text)) {
	case "UNION", "INTERSECT", "EXCEPT":
		return true
	default:
		return false
	}
}

func setOpKeywordCase(kw, written string, opts *formatter.PrintOptions) string {
	style := formatter.Unspecified
	if opts != nil {
		style = opts.KeywordStyle
	}

	if style == formatter.AsIs || style == formatter.Unspecified {
		if written == strings.ToLower(written) {
			return strings.ToLower(kw)
		}

		return kw
	}

	return formatter.ApplyCase(kw, style)
}
