package lsp

import (
	"encoding/json"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
)

func TestMinimalReplacementBounds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, old, new string
		wantStart      int
		wantOldEnd     int
	}{
		{name: "ascii middle", old: "SELECT COUNT(1) FROM t", new: "SELECT COUNT(*) FROM t", wantStart: 13, wantOldEnd: 14},
		{name: "append", old: "SELECT 1", new: "SELECT 1;", wantStart: 8, wantOldEnd: 8},
		{name: "delete", old: "SELECT a AS a FROM t", new: "SELECT a FROM t", wantStart: 9, wantOldEnd: 14},
		// é (C3 A9) and è (C3 A8) share a lead byte: never split it.
		{name: "shared lead byte", old: "'é'", new: "'è'", wantStart: 1, wantOldEnd: 3},
		// 😀 (F0 9F 98 80) and 😁 (F0 9F 98 81) share three bytes.
		{name: "astral rune", old: "x😀y", new: "x😁y", wantStart: 1, wantOldEnd: 5},
		// Inserting between \r and \n would split the pair: back off before the \r.
		{name: "crlf", old: "a\r\nb", new: "a\r\r\nb", wantStart: 1, wantOldEnd: 1},
		{name: "repeated suffix does not overlap prefix", old: "aaaa", new: "aa", wantStart: 2, wantOldEnd: 4},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			start, oldEnd, newEnd := minimalReplacementBounds(tt.old, tt.new)
			assert.Equal(t, tt.wantStart, start, "start")
			assert.Equal(t, tt.wantOldEnd, oldEnd, "oldEnd")
			assert.Equal(t, tt.new, tt.old[:start]+tt.new[start:newEnd]+tt.old[oldEnd:], "round trip")
			assert.True(t, utf8.ValidString(tt.new[start:newEnd]), "replacement is valid UTF-8")
		})
	}
}

func TestMinimalTextEditUTF16Range(t *testing.T) {
	t.Parallel()

	old := "SELECT '😀', COUNT(1)\nFROM t"
	te, ok := minimalTextEdit(syntax.NewLineIndex(old), old, "SELECT '😀', COUNT(*)\nFROM t")
	require.True(t, ok)
	// "SELECT '" is 8 units, 😀 is 2, "', COUNT(" is 9: the 1 sits at UTF-16 column 19.
	assert.Equal(t, Range{Start: Position{Character: 19}, End: Position{Character: 20}}, te.Range)
	assert.Equal(t, "*", te.NewText)

	_, ok = minimalTextEdit(syntax.NewLineIndex(old), old, old)
	assert.False(t, ok)
}

func TestResolveDiagFixesTrustsOnlyCurrentVersionData(t *testing.T) {
	t.Parallel()

	text := "SELECT COUNT(1) FROM t\n"
	data, err := json.Marshal(DiagnosticFixData{
		Schema:     DiagnosticFixDataVersion,
		DocVersion: 7,
		Code:       "CV04",
		Fixes:      []FixData{{Title: "CV04: x", Applicability: "safe", Edits: []ByteEdit{{Start: 13, End: 14, NewText: "*"}}}},
	})
	require.NoError(t, err)

	cd := clientDiagnostic{Code: "CV04", Data: data}
	current := analysis.LintState{Version: 7, Text: text, LineIndex: syntax.NewLineIndex(text)}

	// Same version: the data payload alone is enough (no current diagnostics needed).
	df, ok := resolveDiagFixes(cd, current, Range{})
	require.True(t, ok)
	require.Len(t, df.fixes, 1)
	assert.Equal(t, 13, df.fixes[0].Edits[0].Start)

	// Newer version without a matching diagnostic: stale offsets are discarded.
	current.Version = 8
	_, ok = resolveDiagFixes(cd, current, Range{})
	assert.False(t, ok)

	// Newer version with a recomputed diagnostic: its fresh offsets win.
	current.Diagnostics = []analysis.Diagnostic{{
		Code:  "CV04",
		Range: syntax.Range{Start: syntax.Position{Line: 1, Character: 7}, End: syntax.Position{Line: 1, Character: 15}},
		Fixes: []linter.Fix{{
			Applicability: linter.ApplicabilitySafe,
			Edits:         []linter.Edit{{Start: 40, End: 41, NewText: "*"}},
		}},
	}}
	df, ok = resolveDiagFixes(cd, current, Range{Start: Position{Line: 1, Character: 9}, End: Position{Line: 1, Character: 9}})
	require.True(t, ok)
	assert.Equal(t, 40, df.fixes[0].Edits[0].Start)

	// Out-of-bounds data at the current version is rejected, not applied.
	current = analysis.LintState{Version: 7, Text: "x", LineIndex: syntax.NewLineIndex("x")}
	_, ok = resolveDiagFixes(cd, current, Range{})
	assert.False(t, ok)
}

