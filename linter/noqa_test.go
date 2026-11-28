package linter_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
)

func parseTestSuppressions(src string) *linter.SuppressionIndex {
	tokens, mask := syntax.ScanWithFlags(src)
	li := syntax.NewLineIndex(src)
	stmts := syntax.SplitStatements(src, tokens)

	return linter.ParseSuppressions(src, tokens, mask, li, stmts)
}

func applyTestEdit(src string, ed linter.Edit) string {
	return src[:ed.Start] + ed.NewText + src[ed.End:]
}

func TestNoqaFastPathAndStringLiteralIsolation(t *testing.T) {
	t.Parallel()

	src := "SELECT '-- noqa' AS txt FROM t WHERE a = '-- bqlint: skip'\n-- normal comment\n"
	idx := parseTestSuppressions(src)

	assert.False(t, idx.FileSkipped())
	assert.False(t, idx.MatchAndMark("BQP001", 0))
	assert.False(t, idx.MatchAndMark("BQP002", 1))
	assert.Empty(t, idx.UnknownEntries())
	assert.Empty(t, idx.UnusedDirectives())
}

func TestNoqaAllCommentStylesAndAliases(t *testing.T) {
	t.Parallel()

	sql := strings.Join([]string{
		"SELECT a FROM t -- noqa",
		"SELECT b FROM t # noqa: BQP001",
		"SELECT c FROM t // noqa: require-partition-filter",
		"SELECT d FROM t /* noqa: missing_partition_filter */",
		"SELECT e FROM t {# noqa: BQP003 #}",
		"SELECT f FROM t {#- noqa: BQP -#}",
		"SELECT g FROM t {#+ noqa: ALL +#}",
	}, "\n") + "\n"

	idx := parseTestSuppressions(sql)
	assert.True(t, idx.MatchAndMark("CV05", 0))
	assert.False(t, idx.MatchAndMark("BQP002", 1))
	assert.True(t, idx.MatchAndMark("BQP001", 1))
	assert.True(t, idx.MatchAndMark("BQP001", 2))
	assert.True(t, idx.MatchAndMark("BQP002", 3))
	assert.True(t, idx.MatchAndMark("BQP003", 4))
	assert.True(t, idx.MatchAndMark("BQP002", 5))
	assert.True(t, idx.MatchAndMark("CV04", 6))
	assert.Empty(t, idx.UnknownEntries())
	assert.Empty(t, idx.UnusedDirectives())
}

func TestNoqaMalformedExplanationsAndUnknownCodes(t *testing.T) {
	t.Parallel()

	sql := strings.Join([]string{
		"SELECT 1; -- noqa:",
		"SELECT 2; -- noqa: BQP001,",
		"SELECT 3; -- noqa: , FAKE123",
		"SELECT 4; -- noqa: BQP002 -- legacy table",
		"SELECT 5; -- noqa: BQP003 (clustered key)",
		"SELECT 6; -- noqa: BQP001 legacy explanation",
	}, "\n") + "\n"

	idx := parseTestSuppressions(sql)
	assert.False(t, idx.MatchAndMark("BQP001", 0))
	assert.True(t, idx.MatchAndMark("BQP001", 1))
	assert.False(t, idx.MatchAndMark("BQP001", 2))
	assert.True(t, idx.MatchAndMark("BQP002", 3))
	assert.True(t, idx.MatchAndMark("BQP003", 4))
	assert.True(t, idx.MatchAndMark("BQP001", 5))

	unknown := idx.UnknownEntries()
	require.Len(t, unknown, 1)
	assert.Equal(t, "FAKE123", unknown[0].Raw)
	assert.Equal(t, "FAKE123", sql[unknown[0].Span.Start:unknown[0].Span.End])
}

