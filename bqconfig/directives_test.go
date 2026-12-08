package bqconfig_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/formatter"
)

func TestResolveDirectivesFileAndStatementOverrides(t *testing.T) {
	t.Parallel()

	base := bqconfig.DefaultLoadedConfig()
	base.PrintOptions.IdentifierStyle = formatter.LowerCase
	base.MaxBytesBilled = 10 * 1024 * 1024 * 1024 // 10 GiB

	sql := `-- bqlang: format.identifier_style = AS_IS, cost.max_bytes_billed = "100 GB", labels.team = growth
SELECT Foo FROM t1;

-- bqlang: format.indentation = 4, lint.extend_ignore = [BQP004], cost.warn_above = "$5"
SELECT Bar FROM t2;

-- bqlang: format.soft_max_cols = 120
`

	ov := base.ResolveDirectives(sql)
	require.Empty(t, ov.Problems)

	// Header + footer apply to the entire file.
	assert.Equal(t, formatter.AsIs, ov.File.PrintOptions.IdentifierStyle)
	assert.Equal(t, 120, ov.File.PrintOptions.SoftMaxColumns)
	assert.Equal(t, 2, ov.File.PrintOptions.Indentation)
	assert.Equal(t, int64(100_000_000_000), ov.File.MaxBytesBilled) // overridden upward cleanly

	labels, sources, err := ov.File.Labels.For("acme-prod")
	require.NoError(t, err)
	assert.Equal(t, "growth", labels["team"])
	require.Len(t, sources, 1)
	assert.Equal(t, "directive", sources[0].From)

	// Statement 0 inherits file config.
	stmt0 := ov.ForStatement(0)
	assert.Equal(t, 2, stmt0.PrintOptions.Indentation)
	assert.Empty(t, stmt0.Lint.ExtendIgnore)

	// Statement 1 gets statement-scoped overrides on top of file config.
	stmt1 := ov.ForStatement(1)
	assert.Equal(t, formatter.AsIs, stmt1.PrintOptions.IdentifierStyle)
	assert.Equal(t, 120, stmt1.PrintOptions.SoftMaxColumns)
	assert.Equal(t, 4, stmt1.PrintOptions.Indentation)
	assert.Equal(t, []string{"BQP004"}, stmt1.Lint.ExtendIgnore)
	assert.InDelta(t, 5.0, stmt1.LSP.CostWarningThresholdUSD, 1e-9)

	// Base config was not mutated; only configs with lint/LSP overrides invalidate RuleSourceKey.
	assert.Equal(t, formatter.LowerCase, base.PrintOptions.IdentifierStyle)
	assert.NotNil(t, ov.File.RuleSourceKey())
	assert.Nil(t, stmt1.RuleSourceKey())
}

func TestResolveDirectivesAllowlistAndValidation(t *testing.T) {
	t.Parallel()

	base := bqconfig.DefaultLoadedConfig()
	sql := `-- bqlang: extends = "..", lint.cache_dir = "/tmp", format.identifier_style = BOGUS, format.unknown_key = 1
-- bqlang: lint.severity.@default = off, labels.BadKey = val
SELECT 1;
`
	ov := base.ResolveDirectives(sql)
	assert.Len(t, ov.Problems, 6)
	// Invalid format.identifier_style leaves base default untouched.
	assert.Equal(t, formatter.AsIs, ov.File.PrintOptions.IdentifierStyle)
}

func TestDirectiveKeysMatchesAllowlist(t *testing.T) {
	t.Parallel()

	keys := bqconfig.DirectiveKeys()
	require.NotEmpty(t, keys)

	for _, s := range keys {
		allowed, reason := bqconfig.IsDirectiveKeyAllowed(s.Path)
		assert.True(t, allowed, "DirectiveKeys returned disallowed %s: %s", s.Path, reason)
	}

	allowed, _ := bqconfig.IsDirectiveKeyAllowed("cost.max_bytes_billed")
	assert.True(t, allowed)

	allowed, reason := bqconfig.IsDirectiveKeyAllowed("extends")
	assert.False(t, allowed)
	assert.NotEmpty(t, reason)
}

func TestDirectiveOverlayForOffsetAndFormatSkip(t *testing.T) {
	t.Parallel()

	base := bqconfig.DefaultLoadedConfig()
	base.PrintOptions.Indentation = 2

	prefixes := []struct {
		name   string
		prefix string
	}{
		{"nested_case_in_begin", "BEGIN\n  SELECT CASE WHEN x = 1 THEN CASE WHEN y = 1 THEN 10 END END;\nEND;\n"},
		{"procedural_case_stmt", "BEGIN\n  CASE x WHEN 1 THEN SELECT 1; END CASE;\nEND;\n"},
		{"alias_named_begin", "SELECT 1 AS begin;\n"},
		{"standalone_begin_tx", "BEGIN;\n"},
		{"comment_in_end_if", "BEGIN\n  IF x THEN SELECT 1; END /* c */ IF;\nEND;\n"},
		{"backtick_loop_label", "`lbl`: LOOP\n  SELECT 1;\nEND LOOP;\n"},
		{"jinja_if_with_semi", "{% if cond %}\nSELECT 1;\n{% endif %};\n"},
		{"unclosed_quote_semi", "SELECT 'unclosed\n;\n"},
	}

	for _, tc := range prefixes {
		doc := tc.prefix + "-- bqlang: format.indentation = 4\n    SELECT CASE\n"
		assert.True(t, bqconfig.ContainsDirectiveMarker(doc), tc.name)

		ov := base.ResolveDirectives(doc)
		// Leading spaces on the statement's first line and trailing newline of unterminated statement both resolve to stmt 1.
		firstLineOff := len(tc.prefix) + len("-- bqlang: format.indentation = 4\n")
		assert.Equal(t, 4, ov.ForOffset(firstLineOff).PrintOptions.Indentation, tc.name)
		assert.Equal(t, 4, ov.ForOffset(len(doc)).PrintOptions.Indentation, tc.name)
		assert.Equal(t, 2, ov.ForOffset(0).PrintOptions.Indentation, tc.name)
		assert.False(t, ov.IsFormatSkippedAt(len(doc)), tc.name)
	}

	// File-wide format skip.
	ovSkipFile := base.ResolveDirectives("-- bqlang: format skip\nSELECT 1\n")
	assert.True(t, ovSkipFile.IsFormatSkippedAt(0))
	assert.True(t, ovSkipFile.IsFormatSkippedAt(len("-- bqlang: format skip\nSELECT 1\n")))

	// Statement-scoped format skip and format off..on region.
	regionSQL := "SELECT 1;\n-- bqlang: format skip\nSELECT 2;\nSELECT 3;\n-- bqlang: format off\nSELECT 4;\n-- bqlang: format on\nSELECT 5;\n"
	ovRegion := base.ResolveDirectives(regionSQL)
	assert.False(t, ovRegion.IsFormatSkippedAt(0))
	assert.True(t, ovRegion.IsFormatSkippedAt(len("SELECT 1;\n-- bqlang: format skip\n")))
	assert.False(t, ovRegion.IsFormatSkippedAt(len("SELECT 1;\n-- bqlang: format skip\nSELECT 2;\n")))
	assert.True(t, ovRegion.IsFormatSkippedAt(len("SELECT 1;\n-- bqlang: format skip\nSELECT 2;\nSELECT 3;\n-- bqlang: format off\n")))
	assert.False(t, ovRegion.IsFormatSkippedAt(len(regionSQL)-len("SELECT 5;\n")))
}
