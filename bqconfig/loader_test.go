package bqconfig

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/fsbound"
)

// tree writes files under a fresh root and returns the root. Keys are slash
// paths relative to root.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()

	root := t.TempDir()

	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	}

	return root
}

// writeFolderConfig writes dir/.bqlang/config.toml, creating .bqlang.
func writeFolderConfig(dir string, content []byte) error {
	if err := os.MkdirAll(filepath.Join(dir, DirName), 0o750); err != nil {
		return err
	}

	return os.WriteFile(FolderConfigPath(dir), content, 0o600)
}

// loaderIn returns a loader whose home is root/home and whose user file is
// root/user.toml (which may not exist).
func loaderIn(t *testing.T, root string) *Loader {
	t.Helper()

	l, err := NewLoader("", WithHome(filepath.Join(root, "home")), WithUserConfig(filepath.Join(root, "user.toml")))
	require.NoError(t, err)

	return l
}

func resolve(t *testing.T, l *Loader, root, rel string) *LoadedConfig {
	t.Helper()

	cfg, err := l.ConfigFor(filepath.Join(root, filepath.FromSlash(rel)), false)
	require.NoError(t, err)

	return cfg
}

func TestDiscovery(t *testing.T) {
	t.Parallel()

	t.Run("nearest file decides and nothing above it is merged", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/lib/.bqlang/config.toml":    "[format]\nkeyword_style = \"LOWER_CASE\"\nindentation = 4\n",
			"home/lib/wb/.bqlang/config.toml": "[format]\nsoft_max_cols = 80\n",
			"home/lib/wb/q.sql":               "",
		})
		cfg := resolve(t, loaderIn(t, root), root, "home/lib/wb/q.sql")

		assert.Equal(t, FolderConfigPath(filepath.Join(root, "home/lib/wb")), cfg.ConfigPath)
		assert.Equal(t, 80, cfg.PrintOptions.SoftMaxColumns)
		assert.Equal(t, formatter.DefaultPrintOptions().KeywordStyle, cfg.PrintOptions.KeywordStyle, "no merge without extends")
		assert.Equal(t, formatter.DefaultPrintOptions().Indentation, cfg.PrintOptions.Indentation)
	})

	t.Run("walk stops below home", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/.bqlang/config.toml": "[format]\nindentation = 8\n",
			"home/lib/q.sql":           "",
		})
		cfg := resolve(t, loaderIn(t, root), root, "home/lib/q.sql")

		assert.Empty(t, cfg.ConfigPath, "a .bqlang folder directly in home is not a folder file")
		assert.Equal(t, formatter.DefaultPrintOptions().Indentation, cfg.PrintOptions.Indentation)
	})

	t.Run("a directory that does not exist resolves from its nearest ancestor", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{"home/lib/.bqlang/config.toml": "[format]\nindentation = 6\n"})
		cfg := resolve(t, loaderIn(t, root), root, "home/lib/new/deeper/q.sql")

		assert.Equal(t, 6, cfg.PrintOptions.Indentation)
	})

	t.Run("legacy .bqfmt.toml is ignored at runtime", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/only-legacy/" + LegacyFileName: "indentation = 6\n",
			"home/both/.bqlang/config.toml":      "[format]\nindentation = 4\n",
			"home/both/" + LegacyFileName:        "indentation = 6\n",
		})
		l := loaderIn(t, root)

		ignored := resolve(t, l, root, "home/only-legacy/q.sql")
		assert.Empty(t, ignored.ConfigPath)
		assert.Equal(t, formatter.DefaultPrintOptions().Indentation, ignored.PrintOptions.Indentation)

		both := resolve(t, l, root, "home/both/q.sql")
		assert.Equal(t, 4, both.PrintOptions.Indentation)
	})

	t.Run("files owned by another user are skipped with a warning", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/lib/.bqlang/config.toml":    "[format]\nindentation = 6\n",
			"home/lib/wb/.bqlang/config.toml": "[format]\nindentation = 3\n",
		})
		l := loaderIn(t, root)
		l.uid = os.Getuid() + 1 // every file now looks foreign

		cfg := resolve(t, l, root, "home/lib/wb/q.sql")

		assert.Empty(t, cfg.ConfigPath)
		require.NotEmpty(t, cfg.Warnings)
		assert.Contains(t, cfg.Warnings[0], "owned by another user")
	})

	t.Run("explicit config replaces discovery", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/lib/.bqlang/config.toml": "[format]\nindentation = 6\n",
			"custom.toml":                  "[format]\nindentation = 3\n",
		})
		l, err := NewLoader(filepath.Join(root, "custom.toml"), WithHome(filepath.Join(root, "home")), WithUserConfig(""))
		require.NoError(t, err)

		cfg := resolve(t, l, root, "home/lib/q.sql")
		assert.Equal(t, 3, cfg.PrintOptions.Indentation)
	})
}

