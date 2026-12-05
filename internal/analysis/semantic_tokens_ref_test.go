package analysis

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/foldkey"
	"github.com/paulourio/bqlang/internal/syntax"
)

// refExtractScannerTokens is extractScannerTokens before the kind table
// and the keyword UpperSet, kept to compare the two on any input.
func refExtractScannerTokens(src string, tokens []syntax.Token) []ByteSemanticToken {
	userMacros := refCollectJinjaMacroNames(src, tokens)
	out := make([]ByteSemanticToken, 0, len(tokens))

	for i, tok := range tokens {
		if int(tok.End) > int(tok.Start) && (tok.Kind == syntax.TokenComment || tok.Kind == syntax.TokenJinjaComment) {
			out = appendCommentSemanticTokens(out, src, tok)

			continue
		}

		if bt, ok := refClassifyScannerToken(src, tokens, i, tok, userMacros); ok {
			out = append(out, bt)
		}
	}

	return out
}

func refCollectJinjaMacroNames(src string, tokens []syntax.Token) map[string]struct{} {
	macros := make(map[string]struct{})
	for i, tok := range tokens {
		if tok.Kind == syntax.TokenJinjaTagKeyword && tok.Text(src) == "macro" {
			if next, ok := nextNonTriviaToken(tokens, i+1); ok && next.Kind == syntax.TokenJinjaIdent {
				macros[next.Text(src)] = struct{}{}
			}
		}
	}

	return macros
}

func refClassifyScannerToken(
	src string,
	tokens []syntax.Token,
	idx int,
	tok syntax.Token,
	userMacros map[string]struct{},
) (ByteSemanticToken, bool) {
	if int(tok.End) <= int(tok.Start) {
		return ByteSemanticToken{}, false
	}

	switch tok.Kind {
	case syntax.TokenComment, syntax.TokenJinjaComment:
		return ByteSemanticToken{Start: int(tok.Start), End: int(tok.End), Type: TokenComment, Priority: priorityScanner}, true
	case syntax.TokenString, syntax.TokenBytes, syntax.TokenJinjaString:
		return ByteSemanticToken{Start: int(tok.Start), End: int(tok.End), Type: TokenString, Priority: priorityScanner}, true
	case syntax.TokenNumber, syntax.TokenJinjaNumber:
		return ByteSemanticToken{Start: int(tok.Start), End: int(tok.End), Type: TokenNumber, Priority: priorityScanner}, true
	case syntax.TokenParam:
		return ByteSemanticToken{Start: int(tok.Start), End: int(tok.End), Type: TokenParameter, Priority: priorityScanner}, true
	case syntax.TokenSysVar:
		return ByteSemanticToken{
			Start: int(tok.Start), End: int(tok.End), Type: TokenVariable,
			Modifiers: ModReadonly | ModDefaultLibrary, Priority: priorityScanner,
		}, true
	case syntax.TokenOperator, syntax.TokenJinjaOperator:
		return ByteSemanticToken{Start: int(tok.Start), End: int(tok.End), Type: TokenOperator, Priority: priorityScanner}, true
	case syntax.TokenJinjaExprOpen, syntax.TokenJinjaExprClose,
		syntax.TokenJinjaBlockOpen, syntax.TokenJinjaBlockClose, syntax.TokenJinjaTagKeyword:
		return ByteSemanticToken{Start: int(tok.Start), End: int(tok.End), Type: TokenMacro, Priority: priorityScanner}, true
	case syntax.TokenJinjaKeyword:
		return ByteSemanticToken{Start: int(tok.Start), End: int(tok.End), Type: TokenKeyword, Priority: priorityScanner}, true
	case syntax.TokenJinjaIdent:
		return classifyJinjaIdent(src, tokens, idx, tok, userMacros), true
	case syntax.TokenIdent:
		if tok.Mode == syntax.ModeSQL {
			if _, ok := foldkey.Upper(sqlKeywordSet, tok.Text(src)); ok {
				return ByteSemanticToken{Start: int(tok.Start), End: int(tok.End), Type: TokenKeyword, Priority: priorityScanner}, true
			}
		}

		return ByteSemanticToken{}, false
	default:
		return ByteSemanticToken{}, false
	}
}

var refSemanticFragments = []string{
	"SELECT", "select", "sElEcT", "safe_cast", "SAFE_CAST", "assert_rows_modified", "struct", "x", "col_1",
	"ſelect", "ıf", "café", "日本", "\xff", syntax.UTF8BOM, " ", "\n", "\r\n", "\t", ";", ",", ".", "(", ")",
	"-- noqa\n", "/* c */", "'s'", "b'y'", "1.5", "@p", "@@sys", "+", "|>", "`t`",
	"{{ ref('m') }}", "{{ x | upper }}", "{{ f(1) }}", "{{ this }}", "{{ m(1) }}", "{{ m }}", "{{ M }}",
	"{% macro m(a) %}", "{% macro  M() %}", "{%- macro -%}", "{% endmacro %}", "{% if a in b and not c %}",
	"{% set v = 1 %}", "{{ v }}", "{# j #}", "{% raw %}{{ x }}{% endraw %}", "{{ 0x1F ~ 'q' }}",
}

func randomSemanticText(rng *rand.Rand) string {
	var b strings.Builder
	for range 1 + rng.IntN(30) {
		if rng.IntN(10) == 0 {
			b.WriteByte(byte(rng.IntN(256)))

			continue
		}

		b.WriteString(refSemanticFragments[rng.IntN(len(refSemanticFragments))])
	}

	return b.String()
}

// TestExtractScannerTokensMatchesReference compares extractScannerTokens
// with the version before the kind table on the corpus, on random texts
// with Jinja, keywords in mixed case, non-ASCII bytes and the byte order
// mark, and on token slices that no scan produces, whose identifiers span
// non-ASCII text that strings.ToUpper folds to a keyword.
func TestExtractScannerTokensMatchesReference(t *testing.T) {
	files, err := filepath.Glob("../../e2e/testdata/bqlint_corpus/*/*.sql")
	require.NoError(t, err)
	require.NotEmpty(t, files)

	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoError(t, err)

		src := string(b)
		tokens := syntax.Scan(src)
		require.Equal(t, refExtractScannerTokens(src, tokens), extractScannerTokens(src, tokens), f)
	}

	rng := rand.New(rand.NewPCG(11, 12))
	for range 20000 {
		src := randomSemanticText(rng)
		tokens := syntax.Scan(src)
		require.Equal(t, refExtractScannerTokens(src, tokens), extractScannerTokens(src, tokens), "%q", src)

		for i := range tokens {
			if rng.IntN(3) == 0 {
				tokens[i].Kind = syntax.TokenKind(rng.IntN(int(syntax.TokenJinjaRawBody) + 2))
				tokens[i].Mode = syntax.ScannerMode(rng.IntN(int(syntax.ModeJinjaComment) + 1))
				tokens[i].End += int32(rng.IntN(5) - 2)
			}
		}
		require.Equal(t, refExtractScannerTokens(src, tokens), extractScannerTokens(src, tokens), "%q %v", src, tokens)
	}
}