func TestNoqaDisableEnableRanges(t *testing.T) {
	t.Parallel()

	sql := strings.Join([]string{
		"-- noqa: disable=BQP001, BQP002",
		"SELECT 1 FROM t1;",
		"-- noqa: enable=BQP001",
		"SELECT 2 FROM t2;",
		"-- bqlint: disable=ALL",
		"SELECT 3 FROM t3;",
		"-- bqlint: enable=BQP003",
		"SELECT 4 FROM t4;",
		"-- bqlint: enable=ALL",
		"SELECT 5 FROM t5;",
	}, "\n") + "\n"

	idx := parseTestSuppressions(sql)
	// Line 1: both BQP001 and BQP002 suppressed.
	assert.True(t, idx.MatchAndMark("BQP001", 1))
	assert.True(t, idx.MatchAndMark("BQP002", 1))
	// Line 3: BQP001 re-enabled, BQP002 still disabled.
	assert.False(t, idx.MatchAndMark("BQP001", 3))
	assert.True(t, idx.MatchAndMark("BQP002", 3))
	// Line 5: ALL disabled.
	assert.True(t, idx.MatchAndMark("BQP003", 5))
	assert.True(t, idx.MatchAndMark("CV05", 5))
	// Line 7: BQP003 re-enabled while CV05 stays disabled by disable=ALL.
	assert.False(t, idx.MatchAndMark("BQP003", 7))
	assert.True(t, idx.MatchAndMark("CV05", 7))
	// Line 9: ALL re-enabled (including BQP002).
	assert.False(t, idx.MatchAndMark("CV05", 9))
	assert.False(t, idx.MatchAndMark("BQP002", 9))

	// Unclosed disable extends to EOF.
	idxUnclosed := parseTestSuppressions("-- noqa: disable=BQP002\nSELECT 1 FROM t1;\nSELECT 2 FROM t2;\n")
	assert.True(t, idxUnclosed.MatchAndMark("BQP002", 2))
}

func TestNoqaSkipFileIgnoreAndBqfmtIsolation(t *testing.T) {
	t.Parallel()

	t.Run("bqlint skip suppresses lint rules", func(t *testing.T) {
		t.Parallel()
		idx := parseTestSuppressions("-- bqlint: skip\nSELECT 1 FROM t\n")
		assert.True(t, idx.FileSkipped())
		assert.True(t, idx.MatchAndMark("BQP001", 1))
		assert.False(t, idx.MatchAndMark("syntax", 1))
		assert.False(t, idx.MatchAndMark("semantic", 1))
	})

	t.Run("bqfmt skip does not suppress bqlint", func(t *testing.T) {
		t.Parallel()
		idx := parseTestSuppressions("-- bqfmt: skip\nSELECT 1 FROM t\n")
		assert.False(t, idx.FileSkipped())
		assert.False(t, idx.MatchAndMark("BQP001", 1))
		assert.False(t, idx.MatchAndMark("CV05", 1))
	})

	t.Run("bqlint ignore selective", func(t *testing.T) {
		t.Parallel()
		idx := parseTestSuppressions("-- bqlint: ignore=BQP001, clustering_filter\nSELECT 1 FROM t\n")
		assert.False(t, idx.FileSkipped())
		assert.True(t, idx.MatchAndMark("BQP001", 1))
		assert.True(t, idx.MatchAndMark("BQP003", 1))
		assert.False(t, idx.MatchAndMark("BQP002", 1))
		assert.False(t, idx.MatchAndMark("syntax", 1))
	})
}