func TestUserFile(t *testing.T) {
	t.Parallel()

	user := `
[format]
indentation = 8

[cost]
max_bytes_billed = "100 GB"

[labels]
owner = "pat"

[ui.editor]
font_size = 14
`

	t.Run("user file decides when no folder file exists", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{"user.toml": user})
		cfg := resolve(t, loaderIn(t, root), root, "home/lib/q.sql")

		assert.Equal(t, 8, cfg.PrintOptions.Indentation)
		assert.Equal(t, filepath.Join(root, "user.toml"), cfg.ConfigPath)
		assert.Equal(t, map[string]any{"font_size": int64(14)}, cfg.UI["editor"])
	})

	t.Run("a folder file shuts out the user file's SQL sections but not labels, limit or ui", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"user.toml":                    user,
			"home/lib/.bqlang/config.toml": "[format]\nsoft_max_cols = 90\n[cost]\nmax_bytes_billed = \"500 GB\"\n[labels]\nteam = \"growth\"\n",
		})
		cfg := resolve(t, loaderIn(t, root), root, "home/lib/q.sql")

		assert.Equal(t, formatter.DefaultPrintOptions().Indentation, cfg.PrintOptions.Indentation)
		assert.Equal(t, 90, cfg.PrintOptions.SoftMaxColumns)
		assert.Equal(t, int64(100e9), cfg.MaxBytesBilled, "a folder file cannot raise the user's limit")
		assert.NotNil(t, cfg.UI)

		labels, _, err := cfg.Labels.For("any")
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"owner": "pat", "team": "growth"}, labels)
	})

	t.Run("[ui] in a folder file is ignored with a warning", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{"home/lib/.bqlang/config.toml": "[ui]\ntheme = \"x\"\n"})
		cfg := resolve(t, loaderIn(t, root), root, "home/lib/q.sql")

		assert.Nil(t, cfg.UI)
		require.Len(t, cfg.Warnings, 1)
		assert.Contains(t, cfg.Warnings[0], "[ui] applies only in your user file")
	})
}

func TestExtends(t *testing.T) {
	t.Parallel()

	t.Run("tables merge key by key and arrays replace", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/lib/.bqlang/config.toml":    "[format]\nkeyword_style = \"LOWER_CASE\"\nindentation = 4\n[lint]\nselect = [\"DEFAULT\", \"AL06\"]\n",
			"home/lib/wb/.bqlang/config.toml": "extends = \"..\"\n[format]\nindentation = 2\n[lint]\nselect = [\"BQP001\"]\n",
		})
		cfg := resolve(t, loaderIn(t, root), root, "home/lib/wb/q.sql")

		assert.Equal(t, formatter.LowerCase, cfg.PrintOptions.KeywordStyle)
		assert.Equal(t, 2, cfg.PrintOptions.Indentation)
		assert.Equal(t, []string{"BQP001"}, cfg.Lint.Select)
	})

	t.Run("cycle", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/a/.bqlang/config.toml": "extends = \"../b\"\n",
			"home/b/.bqlang/config.toml": "extends = \"../a\"\n",
		})
		_, err := loaderIn(t, root).ConfigFor(filepath.Join(root, "home/a/q.sql"), false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "extends cycle")
	})

	t.Run("chain deeper than eight files", func(t *testing.T) {
		t.Parallel()

		files := map[string]string{}
		for i := range 9 {
			content := ""
			if i < 8 {
				content = fmt.Sprintf("extends = \"../f%d\"\n", i+1)
			}

			files[fmt.Sprintf("home/f%d/.bqlang/config.toml", i)] = content
		}

		root := tree(t, files)
		_, err := loaderIn(t, root).ConfigFor(filepath.Join(root, "home/f0/q.sql"), false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "deeper than 8")
	})

	t.Run("missing target", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{"home/a/.bqlang/config.toml": "extends = \"../nope.toml\"\n"})
		_, err := loaderIn(t, root).ConfigFor(filepath.Join(root, "home/a/q.sql"), false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "file not found")
	})
}

