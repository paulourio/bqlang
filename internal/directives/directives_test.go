package directives_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/directives"
	"github.com/paulourio/bqlang/internal/syntax"
)

func TestParseScopingRules(t *testing.T) {
	t.Parallel()

	t.Run("header_immediately_before_first_statement_is_file_wide", func(t *testing.T) {
		t.Parallel()

		src := "-- bqlang: format.identifier_style = AS_IS\nSELECT Foo FROM t1;\n\nSELECT Bar FROM t2;\n"
		idx := directives.ParseSource(src)
		require.Len(t, idx.Directives, 1)
		assert.Empty(t, idx.Problems)
		assert.Equal(t, directives.ScopeFileHeader, idx.Directives[0].Scope)
		assert.Equal(t, -1, idx.Directives[0].StmtIndex)

		require.Len(t, idx.FileSettings, 1)
		assert.Equal(t, "format.identifier_style", idx.FileSettings[0].Key)
		assert.Equal(t, "AS_IS", idx.FileSettings[0].Value)
	})

	t.Run("leading_blank_lines_still_file_header", func(t *testing.T) {
		t.Parallel()

		src := "\n\n-- bqlang: format.identifier_style = AS_IS\nSELECT Foo FROM t1;\n"
		idx := directives.ParseSource(src)
		require.Len(t, idx.Directives, 1)
		assert.Empty(t, idx.Problems)
		assert.Equal(t, directives.ScopeFileHeader, idx.Directives[0].Scope)
	})

	t.Run("header_comment_then_blank_line_then_directive_before_stmt0_is_statement_scoped", func(t *testing.T) {
		t.Parallel()

		src := "-- File header comment\n\n-- bqlang: format.identifier_style = AS_IS\nSELECT Foo FROM t1;\n\nSELECT Bar FROM t2;\n"
		idx := directives.ParseSource(src)
		require.Len(t, idx.Directives, 1)
		assert.Empty(t, idx.Problems)
		assert.Equal(t, directives.ScopeStatement, idx.Directives[0].Scope)
		assert.Equal(t, 0, idx.Directives[0].StmtIndex)
		assert.True(t, idx.Stmt0SeparatedFromHeader)
		assert.Positive(t, idx.Stmt0DirectiveBlockStart)
		assert.Empty(t, idx.FileSettings)
		require.Len(t, idx.StmtSettings[0], 1)
		assert.Empty(t, idx.StmtSettings[1])
	})

	t.Run("header_comment_then_blank_line_then_directive_then_blank_line_is_file_header", func(t *testing.T) {
		t.Parallel()

		src := "-- Copyright 2026\n\n-- bqlang: format.identifier_style = AS_IS\n\nSELECT Foo FROM t1;\n"
		idx := directives.ParseSource(src)
		require.Len(t, idx.Directives, 1)
		assert.Empty(t, idx.Problems)
		assert.Equal(t, directives.ScopeFileHeader, idx.Directives[0].Scope)
	})

	t.Run("footer_directive_is_file_wide", func(t *testing.T) {
		t.Parallel()

		src := "SELECT Foo FROM t1;\n\nSELECT Bar FROM t2;\n\n-- bqlang: format.identifier_style = AS_IS\n"
		idx := directives.ParseSource(src)
		require.Len(t, idx.Directives, 1)
		assert.Empty(t, idx.Problems)
		assert.Equal(t, directives.ScopeFileFooter, idx.Directives[0].Scope)
		require.Len(t, idx.FileSettings, 1)
	})

	t.Run("mid_file_preceding_statement_with_or_without_blank_line_before", func(t *testing.T) {
		t.Parallel()

		src := "SELECT a FROM t1;\n\n-- bqlang: format.identifier_style = AS_IS\nSELECT Foo FROM t2;\n-- bqlang: format.soft_max_cols = 120\nSELECT Bar FROM t3;\n"
		idx := directives.ParseSource(src)
		require.Len(t, idx.Directives, 2)
		assert.Empty(t, idx.Problems)

		assert.Equal(t, directives.ScopeStatement, idx.Directives[0].Scope)
		assert.Equal(t, 1, idx.Directives[0].StmtIndex)
		assert.Equal(t, directives.ScopeStatement, idx.Directives[1].Scope)
		assert.Equal(t, 2, idx.Directives[1].StmtIndex)
	})

	t.Run("detached_mid_file_config_emits_problem", func(t *testing.T) {
		t.Parallel()

		src := "SELECT a FROM t1;\n\n-- bqlang: format.identifier_style = AS_IS\n\nSELECT Foo FROM t2;\n"
		idx := directives.ParseSource(src)
		require.Len(t, idx.Directives, 1)
		assert.Equal(t, directives.ScopeDetached, idx.Directives[0].Scope)
		assert.NotEmpty(t, idx.Problems)
		assert.Empty(t, idx.FileSettings)
		assert.Empty(t, idx.StmtSettings[1])
	})

	t.Run("inside_statement_and_inline_config_emit_problems", func(t *testing.T) {
		t.Parallel()

		src := "SELECT a\n  -- bqlang: format.identifier_style = AS_IS\n  FROM t1; -- bqlang: format.indentation = 4\n"
		idx := directives.ParseSource(src)
		require.Len(t, idx.Directives, 2)
		assert.Equal(t, directives.ScopeInsideStatement, idx.Directives[0].Scope)
		assert.Equal(t, directives.ScopeInline, idx.Directives[1].Scope)
		assert.Len(t, idx.Problems, 2)
	})
}

