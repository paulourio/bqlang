package rules

import (
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

// --- BQI011: legacy SQL dialect constructs ---
//
// Legacy SQL usually fails to parse as GoogleSQL, so this rule is lexical: it
// inspects the document token stream and keeps reporting when the statement
// produced only a syntax diagnostic. A #legacySQL pragma marks the whole file
// as legacy; it is then the single finding, so each bracketed reference is
// not reported again on top of the syntax error it already causes.

func checkBQI011(ctx *LexicalContext) {
	if ctx == nil || !ctx.TriggerMask.HasAny(syntax.MaskHasLegacySQL|syntax.MaskHasLegacyRef) {
		return
	}

	toks := ctx.Tokens
	src := ctx.Source
	if ctx.TriggerMask.Has(syntax.MaskHasLegacySQL) {
		for _, tok := range toks {
			if tok.Mode == syntax.ModeSQL && tok.Kind == syntax.TokenComment && isLegacySQLPragma(tok.Text(src)) {
				ctx.Report(Finding{
					Span:    syntax.ByteSpan{Start: tok.Start, End: tok.End},
					Message: "#legacySQL selects the deprecated legacy SQL dialect; migrate the query to GoogleSQL",
				})

				return
			}
		}
	}

	sig := significantSQLTokens(toks)
	for i := 0; i < len(sig); i++ {
		tok := toks[sig[i]]
		switch {
		case tok.Kind == syntax.TokenIdent && isLegacyTableFunction(tok.Text(src)) &&
			i+1 < len(sig) && toks[sig[i+1]].Text(src) == "(":
			ctx.Report(Finding{
				Span: syntax.ByteSpan{Start: tok.Start, End: tok.End},
				Message: strings.ToUpper(tok.Text(src)) +
					" is a legacy SQL table wildcard function; use a wildcard table with _TABLE_SUFFIX",
			})
		case tok.Kind == syntax.TokenPunct && tok.Text(src) == "[":
			end, ok := legacyBracketRef(toks, sig, i, src)
			if !ok {
				continue
			}

			span := syntax.ByteSpan{Start: tok.Start, End: toks[sig[end]].End}
			ctx.Report(Finding{
				Span: span,
				Message: "legacy SQL table reference " + src[span.Start:span.End] +
					"; GoogleSQL uses `project.dataset.table`",
			})

			i = end
		default:
		}
	}
}

// isLegacySQLPragma reports whether a "#" comment is the #legacySQL pragma.
func isLegacySQLPragma(text string) bool {
	if !strings.HasPrefix(text, "#") {
		return false
	}

	rest := strings.TrimLeft(text[1:], " \t")
	const word = "legacysql"
	if len(rest) < len(word) || !strings.EqualFold(rest[:len(word)], word) {
		return false
	}

	if len(rest) == len(word) {
		return true
	}

	c := rest[len(word)]

	return c != '_' && (c < '0' || c > '9') && (c|0x20 < 'a' || c|0x20 > 'z')
}

func isLegacyTableFunction(word string) bool {
	switch strings.ToUpper(word) {
	case "TABLE_DATE_RANGE", "TABLE_DATE_RANGE_STRICT", "TABLE_QUERY":
		return true
	default:
		return false
	}
}

// significantSQLTokens returns indices of non-trivia SQL-mode tokens.
func significantSQLTokens(toks []syntax.Token) []int {
	out := make([]int, 0, len(toks)/2)
	for i, t := range toks {
		if t.Mode == syntax.ModeSQL && !t.IsTrivia() {
			out = append(out, i)
		}
	}

	return out
}

// legacyBracketRef matches "[project:dataset.table]" (any bracket holding a
// dotted name with a ':' project separator) or "[dataset.table]" directly
// directly after FROM or JOIN. It returns the index in sig of
// the closing bracket.
func legacyBracketRef(toks []syntax.Token, sig []int, open int, src string) (int, bool) {
	colons, dots := 0, 0
	for j := open + 1; j < len(sig); j++ {
		tok := toks[sig[j]]
		text := tok.Text(src)
		switch {
		case text == "]":
			if dots == 0 || j == open+1 {
				return 0, false
			}

			if colons > 0 || legacyRefContext(toks, sig, open, src) {
				return j, true
			}

			return 0, false
		case text == ":":
			colons++
		case text == ".":
			dots++
		case text == "-" || tok.Kind == syntax.TokenIdent || tok.Kind == syntax.TokenNumber:
		default:
			return 0, false
		}
	}

	return 0, false
}

// legacyRefContext reports whether the token before sig[open] is FROM or JOIN.
func legacyRefContext(toks []syntax.Token, sig []int, open int, src string) bool {
	if open == 0 {
		return false
	}

	prev := toks[sig[open-1]]
	text := strings.ToUpper(prev.Text(src))

	return prev.Kind == syntax.TokenIdent && (text == "FROM" || text == "JOIN")
}