func TestUnset(t *testing.T) {
	t.Parallel()

	t.Run("an inherited format key returns to the default", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/lib/.bqlang/config.toml":    "[format]\nsoft_max_cols = 100\nindentation = 4\n",
			"home/lib/wb/.bqlang/config.toml": "extends = \"..\"\nunset = [\"format.soft_max_cols\"]\n",
		})
		cfg := resolve(t, loaderIn(t, root), root, "home/lib/wb/q.sql")

		assert.Equal(t, formatter.DefaultPrintOptions().SoftMaxColumns, cfg.PrintOptions.SoftMaxColumns)
		assert.Equal(t, 4, cfg.PrintOptions.Indentation)
	})

	t.Run("a file can unset a key and set it again", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"user.toml":                    "[labels]\nenv = \"dev\"\n",
			"home/lib/.bqlang/config.toml": "unset = [\"labels.env\"]\n[labels]\nenv = \"analysis\"\n",
		})
		labels, _, err := resolve(t, loaderIn(t, root), root, "home/lib/q.sql").Labels.For("p")

		require.NoError(t, err)
		assert.Equal(t, map[string]string{"env": "analysis"}, labels)
	})

	t.Run("labels and billing labels from the user file", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"user.toml":                    "[labels]\nclient = \"bqui\"\nenv = \"plain\"\n[billing_labels.prod]\nenv = \"prod\"\ncost_center = \"cc-1\"\n",
			"home/lib/.bqlang/config.toml": "unset = [\"labels.client\", \"billing_labels.prod.env\"]\n",
		})
		labels, _, err := resolve(t, loaderIn(t, root), root, "home/lib/q.sql").Labels.For("prod")

		require.NoError(t, err)
		assert.Equal(t, map[string]string{"env": "plain", "cost_center": "cc-1"}, labels,
			"removing a billing label reveals the user's plain label")
	})

	t.Run("unknown path is an error", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{"home/lib/.bqlang/config.toml": "unset = [\"format.soft_max_col\"]\n"})
		_, err := loaderIn(t, root).ConfigFor(filepath.Join(root, "home/lib/q.sql"), false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown format option")
	})

	t.Run("the user's limit survives an unset", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"user.toml":                       "[cost]\nmax_bytes_billed = \"10 GB\"\n",
			"home/lib/.bqlang/config.toml":    "[cost]\nmax_bytes_billed = \"5 GB\"\n",
			"home/lib/wb/.bqlang/config.toml": "extends = \"..\"\nunset = [\"cost.max_bytes_billed\"]\n",
		})
		cfg := resolve(t, loaderIn(t, root), root, "home/lib/wb/q.sql")

		assert.Equal(t, int64(10e9), cfg.MaxBytesBilled)
	})
}

func TestLabels(t *testing.T) {
	t.Parallel()

	t.Run("specific level wins in the documented order", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"user.toml":                     "[labels]\nowner = \"pat\"\nclient = \"bqui\"\n[billing_labels.acme-prod]\ncost_center = \"cc-1234\"\nenv = \"prod\"\n",
			"home/work/.bqlang/config.toml": "[labels]\nteam = \"growth\"\nanalysis = \"{folder}\"\nenv = \"analysis\"\n",
		})
		cfg := resolve(t, loaderIn(t, root), root, "home/work/Q4 Forecast/Revenue (draft).sql")

		labels, sources, err := cfg.Labels.For("acme-prod")
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"owner": "pat", "client": "bqui", "cost_center": "cc-1234",
			"env": "analysis", "team": "growth", "analysis": "q4_forecast",
		}, labels)

		var env LabelSource
		for _, s := range sources {
			if s.Key == "env" {
				env = s
			}
		}

		assert.Equal(t, FolderConfigPath(filepath.Join(root, "home/work")), env.From)
		assert.Contains(t, env.Replaced, "prod")

		dev, _, err := cfg.Labels.For("acme-dev")
		require.NoError(t, err)
		assert.NotContains(t, dev, "cost_center")
	})

	t.Run("file placeholder is sanitized", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{"home/w/.bqlang/config.toml": "[labels]\nquery = \"{file}\"\n"})
		labels, _, err := resolve(t, loaderIn(t, root), root, "home/w/Revenue (Draft).sql").Labels.For("p")

		require.NoError(t, err)
		assert.Equal(t, "revenue__draft_", labels["query"])
	})

	t.Run("invalid key", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{"home/w/.bqlang/config.toml": "[labels]\nCost-Center = \"x\"\n"})
		_, err := loaderIn(t, root).ConfigFor(filepath.Join(root, "home/w/q.sql"), false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "lowercase")
	})

	t.Run("unknown placeholder", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{"home/w/.bqlang/config.toml": "[labels]\nx = \"{user}\"\n"})
		_, err := loaderIn(t, root).ConfigFor(filepath.Join(root, "home/w/q.sql"), false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown placeholder")
	})

	t.Run("more than 64 labels", func(t *testing.T) {
		t.Parallel()

		var b strings.Builder
		b.WriteString("[labels]\n")

		for i := range 65 {
			fmt.Fprintf(&b, "k%d = \"v\"\n", i)
		}

		root := tree(t, map[string]string{"home/w/.bqlang/config.toml": b.String()})
		_, _, err := resolve(t, loaderIn(t, root), root, "home/w/q.sql").Labels.For("p")

		require.ErrorIs(t, err, ErrTooManyLabels)
	})
}

