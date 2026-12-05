package analysis

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

// linearOrigRange and linearHeaderRange are statementOrigRange and
// statementHeaderRange as they were before tokensFrom: a walk from the
// first token of the document.
func linearOrigRange(snap *DocumentSnapshot, st *AnalyzedStatement) syntax.Range {
	start := max(st.OrigSpan.Start, 0)
	end := max(st.OrigSpan.End, start)

	for _, tok := range snap.Tokens {
		if int(tok.End) <= start {
			continue
		}
		if int(tok.Start) >= end {
			break
		}
		if !tok.IsTrivia() {
			start = int(tok.Start)

			break
		}
	}

	return snap.LineIndex.RangeAt(start, end)
}

func linearHeaderRange(snap *DocumentSnapshot, st *AnalyzedStatement) syntax.Range {
	start := max(st.OrigSpan.Start, 0)
	end := max(st.OrigSpan.End, start)

	for _, tok := range snap.Tokens {
		if int(tok.End) <= start {
			continue
		}
		if int(tok.Start) >= end {
			break
		}
		if !tok.IsTrivia() && int(tok.End) > int(tok.Start) {
			return snap.LineIndex.RangeAt(int(tok.Start), int(tok.End))
		}
	}

	return tokenRangeAtOffset(snap.LineIndex, snap.Tokens, snap.Text, start)
}

// TestStatementRangesMatchLinearWalk checks the cost ranges against the
// linear walk on every corpus file and on a Jinja document: on each
// statement's span, and on spans that start inside a token, in trivia, at
// the end of the text or past it, or end before they start.
func TestStatementRangesMatchLinearWalk(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob(filepath.Join("..", "..", "e2e", "testdata", "bqlint_corpus", "*", "*.sql"))
	require.NoError(t, err)
	require.NotEmpty(t, files)

	texts := []string{
		"",
		"-- only a comment\n",
		"{% if x %}\nSELECT 1;\n{% else %}\n/* c */ SELECT 2;\n{% endif %}\n\n  SELECT {{ col }} FROM t;  -- end",
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		require.NoError(t, err)
		texts = append(texts, string(data))
	}

	rng := rand.New(rand.NewPCG(1, 2))
	checked := 0

	for _, text := range texts {
		tokens := syntax.Scan(text)
		snap := &DocumentSnapshot{Text: text, Tokens: tokens, LineIndex: syntax.NewLineIndex(text)}

		var spans []syntax.ByteSpan
		for _, st := range syntax.SplitStatements(text, tokens) {
			spans = append(spans, syntax.ByteSpan{Start: st.Start, End: st.End})
		}
		for _, tok := range tokens {
			spans = append(spans,
				syntax.ByteSpan{Start: int(tok.Start), End: len(text)},
				syntax.ByteSpan{Start: (int(tok.Start) + int(tok.End)) / 2, End: int(tok.End) + 1})
		}
		for range 200 {
			a, b := rng.IntN(len(text)+3)-1, rng.IntN(len(text)+3)-1
			spans = append(spans, syntax.ByteSpan{Start: a, End: b})
		}
		spans = append(spans, syntax.ByteSpan{Start: len(text), End: len(text)}, syntax.ByteSpan{Start: len(text) + 5, End: len(text) + 9})

		for _, sp := range spans {
			st := &AnalyzedStatement{OrigSpan: sp, statementData: &statementData{}}
			require.Equal(t, linearOrigRange(snap, st), statementOrigRange(snap, st), "orig range of %v in %q", sp, abbreviate(text))
			require.Equal(t, linearHeaderRange(snap, st), statementHeaderRange(snap, st), "header range of %v in %q", sp, abbreviate(text))
			checked++
		}
	}

	t.Logf("%d spans in %d texts", checked, len(texts))
}

func abbreviate(s string) string {
	if len(s) > 60 {
		return s[:60] + "…"
	}

	return s
}
