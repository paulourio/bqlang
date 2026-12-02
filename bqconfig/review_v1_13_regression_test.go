package bqconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMAJ09_MigrateLegacySeverityDedupAndExactBytes verifies MAJ-09 (migrate.go).
func TestMAJ09_MigrateLegacySeverityDedupAndExactBytes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	legacy := filepath.Join(dir, LegacyFileName)
	raw := `
[lsp]
require_partition_filter_severity = "error"
cost_warning_threshold_bytes = 9007199254740993

[lint.severity]
bqp001 = "warning"
`
	require.NoError(t, os.WriteFile(legacy, []byte(raw), 0o600))

	content, notes, err := MigrateLegacy(legacy)
	require.NoError(t, err)

	// Output must parse cleanly without duplicate severity key error.
	cfgPath := FolderConfigPath(dir)
	probs := CheckFile(cfgPath, content)
	for _, p := range probs {
		assert.True(t, p.Warning, "unexpected CheckFile error: %+v", p)
	}

	parsed, err := parseAnyFile(cfgPath, content)
	require.NoError(t, err)
	assert.Equal(t, SeverityWarning, parsed.lint.Severity["BQP001"])
	assert.Equal(t, int64(9007199254740993), parsed.lsp.CostWarningThresholdBytes,
		"exact int64 byte threshold above 2^53 must survive MigrateLegacy without float64 rounding")
	assert.True(t, len(notes) > 0 && strings.Contains(notes[0], "BQP001"))
}

// TestMAJ09_CheckFileDeterministicAndAccuratePositions verifies MAJ-09 (check.go & keypos.go).
func TestMAJ09_CheckFileDeterministicAndAccuratePositions(t *testing.T) {
	t.Parallel()

	src := `[lint.rules.AL02]
aliasing = "explicit"

[lint.rules.AL01]
bad_option = "nope"

[lint.severity]
BQP001 = "bogus"
bqp001 = "error"

[[format.styles]]
name = "first"
include = "*.sql"

[[format.styles]]
name = "second"
regex = "[invalid"
`
	first := CheckFile("/repo/.bqlang/config.toml", []byte(src))
	require.NotEmpty(t, first)

	// Run repeatedly to confirm deterministic ordering across Go map iteration.
	for range 10 {
		got := CheckFile("/repo/.bqlang/config.toml", []byte(src))
		assert.Equal(t, first, got, "CheckFile output must be deterministic")
	}

	var al01Line, style2Line int
	for _, p := range first {
		if strings.Contains(p.Key, "AL01") {
			al01Line = p.Line
		}

		if strings.HasPrefix(p.Key, "format.styles[1]") {
			style2Line = p.Line
		}
	}

	assert.GreaterOrEqual(t, al01Line, 4, "AL01 error must not be attributed to line 1 ([lint.rules.AL02])")
	assert.GreaterOrEqual(t, style2Line, 15, "second [[format.styles]] error must point to the second style block")
}

// TestMAJ09_UnsetNormalizationRebaseOrderAndValidation verifies MAJ-09 (merge.go).
func TestMAJ09_UnsetNormalizationRebaseOrderAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("validateUnsetLint rejects invalid map subpaths", func(t *testing.T) {
		t.Parallel()

		for _, bad := range []string{
			"lint.severity.BQP001.extra",
			"lint.per_file_ignores.foo.extra",
			"lint.rules.AL01.aliasing.extra",
		} {
			p, err := parseSettingPath(bad)
			require.NoError(t, err)
			assert.Error(t, validateUnsetPath(p), "expected error for %q", bad)
		}
	})

	t.Run("unset normalizes rule keys and runs after PerFileIgnores glob rebasing", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		childDir := filepath.Join(root, "models")
		require.NoError(t, os.MkdirAll(filepath.Join(root, DirName), 0o750))
		require.NoError(t, os.MkdirAll(filepath.Join(childDir, DirName), 0o750))

		parentTOML := `
[lint.rules.al01]
aliasing = "implicit"

[lint.per_file_ignores]
"models/foo.sql" = ["BQP001"]
`
		childTOML := `
extends = "../.bqlang/config.toml"
unset = ["lint.rules.AL01", 'lint.per_file_ignores."foo.sql"']
`
		require.NoError(t, os.WriteFile(FolderConfigPath(root), []byte(parentTOML), 0o600))
		require.NoError(t, os.WriteFile(FolderConfigPath(childDir), []byte(childTOML), 0o600))

		loader, err := NewLoader("")
		require.NoError(t, err)

		sqlPath := filepath.Join(childDir, "foo.sql")
		cfg, err := loader.ConfigFor(sqlPath, false)
		require.NoError(t, err)
		assert.Empty(t, cfg.Lint.Rules, "unset lint.rules.AL01 must remove normalized al01")
		assert.Empty(t, cfg.Lint.PerFileIgnores, "unset lint.per_file_ignores must match rebased child-relative glob")

		// Minor #7: Explain must not carry stale Source for emptied maps.
		explained, err := loader.Explain(sqlPath, "")
		require.NoError(t, err)
		assert.Nil(t, explained["lint.rules"].Value)
		assert.Empty(t, explained["lint.rules"].Source)
		assert.Nil(t, explained["lint.per_file_ignores"].Value)
		assert.Empty(t, explained["lint.per_file_ignores"].Source)
	})
}

// TestMinor7_ExplainStaleSourceMaxFileBytesAndCostSeverity verifies Minor #7.
func TestMinor7_ExplainStaleSourceMaxFileBytesAndCostSeverity(t *testing.T) {
	t.Parallel()

	t.Run("Explain clears stale Source when child select/ignore/exclude clears extend_*", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		childDir := filepath.Join(root, "sub")
		require.NoError(t, os.MkdirAll(filepath.Join(root, DirName), 0o750))
		require.NoError(t, os.MkdirAll(filepath.Join(childDir, DirName), 0o750))

		parentTOML := `
[lint]
extend_select = ["BQP001"]
extend_ignore = ["AL01"]
extend_exclude = ["tmp/*.sql"]
`
		childTOML := `
extends = "../.bqlang/config.toml"
[lint]
select = ["DEFAULT"]
ignore = []
exclude = []
`
		require.NoError(t, os.WriteFile(FolderConfigPath(root), []byte(parentTOML), 0o600))
		require.NoError(t, os.WriteFile(FolderConfigPath(childDir), []byte(childTOML), 0o600))

		loader, err := NewLoader("")
		require.NoError(t, err)

		explained, err := loader.Explain(filepath.Join(childDir, "q.sql"), "")
		require.NoError(t, err)
		for _, k := range []string{"lint.extend_select", "lint.extend_ignore", "lint.extend_exclude"} {
			assert.Nil(t, explained[k].Value, "%s value should be nil", k)
			assert.Empty(t, explained[k].Source, "%s source should be empty when cleared", k)
		}
	})

	t.Run("Setting.Validate enforces MaxFileBytes", func(t *testing.T) {
		t.Parallel()

		s, ok := SettingFor("lint.cache_dir")
		require.True(t, ok)

		huge := strings.Repeat("a", MaxFileBytes+1)
		err := s.Validate(huge)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "limit")
	})

	t.Run("cost.severity accepts uppercase WARNING via ParseSeverity", func(t *testing.T) {
		t.Parallel()

		parsed, err := parseAnyFile("/repo/.bqlang/config.toml", []byte("[cost]\nseverity = \"WARNING\"\n"))
		require.NoError(t, err)
		assert.Equal(t, SeverityWarning, parsed.lsp.CostDiagnosticSeverity)
	})
}
