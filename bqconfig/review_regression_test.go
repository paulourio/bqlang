package bqconfig

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

func TestExtendsCacheDepthCycleAndMissingParentInvalidation(t *testing.T) {
	t.Parallel()

	t.Run("cached chain enforces maxExtendsDepth", func(t *testing.T) {
		t.Parallel()

		files := map[string]string{
			"home/c8/.bqlang/config.toml": "[format]\nindentation = 4\n",
		}
		for i := 7; i >= 0; i-- {
			files[fmt.Sprintf("home/c%d/.bqlang/config.toml", i)] = fmt.Sprintf(
				"extends = \"../c%d/.bqlang/config.toml\"\n", i+1,
			)
		}

		root := tree(t, files)
		loader, err := NewLoader("", WithHome(filepath.Join(root, "home")), WithUserConfig(""))
		require.NoError(t, err)

		// Warm cache with c1..c8 (depth 8, valid).
		cfg, err := loader.ConfigFor(filepath.Join(root, "home/c1/q.sql"), false)
		require.NoError(t, err)
		assert.Equal(t, 4, cfg.PrintOptions.Indentation)

		// c0 extends cached c1 -> total depth 9, must fail.
		_, err = loader.ConfigFor(filepath.Join(root, "home/c0/q.sql"), false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "deeper than")

		// c1 itself must remain valid after c0's context-dependent depth error.
		cfg, err = loader.ConfigFor(filepath.Join(root, "home/c1/q.sql"), false)
		require.NoError(t, err)
		assert.Equal(t, 4, cfg.PrintOptions.Indentation)
	})

	t.Run("missing parent creation invalidates cached error", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/child/.bqlang/config.toml": "extends = \"../parent/.bqlang/config.toml\"\n",
		})
		loader, err := NewLoader("", WithHome(filepath.Join(root, "home")), WithUserConfig(""))
		require.NoError(t, err)

		qPath := filepath.Join(root, "home/child/q.sql")
		_, err = loader.ConfigFor(qPath, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "file not found")

		parentCfg := filepath.Join(root, "home/parent/.bqlang/config.toml")
		require.NoError(t, os.MkdirAll(filepath.Dir(parentCfg), 0o755))
		require.NoError(t, os.WriteFile(parentCfg, []byte("[format]\nindentation = 6\n"), 0o600))

		cfg, err := loader.ConfigFor(qPath, false)
		require.NoError(t, err)
		assert.Equal(t, 6, cfg.PrintOptions.Indentation)
	})

	t.Run("context cycle does not poison standalone file", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/a/.bqlang/config.toml": "extends = \"../b/.bqlang/config.toml\"\n",
			"home/b/.bqlang/config.toml": "extends = \"../a/.bqlang/config.toml\"\n",
		})
		loader, err := NewLoader("", WithHome(filepath.Join(root, "home")), WithUserConfig(""))
		require.NoError(t, err)

		_, err = loader.ConfigFor(filepath.Join(root, "home/a/q.sql"), false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "extends cycle")

		// Break the cycle in b; neither a nor b should retain a poisoned cycle error.
		require.NoError(t, os.WriteFile(
			filepath.Join(root, "home/b/.bqlang/config.toml"),
			[]byte("[format]\nindentation = 8\n"),
			0o600,
		))

		cfg, err := loader.ConfigFor(filepath.Join(root, "home/a/q.sql"), false)
		require.NoError(t, err)
		assert.Equal(t, 8, cfg.PrintOptions.Indentation)
	})
}

func TestLoaderCacheBounds(t *testing.T) {
	t.Parallel()

	files := make(map[string]string, 16)
	for i := range 10 {
		files[fmt.Sprintf("home/p%d/.bqlang/config.toml", i)] = fmt.Sprintf("[format]\nindentation = %d\n", i+1)
	}

	root := tree(t, files)
	loader, err := NewLoader("", WithHome(filepath.Join(root, "home")), WithUserConfig(""))
	require.NoError(t, err)
	loader.maxCacheEntries = 4

	// Under limit: 3 distinct dirs/files fit without eviction.
	for i := range 3 {
		cfg, err := loader.ConfigFor(filepath.Join(root, fmt.Sprintf("home/p%d/q.sql", i)), false)
		require.NoError(t, err)
		assert.Equal(t, i+1, cfg.PrintOptions.Indentation)
	}

	loader.mu.Lock()
	assert.LessOrEqual(t, len(loader.dirs), 4)
	assert.LessOrEqual(t, len(loader.files), 4)
	loader.mu.Unlock()

	// Over limit: 10 distinct dirs/files still stay bounded <= maxCacheEntries.
	for i := range 10 {
		cfg, err := loader.ConfigFor(filepath.Join(root, fmt.Sprintf("home/p%d/q.sql", i)), false)
		require.NoError(t, err)
		assert.Equal(t, i+1, cfg.PrintOptions.Indentation)
	}

	loader.mu.Lock()
	assert.LessOrEqual(t, len(loader.dirs), 4)
	assert.LessOrEqual(t, len(loader.files), 4)
	loader.mu.Unlock()
}