func TestNoqaIgnoreNextLineStatementAndMidStatement(t *testing.T) {
	t.Parallel()

	t.Run("statement-anchored before multiline query and stacked comments", func(t *testing.T) {
		t.Parallel()
		sql := strings.Join([]string{
			"-- bqlint: ignore-next-line BQP001",
			"-- stacked explanation comment",
			"",
			"SELECT a",
			"FROM orders",
			"WHERE status = 'OPEN';",
			"SELECT b FROM orders;",
		}, "\n") + "\n"

		idx := parseTestSuppressions(sql)
		// Lines 3..5 belong to the first StatementSpan.
		assert.True(t, idx.MatchAndMark("BQP001", 3))
		assert.True(t, idx.MatchAndMark("BQP001", 4))
		assert.True(t, idx.MatchAndMark("BQP001", 5))
		// Second statement is not suppressed.
		assert.False(t, idx.MatchAndMark("BQP001", 6))
	})

	t.Run("mid-statement ignore-next-line is line-anchored", func(t *testing.T) {
		t.Parallel()
		sql := strings.Join([]string{
			"SELECT a",
			"-- bqlint: ignore-next-line BQP002",
			"FROM orders",
			"JOIN accounts ON orders.id = accounts.id",
		}, "\n") + "\n"

		idx := parseTestSuppressions(sql)
		assert.True(t, idx.MatchAndMark("BQP002", 2))
		assert.False(t, idx.MatchAndMark("BQP002", 3))
	})
}

func TestNoqaNonSuppressibleAndCRLFAndNoqaEdit(t *testing.T) {
	t.Parallel()

	sql := "SELECT '🚀' AS e FROM orders\r\nSELECT 1 FROM orders -- noqa: CV04\r\nSELECT '''multi\r\nline'''\r\n"
	idx := parseTestSuppressions(sql)

	// Compiler and meta diagnostics are never suppressed and always have nil NoqaEdit.
	for _, code := range []string{"syntax", "semantic", "BQL001", "BQL002"} {
		assert.False(t, idx.MatchAndMark(code, 0))
		assert.Nil(t, idx.ComputeNoqaEdit(code, 0))
	}

	// Line 0 (CRLF): NoqaEdit inserts before \r\n.
	ed0 := idx.ComputeNoqaEdit("BQP002", 0)
	require.NotNil(t, ed0)
	patched0 := applyTestEdit(sql, *ed0)
	assert.Contains(t, patched0, "SELECT '🚀' AS e FROM orders -- noqa: BQP002\r\n")

	// Line 1: merges into existing -- noqa: CV04 list.
	ed1 := idx.ComputeNoqaEdit("BQP002", 1)
	require.NotNil(t, ed1)
	patched1 := applyTestEdit(sql, *ed1)
	assert.Contains(t, patched1, "SELECT 1 FROM orders -- noqa: CV04, BQP002\r\n")

	// Line 2 ends inside a multi-line string literal -> ComputeNoqaEdit returns nil.
	assert.Nil(t, idx.ComputeNoqaEdit("BQP002", 2))
}

func TestNoqaUnusedHooksAndSafeRemovalEdits(t *testing.T) {
	t.Parallel()

	sql := strings.Join([]string{
		"-- noqa: BQP001",
		"SELECT 1 FROM t -- noqa: BQP001, BQP002",
		"SELECT 2 FROM t -- noqa: BQP003",
	}, "\n") + "\n"

	idx := parseTestSuppressions(sql)
	// Use only BQP002 on line 1; leave line 0 and line 1's BQP001 and line 2 unused.
	assert.True(t, idx.MatchAndMark("BQP002", 1))

	unused := idx.UnusedDirectives()
	require.Len(t, unused, 3)

	// Line 0 standalone comment deleted including newline.
	assert.Equal(t, "-- noqa: BQP001", unused[0].Raw)
	after0 := applyTestEdit(sql, unused[0].RemoveEdit)
	assert.False(t, strings.HasPrefix(after0, "-- noqa"))

	// Line 1 removes only unused BQP001 while preserving BQP002.
	assert.Equal(t, "BQP001", unused[1].Raw)
	after1 := applyTestEdit(sql, unused[1].RemoveEdit)
	assert.Contains(t, after1, "SELECT 1 FROM t -- noqa: BQP002\n")

	// Line 2 removes trailing comment + preceding spaces.
	assert.Equal(t, "-- noqa: BQP003", unused[2].Raw)
	after2 := applyTestEdit(sql, unused[2].RemoveEdit)
	assert.Contains(t, after2, "SELECT 2 FROM t\n")
}

