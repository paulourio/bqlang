package bqconfig_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestREJ01CostMaxBytesBilledDirectiveOverrides(t *testing.T) {
	t.Parallel()

	base := bqconfig.DefaultLoadedConfig()
	base.MaxBytesBilled = 1_000_000_000

	sql := strings.Join([]string{
		`-- bqlang: cost.max_bytes_billed = "2 GB"`,
		"",
		`-- bqlang: cost.max_bytes_billed = "500 MB"`,
		"SELECT 1;",
		"",
		`-- bqlang: cost.max_bytes_billed = "0"`,
		"SELECT 2;",
	}, "\n")

	ov := base.ResolveDirectives(sql)
	require.Empty(t, ov.Problems)

	// Per-file directive overrides upward.
	assert.Equal(t, int64(2_000_000_000), ov.File.MaxBytesBilled)

	// Statement 0 overrides downward relative to file/base.
	stmt0 := ov.ForStatement(0)
	require.NotNil(t, stmt0)
	assert.Equal(t, int64(500_000_000), stmt0.MaxBytesBilled)

	// Statement 1 overrides to unlimited ("0").
	stmt1 := ov.ForStatement(1)
	require.NotNil(t, stmt1)
	assert.Equal(t, int64(0), stmt1.MaxBytesBilled)
}

func TestP223DirectiveIgnoreClearsExtendIgnore(t *testing.T) {
	t.Parallel()

	base := bqconfig.DefaultLoadedConfig()
	base.Lint.Enabled = true
	base.LintDefined.Enabled = true
	base.Lint.ExtendIgnore = []string{"BQP004"}
	base.LintDefined.ExtendIgnore = true

	sql := strings.Join([]string{
		`-- bqlang: lint.ignore = ["CV04"]`,
		"SELECT 1;",
	}, "\n")

	ov := base.ResolveDirectives(sql)
	require.Empty(t, ov.Problems)

	assert.Equal(t, []string{"CV04"}, ov.File.Lint.Ignore)
	assert.Nil(t, ov.File.Lint.ExtendIgnore)
	assert.False(t, ov.File.LintDefined.ExtendIgnore)

	bqp004 := bqconfig.RuleSpec{Code: "BQP004", Slug: "select-star", DefaultEnabled: true, DefaultSeverity: bqconfig.SeverityWarning}
	cv04 := bqconfig.RuleSpec{Code: "CV04", Slug: "count-star", DefaultEnabled: true, DefaultSeverity: bqconfig.SeverityWarning}

	prec := ov.File.PrecedenceInput("query.sql")
	assert.True(t, bqconfig.ResolveRule(bqp004, prec).Enabled, "BQP004 must no longer be ignored after lint.ignore directive")
	assert.False(t, bqconfig.ResolveRule(cv04, prec).Enabled, "CV04 must be ignored by lint.ignore directive")
}

func TestP230ExtendsSiblingRebasesLintGlobs(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	ws := filepath.Join(homeDir, "repo")
	teamACfg := bqconfig.FolderConfigPath(filepath.Join(ws, "team-a"))
	teamBCfg := bqconfig.FolderConfigPath(filepath.Join(ws, "team-b"))

	require.NoError(t, os.MkdirAll(filepath.Dir(teamACfg), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Dir(teamBCfg), 0o750))

	teamBToml := strings.Join([]string{
		"[lint]",
		`exclude = ["scratch/*.sql"]`,
		"",
		"[lint.per_file_ignores]",
		`"ignored/*.sql" = ["CV04"]`,
	}, "\n")
	teamAToml := strings.Join([]string{
		`extends = "../team-b/.bqlang/config.toml"`,
	}, "\n")

	require.NoError(t, os.WriteFile(teamBCfg, []byte(teamBToml), 0o600))
	require.NoError(t, os.WriteFile(teamACfg, []byte(teamAToml), 0o600))

	loader, err := bqconfig.NewLoader("", bqconfig.WithHome(homeDir), bqconfig.WithUserConfig(""))
	require.NoError(t, err)

	loaded, err := loader.ConfigFor(filepath.Join(ws, "team-a", "models", "q.sql"), false)
	require.NoError(t, err)

	assert.Equal(t, []string{"../team-b/scratch/*.sql"}, loaded.Lint.Exclude)
	assert.Contains(t, loaded.Lint.PerFileIgnores, "../team-b/ignored/*.sql")
	assert.NotContains(t, loaded.Lint.PerFileIgnores, "ignored/*.sql")

	cv04 := bqconfig.RuleSpec{Code: "CV04", Slug: "count-star", DefaultEnabled: true, DefaultSeverity: bqconfig.SeverityWarning}

	teamAIgnored := filepath.Join(ws, "team-a", "ignored", "q.sql")
	teamBIgnored := filepath.Join(ws, "team-b", "ignored", "q.sql")
	assert.True(t, bqconfig.ResolveRule(cv04, loaded.PrecedenceInput(teamAIgnored)).Enabled,
		"sibling team-b per_file_ignores must not match team-a/ignored/q.sql")
	assert.False(t, bqconfig.ResolveRule(cv04, loaded.PrecedenceInput(teamBIgnored)).Enabled,
		"sibling team-b per_file_ignores must still match team-b/ignored/q.sql")
}

