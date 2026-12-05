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
	if ctx.TriggerMask.Has(syntax.MaskHasLegacySQL) && reportLegacySQLPragma(ctx, toks, src) {
		return
	}

	prevSigIdx := -1
	for i := 0; i < len(toks); i++ {
		tok := toks[i]
		if tok.Mode != syntax.ModeSQL || tok.IsTrivia() {
			continue
		}

		if nextIdx, handled := checkBQI011Token(ctx, toks, src, i, prevSigIdx); handled {
			prevSigIdx = nextIdx
			i = nextIdx

			continue
		}

		prevSigIdx = i
	}
}

func reportLegacySQLPragma(ctx *LexicalContext, toks []syntax.Token, src string) bool {
	for _, tok := range toks {
		if tok.Mode == syntax.ModeSQL && tok.Kind == syntax.TokenComment && isLegacySQLPragma(tok.Text(src)) {
			ctx.Report(Finding{
				Span:    syntax.ByteSpan{Start: int(tok.Start), End: int(tok.End)},
				Message: "#legacySQL selects the deprecated legacy SQL dialect; migrate the query to GoogleSQL",
			})

			return true
		}
	}

	return false
}

func checkBQI011Token(
	ctx *LexicalContext,
	toks []syntax.Token,
	src string,
	idx, prevSigIdx int,
) (int, bool) {
	tok := toks[idx]
	switch {
	case tok.Kind == syntax.TokenIdent && isLegacyTableFunction(tok.Text(src)):
		nextIdx := nextSignificantSQLToken(toks, idx+1)
		if nextIdx >= 0 && toks[nextIdx].Text(src) == "(" {
			ctx.Report(Finding{
				Span: syntax.ByteSpan{Start: int(tok.Start), End: int(tok.End)},
				Message: strings.ToUpper(tok.Text(src)) +
					" is a legacy SQL table wildcard function; use a wildcard table with _TABLE_SUFFIX",
			})
		}

		return idx, false
	case tok.Kind == syntax.TokenPunct && tok.Text(src) == "[":
		endIdx, ok := legacyBracketRef(toks, idx, prevSigIdx, src)
		if !ok {
			return idx, false
		}

		span := syntax.ByteSpan{Start: int(tok.Start), End: int(toks[endIdx].End)}
		ctx.Report(Finding{
			Span: span,
			Message: "legacy SQL table reference " + src[span.Start:span.End] +
				"; GoogleSQL uses `project.dataset.table`",
		})

		return endIdx, true
	default:
		return idx, false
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
	switch len(word) {
	case len("TABLE_QUERY"):
		return strings.EqualFold(word, "TABLE_QUERY")
	case len("TABLE_DATE_RANGE"):
		return strings.EqualFold(word, "TABLE_DATE_RANGE")
	case len("TABLE_DATE_RANGE_STRICT"):
		return strings.EqualFold(word, "TABLE_DATE_RANGE_STRICT")
	default:
		return false
	}
}

func nextSignificantSQLToken(toks []syntax.Token, start int) int {
	for i := start; i < len(toks); i++ {
		if toks[i].Mode == syntax.ModeSQL && !toks[i].IsTrivia() {
			return i
		}
	}

	return -1
}

// legacyBracketRef matches "[project:dataset.table]" (any bracket holding a
// dotted name with a ':' project separator) or "[dataset.table]" directly
// after FROM or JOIN. It returns the index in toks of the closing bracket.
func legacyBracketRef(toks []syntax.Token, openIdx, prevSigIdx int, src string) (int, bool) {
	colons, dots, inner := 0, 0, 0
	for j := openIdx + 1; j < len(toks); j++ {
		tok := toks[j]
		if tok.Mode != syntax.ModeSQL || tok.IsTrivia() {
			continue
		}

		text := tok.Text(src)
		switch {
		case text == "]":
			if dots == 0 || inner == 0 {
				return 0, false
			}

			if colons > 0 || legacyRefContext(toks, prevSigIdx, src) {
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

		inner++
	}

	return 0, false
}

// legacyRefContext reports whether the previous significant SQL token is FROM or JOIN.
func legacyRefContext(toks []syntax.Token, prevSigIdx int, src string) bool {
	if prevSigIdx < 0 {
		return false
	}

	prev := toks[prevSigIdx]
	if prev.Kind != syntax.TokenIdent {
		return false
	}

	text := prev.Text(src)

	return len(text) == 4 && (strings.EqualFold(text, "FROM") || strings.EqualFold(text, "JOIN"))
}
