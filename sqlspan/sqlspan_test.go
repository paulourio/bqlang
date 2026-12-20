package sqlspan_test

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/sqlspan"
)

type scanCase struct {
	name   string
	src    string
	tokens []sqlspan.Span
	stmts  []sqlspan.Span
}

func tok(kind sqlspan.Kind, start, end int) sqlspan.Span {
	return sqlspan.Span{Kind: kind, Start: start, End: end}
}

func open(kind sqlspan.Kind, start, end int) sqlspan.Span {
	return sqlspan.Span{Kind: kind, Start: start, End: end, Unclosed: true}
}

func stmt(start, end int) sqlspan.Span {
	return sqlspan.Span{Kind: sqlspan.Statement, Start: start, End: end}
}

// scanCases are shared with the parity test and seed the fuzzer.
var scanCases = []scanCase{
	{
		name:   "slash_comment_between",
		src:    "SELECT 1;\n// note\nSELECT 2;\n",
		tokens: []sqlspan.Span{tok(sqlspan.Comment, 10, 17)},
		stmts:  []sqlspan.Span{stmt(0, 8), stmt(18, 26)},
	},
	{
		name:   "jinja_comment_between",
		src:    "SELECT 1;\n{# note #}\nSELECT 2;\n",
		tokens: []sqlspan.Span{tok(sqlspan.Comment, 10, 20)},
		stmts:  []sqlspan.Span{stmt(0, 8), stmt(21, 29)},
	},
	{
		name:  "jinja_set_before",
		src:   "{% set x = 1 %}\nSELECT 1;\nSELECT 2;\n",
		stmts: []sqlspan.Span{stmt(16, 24), stmt(26, 34)},
	},
	{
		name:   "trailing_jinja_comment",
		src:    "SELECT 2; {# note #}",
		tokens: []sqlspan.Span{tok(sqlspan.Comment, 10, 20)},
		stmts:  []sqlspan.Span{stmt(0, 8)},
	},
	{
		name:   "unclosed_quote_ends_at_line_break",
		src:    "SELECT 'unclosed\nSELECT '''keep  \nhere''' AS s;\n",
		tokens: []sqlspan.Span{open(sqlspan.Literal, 7, 16), tok(sqlspan.Literal, 24, 41)},
		stmts:  []sqlspan.Span{stmt(0, 46)},
	},
	{
		name:   "unclosed_block_comment",
		src:    "SELECT 1 /* open  \nno close",
		tokens: []sqlspan.Span{open(sqlspan.Comment, 9, 27)},
		stmts:  []sqlspan.Span{stmt(0, 8)},
	},
	{
		name:   "only_comments",
		src:    "-- only\n/* comments */ ;\n",
		tokens: []sqlspan.Span{tok(sqlspan.Comment, 0, 7), tok(sqlspan.Comment, 8, 22)},
	},
	{
		name: "literal_prefixes_and_quoted_ident",
		src:  "SELECT r'a', b'b', rb'c', BR'd', R\"e\", \"\"\"f\"\"\" FROM `p.d.t`",
		tokens: []sqlspan.Span{
			tok(sqlspan.Literal, 7, 11), tok(sqlspan.Literal, 13, 17), tok(sqlspan.Literal, 19, 24),
			tok(sqlspan.Literal, 26, 31), tok(sqlspan.Literal, 33, 37), tok(sqlspan.Literal, 39, 46),
			tok(sqlspan.QuotedIdent, 52, 59),
		},
		stmts: []sqlspan.Span{stmt(0, 59)},
	},
	{
		name:   "jinja_strings",
		src:    "SELECT {{ 'a\nb' }}, {% if x == \"y\" %}1{% endif %}",
		tokens: []sqlspan.Span{tok(sqlspan.Literal, 10, 15), tok(sqlspan.Literal, 31, 34)},
		stmts:  []sqlspan.Span{stmt(0, 49)},
	},
	{
		name:   "crlf_and_cr_after_comments",
		src:    "SELECT 1 -- c\r\nFROM t # d\rWHERE 1",
		tokens: []sqlspan.Span{tok(sqlspan.Comment, 9, 13), tok(sqlspan.Comment, 22, 25)},
		stmts:  []sqlspan.Span{stmt(0, 33)},
	},
	{
		name:  "bom",
		src:   "\xef\xbb\xbfSELECT 1",
		stmts: []sqlspan.Span{stmt(3, 11)},
	},
	{
		name:  "begin_end_block",
		src:   "BEGIN\n  SELECT 1;\n  SELECT 2;\nEND;\nSELECT 3",
		stmts: []sqlspan.Span{stmt(0, 33), stmt(35, 43)},
	},
	{
		name:   "unclosed_raw_body",
		src:    "SELECT 1 {% raw %}a  \nb",
		tokens: []sqlspan.Span{open(sqlspan.JinjaRaw, 18, 23)},
		stmts:  []sqlspan.Span{stmt(0, 8)},
	},
	{
		name:   "unclosed_quoted_ident",
		src:    "SELECT `unclosed\nFROM t",
		tokens: []sqlspan.Span{open(sqlspan.QuotedIdent, 7, 16)},
		stmts:  []sqlspan.Span{stmt(0, 23)},
	},
	{
		name:   "unclosed_triple_quote_runs_to_end",
		src:    "SELECT \"\"\"open\n",
		tokens: []sqlspan.Span{open(sqlspan.Literal, 7, 15)},
		stmts:  []sqlspan.Span{stmt(0, 15)},
	},
	{
		name:  "empty_statement",
		src:   "SELECT 1;;\nSELECT 2",
		stmts: []sqlspan.Span{stmt(0, 8), stmt(11, 19)},
	},
	{
		name:   "comment_markers_in_literal_and_quotes_in_comment",
		src:    "SELECT '-- x', \"/* y\" -- it's\nFROM t",
		tokens: []sqlspan.Span{tok(sqlspan.Literal, 7, 13), tok(sqlspan.Literal, 15, 21), tok(sqlspan.Comment, 22, 29)},
		stmts:  []sqlspan.Span{stmt(0, 36)},
	},
	{
		name:   "directive_comment",
		src:    "SELECT 1;\n-- bqlang: cost.warn_above = \"1 GB\"\nSELECT 2;",
		tokens: []sqlspan.Span{tok(sqlspan.Comment, 10, 45)},
		stmts:  []sqlspan.Span{stmt(0, 8), stmt(46, 54)},
	},
	{
		name: "empty",
		src:  "",
	},
}