func TestV1_6ChainedThreeLevelExtendsRebasesRelativeSiblingGlobs(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	ws := filepath.Join(homeDir, "ws")

	baseToml := filepath.Join(ws, "shared", "base.toml")
	teamACfg := bqconfig.FolderConfigPath(filepath.Join(ws, "team-a"))
	subCfg := bqconfig.FolderConfigPath(filepath.Join(ws, "team-a", "sub"))

	require.NoError(t, os.MkdirAll(filepath.Dir(baseToml), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Dir(teamACfg), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Dir(subCfg), 0o750))

	baseContent := strings.Join([]string{
		"[lint]",
		`exclude = ["gen/**", "../team-b/gen/**"]`,
		"",
		"[lint.per_file_ignores]",
		`"gen/*.sql" = ["CV04"]`,
		`"../team-b/gen/**" = ["AL01"]`,
	}, "\n")
	teamAContent := strings.Join([]string{
		`extends = "../shared/base.toml"`,
		"",
		"[lint.per_file_ignores]",
		`"../team-a/gen/**" = ["ST02"]`,
	}, "\n")
	subContent := "extends = \"../.bqlang/config.toml\"\n"

	require.NoError(t, os.WriteFile(baseToml, []byte(baseContent), 0o600))
	require.NoError(t, os.WriteFile(teamACfg, []byte(teamAContent), 0o600))
	require.NoError(t, os.WriteFile(subCfg, []byte(subContent), 0o600))

	loader, err := bqconfig.NewLoader("", bqconfig.WithHome(homeDir), bqconfig.WithUserConfig(""))
	require.NoError(t, err)

	loadedSub, err := loader.ConfigFor(filepath.Join(ws, "team-a", "sub", "q.sql"), false)
	require.NoError(t, err)

	assert.Contains(t, loadedSub.Lint.Exclude, "../../shared/gen/**")
	assert.Contains(t, loadedSub.Lint.Exclude, "../../team-b/gen/**")

	cv04 := bqconfig.RuleSpec{Code: "CV04", Slug: "count-star", DefaultEnabled: true, DefaultSeverity: bqconfig.SeverityWarning}
	al01 := bqconfig.RuleSpec{Code: "AL01", Slug: "explicit-table-alias", DefaultEnabled: true, DefaultSeverity: bqconfig.SeverityWarning}
	st02 := bqconfig.RuleSpec{Code: "ST02", Slug: "unnecessary-case", DefaultEnabled: true, DefaultSeverity: bqconfig.SeverityWarning}

	assert.True(t, bqconfig.ResolveRule(cv04, loadedSub.PrecedenceInput(filepath.Join(ws, "team-a", "sub", "gen", "q.sql"))).Enabled)
	assert.True(t, bqconfig.ResolveRule(cv04, loadedSub.PrecedenceInput(filepath.Join(ws, "team-a", "gen", "q.sql"))).Enabled)
	assert.False(t, bqconfig.ResolveRule(cv04, loadedSub.PrecedenceInput(filepath.Join(ws, "shared", "gen", "q.sql"))).Enabled)

	assert.False(t, bqconfig.ResolveRule(al01, loadedSub.PrecedenceInput(filepath.Join(ws, "team-b", "gen", "q.sql"))).Enabled)
	assert.True(t, bqconfig.ResolveRule(al01, loadedSub.PrecedenceInput(filepath.Join(ws, "team-a", "sub", "gen", "q.sql"))).Enabled)

	assert.False(t, bqconfig.ResolveRule(st02, loadedSub.PrecedenceInput(filepath.Join(ws, "team-a", "gen", "q.sql"))).Enabled)
	assert.True(t, bqconfig.ResolveRule(st02, loadedSub.PrecedenceInput(filepath.Join(ws, "team-a", "sub", "gen", "q.sql"))).Enabled)
}
