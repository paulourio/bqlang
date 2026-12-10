package formatter_test

import (
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/formatter"
)

func mustParseGoogleSQL(t *testing.T, label, sql string) {
	t.Helper()
	if err := bqlang.Init(); err != nil {
		t.Fatalf("bqlang.Init: %v", err)
	}
	if _, err := googlesql.ParseScript(sql, bqlang.DefaultParserOptions(), bqlang.DefaultErrorMessageOptions()); err != nil {
		t.Errorf("%s failed GoogleSQL ParseScript:\nSQL:\n%s\nErr: %v", label, sql, err)
	}
}

func TestRepro_B1_JinjaCompositeIdentifiers(t *testing.T) {
	// 1. Silent semantic corruption: inserts `AS`, turning a single templated table
	// or column identifier into an identifier plus an alias!
	corrupted := []struct {
		in      string
		badFrag string
	}{
		{"SELECT * FROM events_{{ ds_nodash }}", "events_ AS {{ ds_nodash }}"},
		{"SELECT col_{{ i }} FROM tbl", "col_ AS {{ i }}"},
		{"SELECT {{ prefix }}_col FROM tbl", "{{ prefix }} AS _col"},
		{"SELECT {{ a }}{{ b }} FROM tbl", "{{ a }} AS {{ b }}"},
	}
	for _, tc := range corrupted {
		out, err := formatter.Format(tc.in, nil)
		if err != nil {
			t.Errorf("Format(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if strings.Contains(out, tc.badFrag) {
			t.Errorf("Format(%q) silently corrupted composite identifier into alias:\ngot:\n%s", tc.in, out)
		}
	}

	// 2. Hard ParseScript errors on valid SQL+Jinja with composite identifiers:
	failing := []string{
		"SELECT * FROM events_{{ ds_nodash }} AS e",
		"SELECT col_{{ i }} + 1 FROM tbl",
	}
	for _, in := range failing {
		if out, err := formatter.Format(in, nil); err != nil {
			t.Errorf("Format(%q) failed on valid SQL+Jinja: %v (out=%q)", in, err, out)
		}
	}
}

func TestRepro_B2_JinjaControlBlocksAndStandaloneTags(t *testing.T) {
	// 1. Silent corruption: injects `AS` around Jinja control blocks whose leading/trailing
	// comma is hidden by a comment, nested {% if %}, or leading {% do %}.
	silentAS := []string{
		"SELECT\n{% for c in cols %}\n  {{ c }}, -- keep\n{% endfor %}\n  id\nFROM tbl",
		"SELECT a {% if c1 %}{% if c2 %}, b{% endif %}{% endif %} FROM tbl",
		"SELECT a {% if c %}{% do log('hi') %}, b{% endif %} FROM tbl",
	}
	for _, in := range silentAS {
		out, err := formatter.Format(in, nil)
		if err != nil {
			t.Errorf("Format(%q) error: %v", in, err)
			continue
		}
		if strings.Contains(out, " AS ") {
			t.Errorf("Format(%q) silently injected invalid AS keyword:\ngot:\n%s", in, out)
		}
	}

	// 2. Hard ParseScript / ExtractAll errors on valid dbt/Jinja constructs:
	validJinja := []string{
		"SELECT 1;\n{% if run_extra %}\nSELECT 2;\n{% endif %}\nSELECT 3;",
		"{% if create_tbl %}\nCREATE TABLE t (x INT64);\n{% endif %}\nSELECT * FROM t;",
		"{% if load %}\nINSERT INTO t VALUES (1);\n{% endif %}",
		"WITH cte1 AS (SELECT 1)\n{% if cond %}\n, cte2 AS (SELECT 2)\n{% endif %}\nSELECT * FROM cte1",
		"WITH\n{% if cond %}\ncte1 AS (SELECT 1),\n{% endif %}\ncte2 AS (SELECT 2)\nSELECT * FROM cte2",
		"SELECT a FROM tbl WHERE 1 = 1 {% if c1 %}{% if c2 %}AND b = 1{% endif %}{% endif %}",
		"SELECT a FROM tbl WHERE 1 = 1 {% if cond %}AND b = 1 -- inline note{% endif %}",
		"  {{ config(materialized='table') }}\nSELECT 1;",
		"{% set x = 1 %} -- trailing comment\nSELECT {{ x }};",
	}
	for _, in := range validJinja {
		if _, err := formatter.Format(in, nil); err != nil {
			t.Errorf("Format(%q) failed: %v", in, err)
		}
	}
}

func TestRepro_B3_DirectivesCorruptedByJinjaAndCR(t *testing.T) {
	// 1. format off block containing a Jinja expression longer than __bqfmt_tmpl_1__
	// gets mutated with 24 extra spaces per pass (non-idempotent unbounded growth).
	in1 := "-- bqlang: format off\nSELECT   {{ very_long_jinja_variable_name_here }},   1   FROM   tbl;\n-- bqlang: format on\n"
	out1, err := formatter.Format(in1, nil)
	if err != nil {
		t.Fatalf("Format(in1) failed: %v", err)
	}
	out1Second, err := formatter.Format(out1, nil)
	if err != nil {
		t.Fatalf("Format(out1) second pass failed: %v", err)
	}
	if out1 != in1 || out1 != out1Second {
		t.Errorf("format off block was mutated and is non-idempotent:\nin  =%q\nout1=%q\nout2=%q", in1, out1, out1Second)
	}

	// 2. {% set %} before format off shifts statement indices: flushes `format on`
	// above SELECT   1;, formats SELECT   1; despite format off, and fails idempotence.
	in2 := "{% set x = 1 %}\n-- bqlang: format off\nSELECT   1;\n-- bqlang: format on\nSELECT   2;\n"
	out2, err := formatter.Format(in2, nil)
	if err != nil {
		t.Fatalf("Format(in2) failed: %v", err)
	}
	out2Second, _ := formatter.Format(out2, nil)
	if !strings.Contains(out2, "SELECT   1;") || out2 != out2Second {
		t.Errorf("{%% set %%} before format off broke verbatim protection & idempotence:\nout1=%q\nout2=%q", out2, out2Second)
	}

	// 3. Standalone {{ config(...) }} before format skip fails to skip SELECT   1;.
	in3 := "{{ config(materialized='table') }}\n\n-- bqlang: format skip\nSELECT   1;\n"
	out3, err := formatter.Format(in3, nil)
	if err != nil {
		t.Fatalf("Format(in3) failed: %v", err)
	}
	if !strings.Contains(out3, "SELECT   1;") {
		t.Errorf("format skip ignored after standalone {{ config(...) }}:\nout=%q", out3)
	}

	// 4. Bare \r with format off duplicates SELECT 2; twice in the output!
	in4 := "-- bqlang: format off\rSELECT   1;\r-- bqlang: format on\rSELECT   2;"
	out4, err := formatter.Format(in4, nil)
	if err != nil {
		t.Fatalf("Format(in4) failed: %v", err)
	}
	if strings.Count(strings.ToUpper(out4), "SELECT") != 2 {
		t.Errorf("bare \\r format off duplicated statement in output:\nout=%q", out4)
	}
}

func TestRepro_B4_IsUnknownDroppedParentheses(t *testing.T) {
	queries := []string{
		"SELECT (a IS UNKNOWN) = (b IS UNKNOWN)",
		"SELECT FALSE = (a IS UNKNOWN)",
		"SELECT x IS DISTINCT FROM (a IS NOT UNKNOWN)",
	}
	for _, q := range queries {
		mustParseGoogleSQL(t, "input", q)
		out, err := formatter.Format(q, nil)
		if err != nil {
			t.Errorf("Format(%q) failed: %v", q, err)
			continue
		}
		mustParseGoogleSQL(t, "formatted output of "+q, out)
	}
}

func TestRepro_B5_LineCommentsCorruptDelimitersAndIdempotence(t *testing.T) {
	// 1. Closing '}' or ')' is concatenated directly onto the `-- c` line comment,
	// commenting out the closing delimiter so formatted output fails GoogleSQL re-parse.
	syntaxCorrupted := []string{
		"SELECT @{a=1 + (2 -- c\n)} 1",
		"SELECT * FROM a @{x=1 + (2 -- c\n)}",
		"SELECT * FROM a JOIN @{x=1 + (2 -- c\n)} b ON TRUE",
		"CALL my_proc(1 + (2 -- c\n));",
		"CREATE PROPERTY GRAPH g NODE TABLES (t KEY (id) DYNAMIC LABEL (1 + (2 -- c\n)))",
		"CREATE PROPERTY GRAPH g NODE TABLES (t KEY (id) DYNAMIC PROPERTIES (1 + (2 -- c\n)))",
	}
	for _, q := range syntaxCorrupted {
		mustParseGoogleSQL(t, "input", q)
		out, err := formatter.Format(q, nil)
		if err != nil {
			t.Errorf("Format(%q) failed: %v", q, err)
			continue
		}
		mustParseGoogleSQL(t, "formatted output of "+q, out)
	}

	// 2. Line comments inside single-line [...], STRUCT(...), IN (...), CAST(...), WITH(...)
	// fail 2nd-pass idempotence when inner parens around the commented operand are stripped.
	nonIdempotent := []string{
		"SELECT [1 + (2 -- c\n)]",
		"SELECT STRUCT<a INT64>(1 + (2 -- c\n))",
		"SELECT 1 IN (1 + (2 -- c\n))",
		"SELECT CAST(1 + (2 -- c\n) AS INT64)",
		"SELECT WITH(x AS 1 + (2 -- c\n), x + 1)",
	}
	for _, q := range nonIdempotent {
		mustParseGoogleSQL(t, "input", q)
		out1, err := formatter.Format(q, nil)
		if err != nil {
			t.Errorf("Format(%q) pass 1 failed: %v", q, err)
			continue
		}
		out2, err := formatter.Format(out1, nil)
		if err != nil {
			t.Errorf("Format(%q) pass 2 failed: %v", q, err)
			continue
		}
		if out1 != out2 {
			t.Errorf("Non-idempotent formatting for %q:\npass1=%q\npass2=%q", q, out1, out2)
		}
	}
}

func TestRepro_B6_CreateProcedureEscapedBacktickLanguage(t *testing.T) {
	queries := []string{
		"CREATE PROCEDURE p() LANGUAGE `js\\`x` AS 'return 1;';",
		"CREATE PROCEDURE p() LANGUAGE `js\\\\x` AS 'return 1;';",
		"CREATE PROCEDURE p() LANGUAGE `js\\nx` AS 'return 1;';",
	}
	for _, q := range queries {
		mustParseGoogleSQL(t, "input", q)
		out, err := formatter.Format(q, nil)
		if err != nil {
			t.Errorf("Format(%q) failed: %v", q, err)
			continue
		}
		mustParseGoogleSQL(t, "formatted output of "+q, out)
	}
}

func TestRepro_B8_CRLFAndBareCRLineEndings(t *testing.T) {
	// 1. CRLF input retains stray \r on comment lines (mixing \r\n and \n in output)
	// and fails to strip trailing spaces before \r.
	crlfSQL := "SELECT 1, -- c1   \r\n  2 -- c2\r\nFROM t\r\n"
	out, err := formatter.Format(crlfSQL, nil)
	if err != nil {
		t.Fatalf("Format(crlfSQL) failed: %v", err)
	}
	if strings.Contains(out, "\r") {
		t.Errorf("CRLF input produced mixed \\r\\n and \\n output with untrimmed trailing spaces:\ngot=%q", out)
	}

	// 2. Bare \r line endings with standalone Jinja {% set %} fail Format.
	bareCRJinja := "SELECT 1;\r{% set x = 1 %}\rSELECT 2;"
	if _, err := formatter.Format(bareCRJinja, nil); err != nil {
		t.Errorf("Format(bareCRJinja) failed: %v", err)
	}
}

func TestRepro_B10_LineLayoutInlineWithExpression(t *testing.T) {
	// 1. Inline WITH(x AS 1, x + 1) inside CASE WHEN leaves a dangling frameWith on
	// the stack, misaligning subsequent WHEN and ELSE branches to column 16 instead of 9.
	caseWith := "SELECT CASE\n  WHEN a THEN WITH(x AS 1, x + 1)\n  WHEN b THEN 2\nEND"
	caseCtrl := "SELECT CASE\n  WHEN a THEN COALESCE(1, 2)\n  WHEN b THEN 2\nEND"
	gotCase, ok1 := formatter.LineLayout(caseWith, 0, strings.Index(caseWith, "  WHEN b"), nil)
	wantCase, ok2 := formatter.LineLayout(caseCtrl, 0, strings.Index(caseCtrl, "  WHEN b"), nil)
	if !ok1 || !ok2 || gotCase.Column != wantCase.Column {
		t.Errorf("CASE WHEN after inline WITH(...): got col=%d (stops=%v), want col=%d (stops=%v)",
			gotCase.Column, gotCase.Stops, wantCase.Column, wantCase.Stops)
	}

	// 2. Inline WITH(x AS 1, x + 1) inside (...) leaves frameWith on top of frameParen,
	// misaligning `+ 1` on the next line to column 4 instead of column 9.
	parenWith := "SELECT (\n  WITH(x AS 1, x + 1)\n  + 1\n)"
	parenCtrl := "SELECT (\n  COALESCE(1, 2)\n  + 1\n)"
	gotParen, ok3 := formatter.LineLayout(parenWith, 0, strings.Index(parenWith, "  + 1"), nil)
	wantParen, ok4 := formatter.LineLayout(parenCtrl, 0, strings.Index(parenCtrl, "  + 1"), nil)
	if !ok3 || !ok4 || gotParen.Column != wantParen.Column {
		t.Errorf("Paren continuation after inline WITH(...): got col=%d (stops=%v), want col=%d (stops=%v)",
			gotParen.Column, gotParen.Stops, wantParen.Column, wantParen.Stops)
	}
}