func TestCost(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"home/a/.bqlang/config.toml": "[cost]\nwarn_above = \"$5\"\nseverity = \"error\"\nprice_per_tib = 5.0\n",
		"home/b/.bqlang/config.toml": "[cost]\nwarn_above = \"1.5 TiB\"\n",
		"home/c/.bqlang/config.toml": "[cost]\nwarn_above = \"lots\"\n",
	})
	l := loaderIn(t, root)

	a := resolve(t, l, root, "home/a/q.sql")
	assert.InDelta(t, 5.0, a.LSP.CostWarningThresholdUSD, 0)
	assert.Equal(t, SeverityError, a.LSP.CostDiagnosticSeverity)
	assert.InDelta(t, 5.0, a.LSP.CostPricePerTiBUSD, 0)

	b := resolve(t, l, root, "home/b/q.sql")
	assert.Equal(t, int64(1.5*(1<<40)), b.LSP.CostWarningThresholdBytes)

	_, err := l.ConfigFor(filepath.Join(root, "home/c/q.sql"), false)
	require.Error(t, err)
}

func TestSchemaStrictness(t *testing.T) {
	t.Parallel()

	for name, content := range map[string]string{
		"misspelled section":       "[fromat]\nindentation = 2\n",
		"unknown format key":       "[format]\nindentaton = 2\n",
		"unknown style option":     "[[format.styles]]\nname = \"x\"\n[format.styles.options]\nindentaton = 2\n",
		"legacy [lsp] in new file": "[lsp]\ndefault_project = \"p\"\n",
		"legacy flat option":       "[format]\nindentation = 2\n[options]\nindentation = 2\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := tree(t, map[string]string{"home/w/.bqlang/config.toml": content})
			_, err := loaderIn(t, root).ConfigFor(filepath.Join(root, "home/w/q.sql"), false)

			require.Error(t, err)
		})
	}

	t.Run("format styles overlay the base", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/w/.bqlang/config.toml": "[format]\nkeyword_style = \"LOWER_CASE\"\n[[format.styles]]\nname = \"dbt\"\ninclude = \"models/*.sql\"\n[format.styles.options]\nindentation = 4\n",
		})
		l := loaderIn(t, root)

		dbt := resolve(t, l, root, "home/w/models/a.sql")
		assert.Equal(t, 4, dbt.PrintOptions.Indentation)
		assert.Equal(t, formatter.LowerCase, dbt.PrintOptions.KeywordStyle)

		other := resolve(t, l, root, "home/w/b.sql")
		assert.Equal(t, formatter.DefaultPrintOptions().Indentation, other.PrintOptions.Indentation)
	})
}

