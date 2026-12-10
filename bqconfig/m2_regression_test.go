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

func TestP2_3ExtendsThroughIntermediateChildDirPreservesSiblingAndDoubleStarGlobs(t *testing.T) {
	t.Parallel()

	cv04 := bqconfig.RuleSpec{Code: "CV04", Slug: "count-star", DefaultEnabled: true, DefaultSeverity: bqconfig.SeverityWarning}
	al01 := bqconfig.RuleSpec{Code: "AL01", Slug: "explicit-table-alias", DefaultEnabled: true, DefaultSeverity: bqconfig.SeverityWarning}

	t.Run("root_base_through_child_configs_dir_to_sibling_team", func(t *testing.T) {
		t.Parallel()

		homeDir := t.TempDir()
		ws := filepath.Join(homeDir, "ws")

		rootBase := filepath.Join(ws, "base.toml")
		strictToml := filepath.Join(ws, "configs", "strict.toml")
		teamACfg := bqconfig.FolderConfigPath(filepath.Join(ws, "team-a"))

		for _, p := range []string{rootBase, strictToml, teamACfg} {
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		}

		rootContent := strings.Join([]string{
			"[lint]",
			`exclude = ["team-a/gen/**", "migrations/**"]`,
			"",
			"[lint.per_file_ignores]",
			`"team-a/gen/**" = ["CV04"]`,
		}, "\n")
		require.NoError(t, os.WriteFile(rootBase, []byte(rootContent), 0o600))
		require.NoError(t, os.WriteFile(strictToml, []byte("extends = \"../base.toml\"\n"), 0o600))
		require.NoError(t, os.WriteFile(teamACfg, []byte("extends = \"../configs/strict.toml\"\n"), 0o600))

		loader, err := bqconfig.NewLoader("", bqconfig.WithHome(homeDir), bqconfig.WithUserConfig(""))
		require.NoError(t, err)

		target := filepath.Join(ws, "team-a", "gen", "q.sql")
		loaded, err := loader.ConfigFor(target, false)
		require.NoError(t, err)

		relTarget := bqconfig.NormalizeMatchPath(loaded.BaseDir, target)
		assert.Contains(t, loaded.Lint.Exclude, "gen/**")
		assert.True(t, bqconfig.MatchGlob("gen/**", relTarget))
		assert.False(t, bqconfig.ResolveRule(cv04, loaded.PrecedenceInput(target)).Enabled)
		assert.True(t, bqconfig.ResolveRule(cv04, loaded.PrecedenceInput(filepath.Join(ws, "team-a", "migrations", "m.sql"))).Enabled)
	})

	t.Run("shared_up_doublestar_via_configs_to_team_a", func(t *testing.T) {
		t.Parallel()

		homeDir := t.TempDir()
		ws := filepath.Join(homeDir, "ws")

		sharedBase := filepath.Join(ws, "shared", "base.toml")
		strictToml := filepath.Join(ws, "configs", "strict.toml")
		teamACfg := bqconfig.FolderConfigPath(filepath.Join(ws, "team-a"))

		for _, p := range []string{sharedBase, strictToml, teamACfg} {
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		}

		sharedContent := strings.Join([]string{
			"[lint]",
			`exclude = ["../**/gen/**"]`,
			"",
			"[lint.per_file_ignores]",
			`"../**/gen/**" = ["AL01"]`,
		}, "\n")
		require.NoError(t, os.WriteFile(sharedBase, []byte(sharedContent), 0o600))
		require.NoError(t, os.WriteFile(strictToml, []byte("extends = \"../shared/base.toml\"\n"), 0o600))
		require.NoError(t, os.WriteFile(teamACfg, []byte("extends = \"../configs/strict.toml\"\n"), 0o600))

		loader, err := bqconfig.NewLoader("", bqconfig.WithHome(homeDir), bqconfig.WithUserConfig(""))
		require.NoError(t, err)

		target := filepath.Join(ws, "team-a", "gen", "q.sql")
		loaded, err := loader.ConfigFor(target, false)
		require.NoError(t, err)

		relTarget := bqconfig.NormalizeMatchPath(loaded.BaseDir, target)
		excluded := false
		for _, pat := range loaded.Lint.Exclude {
			if bqconfig.MatchGlob(pat, relTarget) {
				excluded = true
			}
		}

		assert.True(t, excluded, "expected Exclude=%v to match %q", loaded.Lint.Exclude, relTarget)
		assert.False(t, bqconfig.ResolveRule(al01, loaded.PrecedenceInput(target)).Enabled)
	})

	t.Run("four_level_extends_windows_backslash_globs", func(t *testing.T) {
		t.Parallel()

		homeDir := t.TempDir()
		ws := filepath.Join(homeDir, "ws")

		baseToml := filepath.Join(ws, "shared", "base.toml")
		lvl1Toml := bqconfig.FolderConfigPath(filepath.Join(ws, "team-a"))
		lvl2Toml := bqconfig.FolderConfigPath(filepath.Join(ws, "team-a", "sub"))
		lvl3Toml := bqconfig.FolderConfigPath(filepath.Join(ws, "team-a", "sub", "leaf"))

		for _, p := range []string{baseToml, lvl1Toml, lvl2Toml, lvl3Toml} {
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		}

		require.NoError(t, os.WriteFile(baseToml, []byte("[lint]\nexclude = ['..\\team-b\\gen\\**', 'gen\\**']\n"), 0o600))
		require.NoError(t, os.WriteFile(lvl1Toml, []byte("extends = \"../shared/base.toml\"\n"), 0o600))
		require.NoError(t, os.WriteFile(lvl2Toml, []byte("extends = \"../.bqlang/config.toml\"\n"), 0o600))
		require.NoError(t, os.WriteFile(lvl3Toml, []byte("extends = \"../.bqlang/config.toml\"\n"), 0o600))

		loader, err := bqconfig.NewLoader("", bqconfig.WithHome(homeDir), bqconfig.WithUserConfig(""))
		require.NoError(t, err)

		loaded, err := loader.ConfigFor(filepath.Join(ws, "team-a", "sub", "leaf", "q.sql"), false)
		require.NoError(t, err)
		assert.Contains(t, loaded.Lint.Exclude, "../../../team-b/gen/**")
		assert.Contains(t, loaded.Lint.Exclude, "../../../shared/gen/**")
	})

	t.Run("intermediate_unset_removes_inherited_globs_for_descendants", func(t *testing.T) {
		t.Parallel()

		homeDir := t.TempDir()
		ws := filepath.Join(homeDir, "ws")

		rootBase := filepath.Join(ws, "base.toml")
		midCfg := bqconfig.FolderConfigPath(filepath.Join(ws, "team-a"))
		subCfg := bqconfig.FolderConfigPath(filepath.Join(ws, "team-a", "sub"))

		for _, p := range []string{rootBase, midCfg, subCfg} {
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		}

		require.NoError(t, os.WriteFile(rootBase, []byte("[lint.per_file_ignores]\n\"team-a/sub/q.sql\" = [\"CV04\"]\n"), 0o600))
		require.NoError(t, os.WriteFile(midCfg, []byte("extends = \"../base.toml\"\nunset = ['lint.per_file_ignores.\"sub/q.sql\"']\n"), 0o600))
		require.NoError(t, os.WriteFile(subCfg, []byte("extends = \"../.bqlang/config.toml\"\n"), 0o600))

		loader, err := bqconfig.NewLoader("", bqconfig.WithHome(homeDir), bqconfig.WithUserConfig(""))
		require.NoError(t, err)

		target := filepath.Join(ws, "team-a", "sub", "q.sql")
		loaded, err := loader.ConfigFor(target, false)
		require.NoError(t, err)
		assert.Empty(t, loaded.Lint.PerFileIgnores)
		assert.True(t, bqconfig.ResolveRule(cv04, loaded.PrecedenceInput(target)).Enabled)
	})
}
