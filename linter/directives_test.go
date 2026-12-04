package linter_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/linter"
)

func lintConfigWithSelect(sel ...string) *bqconfig.LoadedConfig {
	cfg := bqconfig.DefaultLoadedConfig()
	cfg.Lint.Select = sel

	return cfg
}

func TestBqlangLintDirectivesAndOverrides(t *testing.T) {
	t.Parallel()

	l, err := linter.New()
	require.NoError(t, err)

	ctx := context.Background()

	t.Run("bqlang_lint_ignore_next_line_and_disable_enable", func(t *testing.T) {
		t.Parallel()

		sql := `-- bqlang: lint ignore-next-line CV04
SELECT COUNT(1) FROM t;

-- bqlang: lint disable=CV04
SELECT COUNT(1) FROM t2;
-- bqlang: lint enable=CV04
SELECT COUNT(1) FROM t3;
`
		diags, cerr := l.Check(ctx, sql, linter.CheckOptions{
			Config: lintConfigWithSelect("CV04", "BQL001", "BQL002", "BQL004"),
		})
		require.NoError(t, cerr)
		require.Len(t, diags, 1)
		assert.Equal(t, "CV04", diags[0].Code)
		assert.Equal(t, 6, diags[0].Range.Start.Line) // 0-based line 6 = SELECT COUNT(1) FROM t3
	})

	t.Run("bqlang_lint_skip_skips_file", func(t *testing.T) {
		t.Parallel()

		sql := "-- bqlang: lint skip\nSELECT COUNT(1) FROM t;\n"
		diags, cerr := l.Check(ctx, sql, linter.CheckOptions{
			Config: lintConfigWithSelect("CV04", "BQL001", "BQL004"),
		})
		require.NoError(t, cerr)
		assert.Empty(t, diags)
	})

	t.Run("bqlang_file_and_statement_config_overrides", func(t *testing.T) {
		t.Parallel()

		sql := `-- bqlang: lint.severity.CV04 = error
SELECT COUNT(1) FROM t1;

-- bqlang: lint.extend_ignore = [CV04]
SELECT COUNT(1) FROM t2;

SELECT COUNT(1) FROM t3;
`
		diags, cerr := l.Check(ctx, sql, linter.CheckOptions{
			Config: lintConfigWithSelect("CV04", "BQL004"),
		})
		require.NoError(t, cerr)
		require.Len(t, diags, 2)
		assert.Equal(t, "CV04", diags[0].Code)
		assert.Equal(t, bqconfig.SeverityError, diags[0].Severity)
		assert.Equal(t, 1, diags[0].Range.Start.Line)
		assert.Equal(t, "CV04", diags[1].Code)
		assert.Equal(t, bqconfig.SeverityError, diags[1].Severity)
		assert.Equal(t, 6, diags[1].Range.Start.Line)
	})

	t.Run("bql004_flags_invalid_and_misplaced_directives", func(t *testing.T) {
		t.Parallel()

		sql := `-- bqlang: format.identifier_style = BOGUS, extends = ".."
SELECT 1;

-- bqlang: format.indentation = 4

SELECT 2;
`
		diags, cerr := l.Check(ctx, sql, linter.CheckOptions{
			Config: lintConfigWithSelect("BQL004"),
		})
		require.NoError(t, cerr)
		require.Len(t, diags, 3)
		for _, d := range diags {
			assert.Equal(t, "BQL004", d.Code)
			assert.Equal(t, "invalid-directive", d.Slug)
		}
	})
}