func TestWarnAboveCrossUnitOverride(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"home/parent/.bqlang/config.toml": "[cost]\nwarn_above = \"1 TB\"\n",
		"home/usd/.bqlang/config.toml":    "extends = \"../parent/.bqlang/config.toml\"\n[cost]\nwarn_above = \"$5\"\n",
		"home/bytes/.bqlang/config.toml":  "extends = \"../usd/.bqlang/config.toml\"\n[cost]\nwarn_above = \"2 GB\"\n",
	})
	loader, err := NewLoader("", WithHome(filepath.Join(root, "home")), WithUserConfig(""))
	require.NoError(t, err)

	usdCfg, err := loader.ConfigFor(filepath.Join(root, "home/usd/q.sql"), false)
	require.NoError(t, err)
	assert.InDelta(t, 5.0, usdCfg.LSP.CostWarningThresholdUSD, 1e-9)
	assert.Equal(t, int64(0), usdCfg.LSP.CostWarningThresholdBytes)

	bytesCfg, err := loader.ConfigFor(filepath.Join(root, "home/bytes/q.sql"), false)
	require.NoError(t, err)
	assert.Equal(t, int64(2_000_000_000), bytesCfg.LSP.CostWarningThresholdBytes)
	assert.InDelta(t, 0.0, bytesCfg.LSP.CostWarningThresholdUSD, 1e-9)
}

func TestUnsetLabelsDoesNotWipeFolderBillingLabels(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"user.toml":                    "[labels]\nenv = \"dev\"\nowner = \"pat\"\n",
		"home/lib/.bqlang/config.toml": "unset = [\"labels.env\"]\n[billing_labels.prod]\nenv = \"prod\"\n",
	})
	loader, err := NewLoader("", WithHome(filepath.Join(root, "home")), WithUserConfig(filepath.Join(root, "user.toml")))
	require.NoError(t, err)

	cfg, err := loader.ConfigFor(filepath.Join(root, "home/lib/q.sql"), false)
	require.NoError(t, err)

	// Without matching billing project, user's env label is unset.
	plain, _, err := cfg.Labels.For("staging")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"owner": "pat"}, plain)

	// With billing project "prod", folder's [billing_labels.prod].env must survive unset = ["labels.env"].
	prod, _, err := cfg.Labels.For("prod")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"owner": "pat", "env": "prod"}, prod)
}

func TestCheckFileCustomFilenamePositions(t *testing.T) {
	t.Parallel()

	doc := "[format]\nindentation = 2\nkeyword_styl = \"UPPER_CASE\"\n"
	got := CheckFile(filepath.Join(string(filepath.Separator), "work", "base.toml"), []byte(doc))
	require.Len(t, got, 1)
	assert.Equal(t, "format.keyword_styl", got[0].Key)
	assert.Equal(t, 3, got[0].Line)
	assert.Equal(t, 1, got[0].Column)
}

func TestSettingValidateRejectsNil(t *testing.T) {
	t.Parallel()

	s, ok := SettingFor("format.keyword_style")
	require.True(t, ok)
	require.Error(t, s.Validate(nil))
}

func TestFormatStylesDoubleStarInclude(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"home/repo/.bqlang/config.toml": `[format]
indentation = 2

[[format.styles]]
name = "models"
include = "models/**/*.sql"
[format.styles.options]
indentation = 4
`,
	})
	loader, err := NewLoader("", WithHome(filepath.Join(root, "home")), WithUserConfig(""))
	require.NoError(t, err)

	nested, err := loader.OptionsFor(filepath.Join(root, "home/repo/models/a/b/c.sql"), false)
	require.NoError(t, err)
	assert.Equal(t, 4, nested.Indentation)

	other, err := loader.OptionsFor(filepath.Join(root, "home/repo/scripts/q.sql"), false)
	require.NoError(t, err)
	assert.Equal(t, 2, other.Indentation)
}

func TestLoadedConfigClonePreservesRuleSourceKey(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"home/repo/.bqlang/config.toml": "[format]\nindentation = 4\n[lint]\nselect = [\"ALL\"]\n",
	})
	loader, err := NewLoader("", WithHome(filepath.Join(root, "home")), WithUserConfig(""))
	require.NoError(t, err)

	cfg, err := loader.ConfigFor(filepath.Join(root, "home/repo/q.sql"), false)
	require.NoError(t, err)
	require.NotNil(t, cfg.RuleSourceKey())

	cp := cfg.Clone()
	require.NotNil(t, cp)
	assert.Equal(t, cfg.RuleSourceKey(), cp.RuleSourceKey())

	// Mutating cloned PrintOptions does not affect original.
	cp.PrintOptions.Indentation = 8
	assert.Equal(t, 4, cfg.PrintOptions.Indentation)

	// Replacing Lint invalidates RuleSourceKey on both the modified copy and clones of it.
	cp.Lint = DefaultLintOptions()
	assert.Nil(t, cp.RuleSourceKey())
	assert.Nil(t, cp.Clone().RuleSourceKey())

	// Nil receivers return nil.
	assert.Nil(t, (*LoadedConfig)(nil).Clone())
	assert.Nil(t, (*LSPOptions)(nil).Clone())
	assert.Nil(t, (*LintOptions)(nil).Clone())
	assert.Nil(t, (*formatter.PrintOptions)(nil).Clone())
}

func TestREADMEFormatDefaultsMatchDefaultPrintOptions(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "README.md"))
	require.NoError(t, err)

	content := string(raw)
	marker := "Every `[format]` key is a `bqfmt` option"
	idx := strings.Index(content, marker)
	require.Positive(t, idx, "marker not found in README.md")

	rest := content[idx:]
	startFence := strings.Index(rest, "```toml\n")
	require.Positive(t, startFence)
	rest = rest[startFence+len("```toml\n"):]
	endFence := strings.Index(rest, "\n```")
	require.Positive(t, endFence)
	tomlBlock := rest[:endFence]

	var parsed formatter.PrintOptions
	md, err := toml.Decode(tomlBlock, &parsed)
	require.NoError(t, err)
	assert.Empty(t, md.Undecoded(), "README [format] block contains unknown PrintOptions keys")
	assert.Equal(t, *formatter.DefaultPrintOptions(), parsed, "README [format] defaults drifted from formatter.DefaultPrintOptions()")
}