func TestScan(t *testing.T) {
	for _, tc := range scanCases {
		t.Run(tc.name, func(t *testing.T) {
			lay, err := sqlspan.Scan(tc.src)
			if err != nil {
				t.Fatalf("Scan: %v", err)
			}

			if !slices.Equal(lay.Tokens, tc.tokens) {
				t.Errorf("Tokens = %s\nwant     %s", describe(tc.src, lay.Tokens), describe(tc.src, tc.tokens))
			}

			if !slices.Equal(lay.Statements, tc.stmts) {
				t.Errorf("Statements = %s\nwant         %s", describe(tc.src, lay.Statements), describe(tc.src, tc.stmts))
			}
		})
	}
}

func describe(src string, spans []sqlspan.Span) string {
	var b strings.Builder
	for _, s := range spans {
		b.WriteString(s.Kind.String())
		b.WriteString("[" + strconv.Itoa(s.Start) + "," + strconv.Itoa(s.End) + ")")
		if s.Unclosed {
			b.WriteString("!")
		}
		if s.Start >= 0 && s.Start <= s.End && s.End <= len(src) {
			b.WriteString(strconv.Quote(src[s.Start:s.End]))
		}
		b.WriteString(" ")
	}

	return b.String()
}

func TestKindString(t *testing.T) {
	want := map[sqlspan.Kind]string{
		sqlspan.Comment:     "comment",
		sqlspan.Literal:     "literal",
		sqlspan.QuotedIdent: "quoted_ident",
		sqlspan.JinjaRaw:    "jinja_raw",
		sqlspan.Statement:   "statement",
		0:                   "unknown",
		sqlspan.Kind(99):    "unknown",
	}
	for k, s := range want {
		if got := k.String(); got != s {
			t.Errorf("Kind(%d).String() = %q, want %q", k, got, s)
		}
	}
}