func TestNoqaInlineDirectiveRemoveEditPreventsTokenGluing(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "leading space and zero trailing space",
			sql:  "SELECT /* noqa: BQP004 */a FROM t\n",
			want: "SELECT a FROM t\n",
		},
		{
			name: "zero leading and zero trailing space",
			sql:  "SELECT/* noqa: BQP004 */a FROM t\n",
			want: "SELECT a FROM t\n",
		},
		{
			name: "numeric literals separated by inline noqa",
			sql:  "SELECT 1/* noqa: BQP004 */2\n",
			want: "SELECT 1 2\n",
		},
		{
			name: "unary minus operators do not glue into line comment",
			sql:  "SELECT -/* noqa: BQP004 */-1\n",
			want: "SELECT - -1\n",
		},
		{
			name: "backticked identifiers do not abut",
			sql:  "SELECT `a`/* noqa: BQP004 */`b` FROM t\n",
			want: "SELECT `a` `b` FROM t\n",
		},
		{
			name: "trailing space already present keeps single space",
			sql:  "SELECT /* noqa: BQP004 */ a FROM t\n",
			want: "SELECT a FROM t\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			idx := parseTestSuppressions(tc.sql)
			unused := idx.UnusedDirectives()
			require.Len(t, unused, 1)
			got := applyTestEdit(tc.sql, unused[0].RemoveEdit)
			assert.Equal(t, tc.want, got)
		})
	}
}

func applyAllSortedEdits(src string, edits []linter.Edit) string {
	// Apply in reverse order after asserting strict disjointness.
	out := src
	for _, ed := range slices.Backward(edits) {
		out = applyTestEdit(out, ed)
	}

	return out
}