func TestParseValuesAndMultipleAssignments(t *testing.T) {
	t.Parallel()

	src := "-- bqlang: format.identifier_style = AS_IS, format.soft_max_cols = 120, lint.extend_ignore = [BQP004, \"CV04\"], cost.warn_above = \"10 TB\" -- keep legacy names\nSELECT 1;\n"
	idx := directives.ParseSource(src)
	require.Empty(t, idx.Problems)

	require.Len(t, idx.FileSettings, 4)
	assert.Equal(t, "format.identifier_style", idx.FileSettings[0].Key)
	assert.Equal(t, "AS_IS", idx.FileSettings[0].Value)
	assert.Equal(t, "format.soft_max_cols", idx.FileSettings[1].Key)
	assert.Equal(t, int64(120), idx.FileSettings[1].Value)
	assert.Equal(t, "lint.extend_ignore", idx.FileSettings[2].Key)
	assert.Equal(t, []string{"BQP004", "CV04"}, idx.FileSettings[2].Value)
	assert.Equal(t, "cost.warn_above", idx.FileSettings[3].Key)
	assert.Equal(t, "10 TB", idx.FileSettings[3].Value)
}

func TestParseFormatControlDirectives(t *testing.T) {
	t.Parallel()

	t.Run("file_skip_in_header_and_footer", func(t *testing.T) {
		t.Parallel()

		idx1 := directives.ParseSource("-- bqlang: format skip\nselect 1;\n")
		assert.True(t, idx1.FormatSkipFile)
		assert.Empty(t, idx1.Problems)

		idx2 := directives.ParseSource("select 1;\n\n-- bqlang: format skip\n")
		assert.True(t, idx2.FormatSkipFile)
		assert.Empty(t, idx2.Problems)
	})

	t.Run("statement_skip", func(t *testing.T) {
		t.Parallel()

		src := "SELECT 1;\n\n-- bqlang: format skip\nselect   2;\n\nSELECT 3;\n"
		idx := directives.ParseSource(src)
		assert.False(t, idx.FormatSkipFile)
		assert.Empty(t, idx.Problems)
		assert.False(t, idx.IsStatementSkipped(0, 0, 8))
		assert.True(t, idx.IsStatementSkipped(1, 35, 45))
		assert.False(t, idx.IsStatementSkipped(2, 48, 56))
	})

	t.Run("format_off_on_regions_and_unmatched_problems", func(t *testing.T) {
		t.Parallel()

		src := "SELECT 1;\n\n-- bqlang: format off\nselect   2;\n-- bqlang: format on\n\nSELECT 3;\n"
		idx := directives.ParseSource(src)
		assert.Empty(t, idx.Problems)
		require.Len(t, idx.FormatOffRanges, 1)
		assert.True(t, idx.FormatOffRanges[0].Closed)

		bad := "-- bqlang: format on\n-- bqlang: format off\n-- bqlang: format off\nselect 1;\n"
		idxBad := directives.ParseSource(bad)
		assert.Len(t, idxBad.Problems, 3) // unmatched on, redundant off, unclosed off
	})
}

func TestParseLintVerbsAndJinjaComments(t *testing.T) {
	t.Parallel()

	src := "{# bqlang: lint disable=BQP004, CV04 #}\nSELECT * FROM t;\n-- bqlang: lint enable=BQP004\n-- bqlang: lint ignore-next-line AL01\nSELECT 1;\n"
	idx := directives.ParseSource(src)
	assert.Empty(t, idx.Problems)
	require.Len(t, idx.Directives, 3)
	assert.Equal(t, directives.KindLintDisable, idx.Directives[0].Kind)
	assert.Equal(t, "BQP004, CV04", idx.Directives[0].ArgText)
	assert.Equal(t, directives.KindLintEnable, idx.Directives[1].Kind)
	assert.Equal(t, "BQP004", idx.Directives[1].ArgText)
	assert.Equal(t, directives.KindLintIgnoreNext, idx.Directives[2].Kind)
	assert.Equal(t, "AL01", idx.Directives[2].ArgText)
}

func TestHighlightCommentMinimal(t *testing.T) {
	t.Parallel()

	cases := []struct {
		comment    string
		wantPrefix string
		wantKeys   []string
	}{
		{
			comment:    "-- bqlang: format.identifier_style = AS_IS -- keep case",
			wantPrefix: "bqlang:",
			wantKeys:   []string{"format.identifier_style"},
		},
		{
			comment:    "-- bqlang: format off",
			wantPrefix: "bqlang:",
			wantKeys:   []string{"format off"},
		},
		{
			comment:    "-- bqlint: ignore-next-line BQP004",
			wantPrefix: "bqlint:",
			wantKeys:   []string{"ignore-next-line"},
		},
		{
			comment:    "-- noqa: disable=BQP004",
			wantPrefix: "noqa:",
			wantKeys:   []string{"disable"},
		},
		{
			comment: "-- regular comment",
		},
	}

	for _, tc := range cases {
		tok := syntax.Token{Kind: syntax.TokenComment, Start: int32(0), End: int32(len(tc.comment))}
		spans, ok := directives.HighlightComment(tc.comment, tok)
		if tc.wantPrefix == "" {
			assert.False(t, ok, tc.comment)

			continue
		}

		require.True(t, ok, tc.comment)
		assert.Equal(t, tc.wantPrefix, tc.comment[spans.Prefix.Start:spans.Prefix.End], tc.comment)
		require.Len(t, spans.Keys, len(tc.wantKeys), tc.comment)
		for i, k := range spans.Keys {
			assert.Equal(t, tc.wantKeys[i], tc.comment[k.Start:k.End], tc.comment)
		}
	}
}