func TestScanSizeLimit(t *testing.T) {
	if sqlspan.MaxBytes != analysis.MaxDocumentBytes {
		t.Fatalf("MaxBytes = %d, analysis.MaxDocumentBytes = %d", sqlspan.MaxBytes, analysis.MaxDocumentBytes)
	}

	atLimit := "--" + strings.Repeat("x", sqlspan.MaxBytes-2)
	lay, err := sqlspan.Scan(atLimit)
	if err != nil {
		t.Fatalf("Scan at the limit: %v", err)
	}
	if want := []sqlspan.Span{tok(sqlspan.Comment, 0, sqlspan.MaxBytes)}; !slices.Equal(lay.Tokens, want) || len(lay.Statements) != 0 {
		t.Fatalf("Scan at the limit = %d tokens %v, %d statements; want one comment over the whole text", len(lay.Tokens), lay.Tokens, len(lay.Statements))
	}

	checkTooLarge(t, atLimit+"x", sqlspan.MaxBytes)
}

// TestScanDenseDump checks that a generated dump of MaxBytes, with about
// 0.6 tokens per byte, scans whole.
func TestScanDenseDump(t *testing.T) {
	const row = "(12345,1,0,NULL),"
	src := "INSERT INTO t VALUES " + strings.Repeat(row, (sqlspan.MaxBytes-64)/len(row)) + "(0,0,0,NULL);"
	lay, err := sqlspan.Scan(src)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if want := []sqlspan.Span{stmt(0, len(src)-1)}; !slices.Equal(lay.Statements, want) {
		t.Fatalf("Statements = %v, want %v", lay.Statements, want)
	}
}

// TestScanManyStatements checks that a script of short statements, one per
// two bytes, scans whole.
func TestScanManyStatements(t *testing.T) {
	src := strings.Repeat("1;", sqlspan.MaxBytes/2)
	lay, err := sqlspan.Scan(src)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(lay.Statements) != sqlspan.MaxBytes/2 {
		t.Fatalf("found %d statements, want %d", len(lay.Statements), sqlspan.MaxBytes/2)
	}
}

// TestScanSemicolonsReserveNoDeadCapacity checks that semicolons that end
// no statement reserve no statement slots.
func TestScanSemicolonsReserveNoDeadCapacity(t *testing.T) {
	for name, src := range map[string]string{
		"semicolons":       strings.Repeat(";", sqlspan.MaxBytes),
		"one statement":    "1" + strings.Repeat(";", sqlspan.MaxBytes-1),
		"nested":           "(" + strings.Repeat(";", sqlspan.MaxBytes-2) + ")",
		"comments between": strings.Repeat("1;--\n;", sqlspan.MaxBytes/6),
	} {
		lay, err := sqlspan.Scan(src)
		if err != nil {
			t.Fatalf("%s: Scan: %v", name, err)
		}
		if c := cap(lay.Statements); c > len(lay.Statements)+1 {
			t.Errorf("%s: %d statements hold capacity %d", name, len(lay.Statements), c)
		}
	}
}

func checkTooLarge(t *testing.T, src string, limit int) {
	t.Helper()

	lay, err := sqlspan.Scan(src)
	if !errors.Is(err, sqlspan.ErrTooLarge) {
		t.Fatalf("Scan over the limit %d returned %v, want ErrTooLarge", limit, err)
	}
	if !strings.Contains(err.Error(), strconv.Itoa(limit)) {
		t.Errorf("error %q does not name the limit %d", err, limit)
	}
	if lay.Tokens != nil || lay.Statements != nil {
		t.Errorf("Scan over the limit returned spans: %+v", lay)
	}
}