// TestFormatFixtureEquivalence checks that every formatter fixture's options
// give the same PrintOptions when loaded through a config.toml [format] table
// or converted via MigrateLegacy from legacy flat / [print_options] layouts.
func TestLegacyEquivalence(t *testing.T) {
	t.Parallel()

	fixtures, err := filepath.Glob(filepath.Join("..", "formatter", "testdata", "*.toml"))
	require.NoError(t, err)
	require.NotEmpty(t, fixtures)

	for _, fixture := range fixtures {
		t.Run(filepath.Base(fixture), func(t *testing.T) {
			t.Parallel()

			var doc struct {
				Setup struct {
					PrintOptions map[string]any `toml:"print_options"`
				} `toml:"setup"`
			}

			_, err := toml.DecodeFile(fixture, &doc)
			require.NoError(t, err)

			var body bytes.Buffer
			require.NoError(t, toml.NewEncoder(&body).Encode(doc.Setup.PrintOptions))

			want := formatter.DefaultPrintOptions()
			_, err = toml.Decode(body.String(), want)
			require.NoError(t, err)

			// Direct .bqlang/config.toml [format] table.
			root := tree(t, map[string]string{
				"home/new/" + DirName + "/" + FileName: "[format]\n" + body.String(),
			})
			got := resolve(t, loaderIn(t, root), root, "home/new/q.sql")
			assert.Equal(t, want, got.PrintOptions, "config.toml")

			// Legacy layouts converted via MigrateLegacy yield identical PrintOptions.
			for name, legacyContent := range map[string]string{
				"flat":          body.String(),
				"print_options": "[print_options]\n" + body.String(),
			} {
				migRoot := tree(t, map[string]string{
					"home/old/" + LegacyFileName: legacyContent,
				})
				migrated, _, migErr := MigrateLegacy(filepath.Join(migRoot, "home/old", LegacyFileName))
				require.NoError(t, migErr, name)
				require.NoError(t, writeFolderConfig(filepath.Join(migRoot, "home/mig"), migrated))
				gotMig := resolve(t, loaderIn(t, migRoot), migRoot, "home/mig/q.sql")
				assert.Equal(t, want, gotMig.PrintOptions, name)
			}
		})
	}
}

func TestCacheValidation(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (string, string, *Loader) {
		t.Helper()

		root := tree(t, map[string]string{"home/w/.bqlang/config.toml": "[format]\nindentation = 4\n"})
		cfgPath := FolderConfigPath(filepath.Join(root, "home/w"))
		l := loaderIn(t, root)
		assert.Equal(t, 4, resolve(t, l, root, "home/w/q.sql").PrintOptions.Indentation)

		return root, cfgPath, l
	}

	indentation := func(t *testing.T, l *Loader, root string) int {
		t.Helper()

		return resolve(t, l, root, "home/w/q.sql").PrintOptions.Indentation
	}

	t.Run("in-place edit with the same size and mtime is caught while racy", func(t *testing.T) {
		t.Parallel()

		root, cfgPath, l := setup(t)
		info, err := os.Stat(cfgPath)
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(cfgPath, []byte("[format]\nindentation = 6\n"), 0o600))
		require.NoError(t, os.Chtimes(cfgPath, info.ModTime(), info.ModTime()))

		assert.Equal(t, 6, indentation(t, l, root))
	})

	t.Run("save by rename", func(t *testing.T) {
		t.Parallel()

		root, cfgPath, l := setup(t)
		tmp := cfgPath + ".tmp"
		require.NoError(t, os.WriteFile(tmp, []byte("[format]\nindentation = 3\n"), 0o600))
		require.NoError(t, os.Rename(tmp, cfgPath))

		assert.Equal(t, 3, indentation(t, l, root))
	})

	t.Run("older copy restored with its old mtime", func(t *testing.T) {
		t.Parallel()

		root, cfgPath, l := setup(t)
		old := time.Now().Add(-48 * time.Hour)
		require.NoError(t, os.WriteFile(cfgPath, []byte("[format]\nindentation = 5\n"), 0o600))
		require.NoError(t, os.Chtimes(cfgPath, old, old))

		assert.Equal(t, 5, indentation(t, l, root))
	})

	t.Run("new file in a visited directory", func(t *testing.T) {
		t.Parallel()

		root, _, l := setup(t)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "home/w/sub"), 0o750))
		assert.Equal(t, 4, resolve(t, l, root, "home/w/sub/q.sql").PrintOptions.Indentation)

		require.NoError(t, writeFolderConfig(filepath.Join(root, "home/w/sub"), []byte("[format]\nindentation = 7\n")))
		assert.Equal(t, 7, resolve(t, l, root, "home/w/sub/q.sql").PrintOptions.Indentation)
	})

	t.Run("deletion", func(t *testing.T) {
		t.Parallel()

		root, cfgPath, l := setup(t)
		require.NoError(t, os.Remove(cfgPath))

		assert.Equal(t, formatter.DefaultPrintOptions().Indentation, indentation(t, l, root))
	})

	t.Run("a parent edit invalidates the child chain", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/w/.bqlang/config.toml":   "[format]\nindentation = 4\n",
			"home/w/x/.bqlang/config.toml": "extends = \"..\"\n",
		})
		l := loaderIn(t, root)
		assert.Equal(t, 4, resolve(t, l, root, "home/w/x/q.sql").PrintOptions.Indentation)

		require.NoError(t, os.WriteFile(FolderConfigPath(filepath.Join(root, "home/w")), []byte("[format]\nindentation = 9\n"), 0o600))
		assert.Equal(t, 9, resolve(t, l, root, "home/w/x/q.sql").PrintOptions.Indentation)
	})

	t.Run("unchanged files are served from cache", func(t *testing.T) {
		t.Parallel()

		root, cfgPath, l := setup(t)
		old := time.Now().Add(-time.Hour)
		require.NoError(t, os.Chtimes(cfgPath, old, old))
		indentation(t, l, root) // re-parse after the touch; now outside the racy window

		before := l.files[cfgPath]
		indentation(t, l, root)
		assert.Same(t, before, l.files[cfgPath])
	})
}