func TestNoqaMultilineRemoveEditNoPanic(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "multiline block comment standalone",
			src:  "/* noqa: BQP001\n*/\nSELECT 1\n",
			want: "SELECT 1\n",
		},
		{
			name: "multiline jinja comment standalone",
			src:  "{# noqa: BQP001\n#}\nSELECT 1\n",
			want: "SELECT 1\n",
		},
		{
			name: "multiline block comment leading newline",
			src:  "/*\n  noqa: BQP001\n*/\nSELECT 1\n",
			want: "SELECT 1\n",
		},
		{
			name: "multiline block comment trailing after SQL",
			src:  "SELECT 1 /* noqa: BQP001\n*/\nSELECT 2\n",
			want: "SELECT 1\nSELECT 2\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			idx := parseTestSuppressions(tc.src)
			unused := idx.UnusedDirectives()
			require.Len(t, unused, 1)

			got := applyTestEdit(tc.src, unused[0].RemoveEdit)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestNoqaUnusedMultiEntryDisjointRemoveEdits(t *testing.T) {
	t.Parallel()

	src := "SELECT 1 -- noqa: BQP001, BQP002, BQP003\n"
	cases := []struct {
		name     string
		usedCode string
		want     string
	}{
		{
			name:     "first and second unused (last used)",
			usedCode: "BQP003",
			want:     "SELECT 1 -- noqa: BQP003\n",
		},
		{
			name:     "middle and last unused (first used)",
			usedCode: "BQP001",
			want:     "SELECT 1 -- noqa: BQP001\n",
		},
		{
			name:     "first and last unused (middle used)",
			usedCode: "BQP002",
			want:     "SELECT 1 -- noqa: BQP002\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			idx := parseTestSuppressions(src)
			assert.True(t, idx.MatchAndMark(tc.usedCode, 0))

			unused := idx.UnusedDirectives()
			require.Len(t, unused, 2)

			edits := []linter.Edit{unused[0].RemoveEdit, unused[1].RemoveEdit}
			assert.LessOrEqual(t, edits[0].End, edits[1].Start, "RemoveEdits must be strictly disjoint")

			got := applyAllSortedEdits(src, edits)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestNoqaEditTrailingLineCommentsAndMultilineSafety(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		src         string
		wantContain string
	}{
		{
			name:        "dash-dash comment",
			src:         "SELECT 1 -- existing comment\n",
			wantContain: "SELECT 1 /* noqa: BQP001 */ -- existing comment\n",
		},
		{
			name:        "hash comment",
			src:         "SELECT 1 # hash comment\n",
			wantContain: "SELECT 1 /* noqa: BQP001 */ # hash comment\n",
		},
		{
			name:        "double-slash comment",
			src:         "SELECT 1 // slash comment\n",
			wantContain: "SELECT 1 /* noqa: BQP001 */ // slash comment\n",
		},
		{
			name:        "no space before dash-dash",
			src:         "SELECT 1-- tight comment\n",
			wantContain: "SELECT 1 /* noqa: BQP001 */ -- tight comment\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			idx := parseTestSuppressions(tc.src)
			ed := idx.ComputeNoqaEdit("BQP001", 0)
			require.NotNil(t, ed)

			patched := applyTestEdit(tc.src, *ed)
			assert.Equal(t, tc.wantContain, patched)

			reparsed := parseTestSuppressions(patched)
			assert.True(t, reparsed.MatchAndMark("BQP001", 0), "patched NoqaEdit must suppress on re-parse")
		})
	}

	t.Run("nil on unclosed block comment and multiline jinja comment and raw body", func(t *testing.T) {
		t.Parallel()

		assert.Nil(t, parseTestSuppressions("SELECT 1 /* unclosed\n").ComputeNoqaEdit("BQP001", 0))
		assert.Nil(t, parseTestSuppressions("SELECT 1 /* unclosed").ComputeNoqaEdit("BQP001", 0))
		assert.Nil(t, parseTestSuppressions("{# multi\nline #}\nSELECT 1\n").ComputeNoqaEdit("BQP001", 0))
		assert.Nil(t, parseTestSuppressions("{% raw %}\nSELECT 1\n{% endraw %}\n").ComputeNoqaEdit("BQP001", 1))
	})

	t.Run("multiline block comment with leading newline suppresses", func(t *testing.T) {
		t.Parallel()

		sql := "/*\n  noqa: disable=BQP001\n*/\nSELECT 1\n"
		idx := parseTestSuppressions(sql)
		assert.True(t, idx.MatchAndMark("BQP001", 3))
	})
}

func TestNoqaIgnoreNextLineWithExplanationBlanket(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "ignore-next-line with dash-dash explanation",
			src:  "-- bqlint: ignore-next-line -- legacy query\nSELECT 1 FROM t\n",
		},
		{
			name: "ignore-next-line with parenthesized explanation",
			src:  "-- bqlint: ignore-next-line (legacy)\nSELECT 1 FROM t\n",
		},
		{
			name: "disable-next-line with dash-dash explanation",
			src:  "-- bqlint: disable-next-line -- reason\nSELECT 1 FROM t\n",
		},
		{
			name: "noqa next-line with parenthesized explanation",
			src:  "-- noqa: next-line (reason)\nSELECT 1 FROM t\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			idx := parseTestSuppressions(tc.src)
			assert.True(t, idx.MatchAndMark("BQP001", 1))
			assert.Empty(t, idx.UnusedDirectives())
		})
	}
}

