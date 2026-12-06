package formatter_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

func mustFormatIdempotent(t *testing.T, input string, opts *formatter.PrintOptions) (string, []string) {
	t.Helper()

	var warnings []string
	f := formatter.NewBigQueryFormatter(
		formatter.WithPrintOptions(opts),
		formatter.WithWarningFunc(func(msg string) {
			warnings = append(warnings, msg)
		}),
	)

	first, err := f.Format(input)
	require.NoError(t, err)

	f.WarningFunc = nil
	second, err := f.Format(first)
	require.NoError(t, err)
	assert.Equal(t, first, second, "formatting must be idempotent")

	return first, warnings
}

func TestFormatDirectivesFileHeaderAndFooter(t *testing.T) {
	t.Parallel()

	opts := formatter.DefaultPrintOptions()
	opts.IdentifierStyle = formatter.LowerCase

	t.Run("header_line1_applies_to_entire_file", func(t *testing.T) {
		t.Parallel()

		in := "-- bqlang: format.identifier_style = AS_IS\nselect Foo from t1;\nselect Bar from t2;\n"
		got, warnings := mustFormatIdempotent(t, in, opts)
		assert.Empty(t, warnings)
		assert.Equal(t, "-- bqlang: format.identifier_style = AS_IS\nSELECT Foo\n  FROM t1;\n\nSELECT Bar\n  FROM t2;\n", got)
	})

	t.Run("footer_applies_to_entire_file", func(t *testing.T) {
		t.Parallel()

		in := "select Foo from t1;\n\nselect Bar from t2;\n\n-- bqlang: format.identifier_style = AS_IS\n"
		got, warnings := mustFormatIdempotent(t, in, opts)
		assert.Empty(t, warnings)
		assert.Equal(t, "SELECT Foo\n  FROM t1;\n\nSELECT Bar\n  FROM t2;\n-- bqlang: format.identifier_style = AS_IS\n", got)
	})
}

func TestFormatDirectivesStatementScoped(t *testing.T) {
	t.Parallel()

	opts := formatter.DefaultPrintOptions()
	opts.IdentifierStyle = formatter.LowerCase

	t.Run("stmt0_separated_from_header_comment_applies_only_to_stmt0", func(t *testing.T) {
		t.Parallel()

		in := "-- File header comment\n\n-- bqlang: format.identifier_style = AS_IS\nselect Foo from t1;\nselect Bar from t2;\n"
		got, warnings := mustFormatIdempotent(t, in, opts)
		assert.Empty(t, warnings)
		assert.Equal(t, "-- File header comment\n\n-- bqlang: format.identifier_style = AS_IS\nSELECT Foo\n  FROM t1;\n\nSELECT bar\n  FROM t2;\n", got)
	})

	t.Run("mid_file_statement_override_with_or_without_leading_blank_line", func(t *testing.T) {
		t.Parallel()

		in := "select Foo from t1;\n-- bqlang: format.identifier_style = AS_IS\nselect Bar from t2;\nselect Baz from t3;\n"
		got, warnings := mustFormatIdempotent(t, in, opts)
		assert.Empty(t, warnings)
		assert.Equal(t, "SELECT foo\n  FROM t1;\n\n-- bqlang: format.identifier_style = AS_IS\nSELECT Bar\n  FROM t2;\n\nSELECT baz\n  FROM t3;\n", got)
	})

	t.Run("grouped_declare_gets_blank_line_before_statement_directive", func(t *testing.T) {
		t.Parallel()

		in := "DECLARE Foo INT64;\n-- bqlang: format.identifier_style = AS_IS\nDECLARE Bar INT64;\n"
		got, warnings := mustFormatIdempotent(t, in, opts)
		assert.Empty(t, warnings)
		assert.Equal(t, "DECLARE foo INT64;\n\n-- bqlang: format.identifier_style = AS_IS\nDECLARE Bar INT64;\n", got)
	})
}