func TestHomeBoundaryIgnoresCaseWhereVolumesDo(t *testing.T) {
	t.Parallel()

	if !caseFoldPaths {
		t.Skip("case-sensitive paths on this platform")
	}

	root := tree(t, map[string]string{
		"home/.bqlang/config.toml": "[format]\nindentation = 8\n",
		"home/lib/q.sql":           "",
	})
	l, err := NewLoader("", WithHome(filepath.Join(root, "home")), WithUserConfig(""))
	require.NoError(t, err)

	// Monaco's LSP client lowercases document URIs.
	lower := strings.ToLower(filepath.Join(root, "home/lib/q.sql"))
	cfg, err := l.ConfigFor(lower, false)
	require.NoError(t, err)
	assert.Empty(t, cfg.ConfigPath, "the walk still stops below home")
}

func TestSamePath(t *testing.T) {
	t.Parallel()

	assert.True(t, samePath("/a/b", "/a/b"))
	assert.Equal(t, caseFoldPaths, samePath("/Users/x", "/users/x"))
	assert.True(t, within("/a/b/c", "/a/b"))
	assert.False(t, within("/a/bc", "/a/b"))
	assert.Equal(t, caseFoldPaths, within("/users/x/lib", "/Users/x"))
}

func TestUserConfigPath(t *testing.T) {
	t.Parallel()

	l, err := NewLoader("", WithUserConfig("/x/bqlang/config.toml"))
	require.NoError(t, err)
	assert.Equal(t, "/x/bqlang/config.toml", l.UserConfigPath())

	off, err := NewLoader("", WithUserConfig(""))
	require.NoError(t, err)
	assert.Empty(t, off.UserConfigPath())
}

func TestOversizedConfigIsRefused(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"home/lib/.bqlang/config.toml": "[format]\nindentation = 4\n",
		"home/lib/q.sql":               "",
	})
	require.NoError(t, os.Truncate(filepath.Join(root, "home/lib/.bqlang/config.toml"), MaxFileBytes+1))

	_, err := loaderIn(t, root).ConfigFor(filepath.Join(root, "home/lib/q.sql"), false)
	require.ErrorIs(t, err, fsbound.ErrTooLarge)
}