func TestByteEditsToTextEditsRejectsOverlap(t *testing.T) {
	t.Parallel()

	li := syntax.NewLineIndex("abcdef")
	_, ok := byteEditsToTextEdits(li, 6, []ByteEdit{{Start: 1, End: 3}, {Start: 2, End: 4}})
	assert.False(t, ok)

	edits, ok := byteEditsToTextEdits(li, 6, []ByteEdit{{Start: 4, End: 5, NewText: "x"}, {Start: 0, End: 1, NewText: "y"}})
	require.True(t, ok)
	assert.Equal(t, 0, edits[0].Range.Start.Character, "edits are sorted")
}

func TestParseClientDiagnosticNumericCode(t *testing.T) {
	t.Parallel()

	cd, ok := parseClientDiagnostic(json.RawMessage(`{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":1}},"code":42,"message":"x"}`))
	require.True(t, ok)
	assert.Equal(t, "42", cd.Code)
}

func TestSetOpKeywordCase(t *testing.T) {
	t.Parallel()

	withStyle := func(style formatter.PrintCase) *formatter.PrintOptions {
		opts := formatter.DefaultPrintOptions()
		opts.KeywordStyle = style

		return opts
	}

	tests := []struct {
		name, written, want string
		opts                *formatter.PrintOptions
	}{
		{name: "upper style", written: "union", want: "ALL", opts: withStyle(formatter.UpperCase)},
		{name: "lower style", written: "UNION", want: "all", opts: withStyle(formatter.LowerCase)},
		{name: "as is mirrors lowercase operator", written: "union", want: "all", opts: withStyle(formatter.AsIs)},
		{name: "as is mirrors mixed case as upper", written: "Union", want: "ALL", opts: withStyle(formatter.AsIs)},
		{name: "nil options mirror operator", written: "union", want: "all"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, setOpKeywordCase("ALL", tt.written, tt.opts))
		})
	}
}

func TestBareSetOpRepairsIgnoresUnrelatedDiagnostics(t *testing.T) {
	t.Parallel()

	const src = "SELECT 1 AS a\nUNION\nSELECT 2 AS a\n"
	li := syntax.NewLineIndex(src)
	d := analysis.Diagnostic{
		Code:    analysis.DiagCodeSyntax,
		Message: "Syntax error: Expected keyword ALL or keyword DISTINCT but got keyword SELECT [at 3:1]",
		Range:   li.RangeAt(20, 26),
	}
	require.Len(t, bareSetOpRepairs(src, li, d, nil), 2)

	semantic := d
	semantic.Code = analysis.DiagCodeSemantic
	assert.Empty(t, bareSetOpRepairs(src, li, semantic, nil), "only syntax diagnostics qualify")

	other := d
	other.Message = "Syntax error: Unexpected end of script"
	assert.Empty(t, bareSetOpRepairs(src, li, other, nil), "other syntax errors get no repair")

	// The message matches but no set operator precedes the error.
	noOp := d
	noOp.Range = li.RangeAt(0, 6)
	assert.Empty(t, bareSetOpRepairs(src, li, noOp, nil))
}

func TestBareSetOpTokenSkipsJinja(t *testing.T) {
	t.Parallel()

	// "union" inside a Jinja expression is not a SQL operator.
	const src = "SELECT 1 {{ union }} SELECT 2"
	_, ok := bareSetOpToken(src, len("SELECT 1 {{ union }} "))
	assert.False(t, ok)

	const plain = "SELECT 1 UNION SELECT 2"
	tok, ok := bareSetOpToken(plain, len("SELECT 1 UNION "))
	require.True(t, ok)
	assert.Equal(t, "UNION", tok.Text(plain))
}