func TestNoqaEditUnsafeJinjaRawAndBacktickLineEnds(t *testing.T) {
	t.Parallel()

	unsafeCases := []struct {
		name string
		src  string
		line int
	}{
		{
			name: "open multiline jinja expr",
			src:  "SELECT {{ expr\n + 1 }} FROM t\n",
			line: 0,
		},
		{
			name: "open multiline jinja expr with trailing whitespace",
			src:  "SELECT {{ expr   \n + 1 }} FROM t\n",
			line: 0,
		},
		{
			name: "open multiline jinja tag",
			src:  "{% if cond\n and other %}\nSELECT 1\n{% endif %}\n",
			line: 0,
		},
		{
			name: "open multiline jinja tag with trailing whitespace",
			src:  "{% if cond   \n and other %}\nSELECT 1\n{% endif %}\n",
			line: 0,
		},
		{
			name: "raw tag opener line 0",
			src:  "{% raw %}\nSELECT 1\n{% endraw %}\n",
			line: 0,
		},
		{
			name: "raw tag body line 1",
			src:  "{% raw %}\nSELECT 1\n{% endraw %}\n",
			line: 1,
		},
		{
			name: "raw tag opener with empty body",
			src:  "{% raw %}\n{% endraw %}\n",
			line: 0,
		},
		{
			name: "raw tag opener CRLF with empty body",
			src:  "{% raw %}\r\n{% endraw %}\r\n",
			line: 0,
		},
		{
			name: "raw tag opener at EOF",
			src:  "{% raw %}",
			line: 0,
		},
		{
			name: "whitespace-trimming raw tag opener",
			src:  "{%- raw -%}\nSELECT 1\n{%- endraw -%}\n",
			line: 0,
		},
		{
			name: "multiline jinja string",
			src:  "SELECT {{ 'abc\ndef' }} FROM t\n",
			line: 0,
		},
		{
			name: "unclosed jinja string",
			src:  "SELECT {{ 'unclosed",
			line: 0,
		},
		{
			name: "unclosed backtick ident at EOF",
			src:  "SELECT `unclosed",
			line: 0,
		},
		{
			name: "unclosed backtick ident before newline",
			src:  "SELECT `unclosed\nFROM t\n",
			line: 0,
		},
		{
			name: "unclosed bytes literal",
			src:  "SELECT b'unclosed",
			line: 0,
		},
		{
			name: "multiline bytes literal",
			src:  "SELECT b'''abc\ndef'''\n",
			line: 0,
		},
		{
			name: "empty line inside multiline string",
			src:  "SELECT '''abc\n\ndef'''\n",
			line: 1,
		},
		{
			name: "empty line inside raw block",
			src:  "{% raw %}\n\n{% endraw %}\n",
			line: 1,
		},
		{
			name: "empty line inside open jinja expr",
			src:  "SELECT {{\n\n 1 }}\n",
			line: 1,
		},
		{
			name: "empty trailing line after open jinja expr at EOF",
			src:  "SELECT {{\n",
			line: 1,
		},
	}

	for _, tc := range unsafeCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			idx := parseTestSuppressions(tc.src)
			assert.Nil(t, idx.ComputeNoqaEdit("BQP001", tc.line))
		})
	}

	safeCases := []struct {
		name string
		src  string
		line int
	}{
		{
			name: "closed jinja expr on line",
			src:  "SELECT {{ expr }} FROM t\n",
			line: 0,
		},
		{
			name: "closed jinja expr at line end",
			src:  "SELECT {{ expr }}\n",
			line: 0,
		},
		{
			name: "closed jinja tag on line",
			src:  "{% if cond %}\nSELECT 1\n{% endif %}\n",
			line: 0,
		},
		{
			name: "empty raw tag closed on same line",
			src:  "{% raw %}{% endraw %}\n",
			line: 0,
		},
		{
			name: "endraw line after raw body",
			src:  "{% raw %}\nSELECT 1\n{% endraw %}\n",
			line: 2,
		},
		{
			name: "closing line of multiline jinja expr",
			src:  "SELECT {{ expr\n + 1 }}\n",
			line: 1,
		},
	}

	for _, tc := range safeCases {
		t.Run("safe_"+tc.name, func(t *testing.T) {
			t.Parallel()

			idx := parseTestSuppressions(tc.src)
			ed := idx.ComputeNoqaEdit("BQP001", tc.line)
			require.NotNil(t, ed)

			patched := applyTestEdit(tc.src, *ed)
			reparsed := parseTestSuppressions(patched)
			assert.True(t, reparsed.MatchAndMark("BQP001", tc.line), "patched edit must suppress on re-parse: %q", patched)
		})
	}
}