func TestFolderLayout(t *testing.T) {
	t.Parallel()

	t.Run("a .bqlang folder without config.toml does not stop the walk", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/lib/.bqlang/config.toml":                 "[format]\nindentation = 6\n",
			"home/lib/wb/.bqlang/snippets/a.code-snippets": "{}",
		})
		cfg := resolve(t, loaderIn(t, root), root, "home/lib/wb/q.sql")
		assert.Equal(t, 6, cfg.PrintOptions.Indentation)
		assert.Equal(t, filepath.Join(root, "home/lib"), cfg.BaseDir)
	})

	t.Run("config.toml added inside an existing .bqlang folder is found", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/lib/.bqlang/config.toml":                 "[format]\nindentation = 6\n",
			"home/lib/wb/.bqlang/snippets/a.code-snippets": "{}",
		})
		l := loaderIn(t, root)
		assert.Equal(t, 6, resolve(t, l, root, "home/lib/wb/q.sql").PrintOptions.Indentation)

		require.NoError(t, writeFolderConfig(filepath.Join(root, "home/lib/wb"), []byte("[format]\nindentation = 3\n")))
		assert.Equal(t, 3, resolve(t, l, root, "home/lib/wb/q.sql").PrintOptions.Indentation)
	})

	t.Run("extends names a folder or its .bqlang folder", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/shared/.bqlang/config.toml": "[format]\nindentation = 5\n",
			"home/a/.bqlang/config.toml":      "extends = \"../shared\"\n",
			"home/b/.bqlang/config.toml":      "extends = \"../shared/.bqlang\"\n",
			"home/c/.bqlang/config.toml":      "extends = \"../shared/.bqlang/config.toml\"\n",
		})
		l := loaderIn(t, root)

		for _, dir := range []string{"a", "b", "c"} {
			assert.Equal(t, 5, resolve(t, l, root, "home/"+dir+"/q.sql").PrintOptions.Indentation, dir)
		}
	})

	t.Run("extends of a folder without configuration names the missing file", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/empty/q.sql":           "",
			"home/a/.bqlang/config.toml": "extends = \"../empty\"\n",
		})
		_, err := loaderIn(t, root).ConfigFor(filepath.Join(root, "home/a/q.sql"), false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), FolderConfigPath(filepath.Join(root, "home/empty")))
	})

	t.Run("a folder file coexists with an ignored legacy file", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/w/.bqlang/config.toml": "[format]\nindentation = 4\n",
			"home/w/" + LegacyFileName:   "indentation = 8\n",
		})
		cfg, err := loaderIn(t, root).ConfigFor(filepath.Join(root, "home/w/q.sql"), false)
		require.NoError(t, err)
		assert.Equal(t, 4, cfg.PrintOptions.Indentation)
	})

	t.Run("folder config paths", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, filepath.Join("/r", ".bqlang", "config.toml"), FolderConfigPath("/r"))
		assert.True(t, IsFolderConfigPath("/r/.bqlang/config.toml"))
		assert.False(t, IsFolderConfigPath("/home/u/.config/bqlang/config.toml"))
		assert.False(t, IsFolderConfigPath("/r/config.toml"))
	})

	t.Run("FormatIndentationDefined tracks explicit indentation across base, unset, and styles", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"home/none/q.sql":                       "",
			"home/no_indent/.bqlang/config.toml":    "[format]\nkeyword_style = \"LOWER_CASE\"\n",
			"home/with_indent/.bqlang/config.toml":  "[format]\nindentation = 4\n",
			"home/unset_indent/.bqlang/config.toml": "extends = \"../with_indent\"\nunset = [\"format.indentation\"]\n",
			"home/styled/.bqlang/config.toml":       "[[format.styles]]\nname = \"m\"\ninclude = \"models/*.sql\"\n[format.styles.options]\nindentation = 3\n",
		})
		l := loaderIn(t, root)

		noneCfg, err := l.ConfigFor(filepath.Join(root, "home/none/q.sql"), false)
		require.NoError(t, err)
		assert.False(t, noneCfg.FormatIndentationDefined)

		noIndentCfg, err := l.ConfigFor(filepath.Join(root, "home/no_indent/q.sql"), false)
		require.NoError(t, err)
		assert.False(t, noIndentCfg.FormatIndentationDefined)

		withIndentCfg, err := l.ConfigFor(filepath.Join(root, "home/with_indent/q.sql"), false)
		require.NoError(t, err)
		assert.True(t, withIndentCfg.FormatIndentationDefined)

		unsetCfg, err := l.ConfigFor(filepath.Join(root, "home/unset_indent/q.sql"), false)
		require.NoError(t, err)
		assert.False(t, unsetCfg.FormatIndentationDefined)

		styledMatch, err := l.ConfigFor(filepath.Join(root, "home/styled/models/q.sql"), false)
		require.NoError(t, err)
		assert.True(t, styledMatch.FormatIndentationDefined)

		styledMiss, err := l.ConfigFor(filepath.Join(root, "home/styled/other.sql"), false)
		require.NoError(t, err)
		assert.False(t, styledMiss.FormatIndentationDefined)
	})
}