func TestFormatDirectivesSkipAndOffOn(t *testing.T) {
	t.Parallel()

	opts := formatter.DefaultPrintOptions()

	t.Run("file_format_skip_in_header_returns_verbatim", func(t *testing.T) {
		t.Parallel()

		in := "-- bqlang: format skip\nselect   a,   b   from   t\n"
		got, warnings := mustFormatIdempotent(t, in, opts)
		assert.Empty(t, warnings)
		assert.Equal(t, in, got)
	})

	t.Run("file_format_skip_in_footer_returns_verbatim", func(t *testing.T) {
		t.Parallel()

		in := "select   a,   b   from   t;\n\n-- bqlang: format skip\n"
		got, warnings := mustFormatIdempotent(t, in, opts)
		assert.Empty(t, warnings)
		assert.Equal(t, in, got)
	})

	t.Run("statement_format_skip", func(t *testing.T) {
		t.Parallel()

		in := "select a from t1;\n\n-- bqlang: format skip\nselect   b,   c\n  from   t2;\n\nselect d from t3;\n"
		got, warnings := mustFormatIdempotent(t, in, opts)
		assert.Empty(t, warnings)
		assert.Equal(t, "SELECT a\n  FROM t1;\n\n-- bqlang: format skip\nselect   b,   c\n  from   t2;\n\nSELECT d\n  FROM t3;\n", got)
	})

	t.Run("format_off_on_multiple_statements_preserved_verbatim", func(t *testing.T) {
		t.Parallel()

		in := "select a from t1;\n\n-- bqlang: format off\nselect   b   from   t2;\n-- keep comment\nselect   c   from   t3;\n-- bqlang: format on\n\nselect d from t4;\n"
		got, warnings := mustFormatIdempotent(t, in, opts)
		assert.Empty(t, warnings)
		assert.Equal(t, "SELECT a\n  FROM t1;\n\n-- bqlang: format off\nselect   b   from   t2;\n-- keep comment\nselect   c   from   t3;\n-- bqlang: format on\n\nSELECT d\n  FROM t4;\n", got)
	})

	t.Run("format_off_on_at_eof", func(t *testing.T) {
		t.Parallel()

		in := "select a from t1;\n\n-- bqlang: format off\nselect   b   from   t2;\n-- bqlang: format on\n"
		got, warnings := mustFormatIdempotent(t, in, opts)
		assert.Empty(t, warnings)
		assert.Equal(t, "SELECT a\n  FROM t1;\n\n-- bqlang: format off\nselect   b   from   t2;\n-- bqlang: format on\n", got)
	})

	t.Run("format_off_on_with_jinja", func(t *testing.T) {
		t.Parallel()

		in := "select a from {{ ref('t1') }};\n\n-- bqlang: format off\nselect   b   from   {{ ref('t2') }};\n-- bqlang: format on\n"
		got, warnings := mustFormatIdempotent(t, in, opts)
		assert.Empty(t, warnings)
		assert.Equal(t, "SELECT a\n  FROM {{ ref('t1') }};\n\n-- bqlang: format off\nselect   b   from   {{ ref('t2') }};\n-- bqlang: format on\n", got)
	})
}

func TestFormatDirectivesInvalidFallsBackWithWarning(t *testing.T) {
	t.Parallel()

	opts := formatter.DefaultPrintOptions()
	opts.IdentifierStyle = formatter.LowerCase

	in := "-- bqlang: format.identifier_style = NOT_A_STYLE\nselect Foo from t1;\n"
	got, warnings := mustFormatIdempotent(t, in, opts)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "format.identifier_style")
	assert.Equal(t, "-- bqlang: format.identifier_style = NOT_A_STYLE\nSELECT foo\n  FROM t1\n", got)
}

func TestFormatDirectivesAlignTrailingCommentsPerStatement(t *testing.T) {
	t.Parallel()

	t.Run("disable_for_one_statement_when_file_enabled", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.AlignTrailingComments = true

		in := "SELECT a, -- c1\n       long_column_name -- c2\n  FROM t1; -- end1\n\n" +
			"-- bqlang: format.align_trailing_comments = false\n" +
			"SELECT a, -- c3\n       long_column_name -- c4\n  FROM t2; -- end2\n\n" +
			"SELECT a, -- c5\n       long_column_name -- c6\n  FROM t3;\n"

		want := "SELECT a,                -- c1\n" +
			"       long_column_name  -- c2\n" +
			"  FROM t1;               -- end1\n\n" +
			"-- bqlang: format.align_trailing_comments = false\n" +
			"SELECT a,  -- c3\n" +
			"       long_column_name  -- c4\n" +
			"  FROM t2;  -- end2\n\n" +
			"SELECT a,                -- c5\n" +
			"       long_column_name  -- c6\n" +
			"  FROM t3;\n"

		got, warnings := mustFormatIdempotent(t, in, opts)
		assert.Empty(t, warnings)
		assert.Equal(t, want, got)
	})

	t.Run("enable_for_one_statement_when_file_disabled", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.AlignTrailingComments = false

		in := "SELECT a, -- c1\n       long_column_name -- c2\n  FROM t1; -- end1\n\n" +
			"-- bqlang: format.align_trailing_comments = true\n" +
			"SELECT a, -- c3\n       long_column_name -- c4\n  FROM t2; -- end2\n\n" +
			"SELECT a, -- c5\n       long_column_name -- c6\n  FROM t3;\n"

		want := "SELECT a,  -- c1\n" +
			"       long_column_name  -- c2\n" +
			"  FROM t1;  -- end1\n\n" +
			"-- bqlang: format.align_trailing_comments = true\n" +
			"SELECT a,                -- c3\n" +
			"       long_column_name  -- c4\n" +
			"  FROM t2;               -- end2\n\n" +
			"SELECT a,  -- c5\n" +
			"       long_column_name  -- c6\n" +
			"  FROM t3;\n"

		got, warnings := mustFormatIdempotent(t, in, opts)
		assert.Empty(t, warnings)
		assert.Equal(t, want, got)
	})
}
