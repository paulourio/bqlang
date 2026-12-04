package bqconfig

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

// TestMigrateLegacy checks that MigrateLegacy converts legacy .bqfmt.toml
// layouts into valid .bqlang/config.toml files with matching formatting,
// lint severities, cost settings, and migration notes.
func TestMigrateLegacy(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"flat": "keyword_style = \"LOWER_CASE\"\nindentation = 4\n",
		"styles": `default_style = "base"

[[styles]]
name = "base"
[styles.options]
keyword_style = "LOWER_CASE"

[[styles]]
name = "models"
include = "models/*.sql"
[styles.options]
soft_max_cols = 70
`,
		"lsp and lint": `[lsp]
default_project = "p"
schema_dirs = ["./schemas"]
semantic_recheck_after_seconds = 30
require_partition_filter_severity = "error"
cost_warning_threshold_usd = 2.5
cost_diagnostic_severity = "error"
cost_price_per_tib_usd = 5.0

[lint]
select = ["DEFAULT", "AL06"]
`,
	}

	for name, legacy := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := tree(t, map[string]string{"home/old/" + LegacyFileName: legacy})
			content, notes, err := MigrateLegacy(filepath.Join(root, "home/old", LegacyFileName))
			require.NoError(t, err)

			require.NoError(t, writeFolderConfig(filepath.Join(root, "home/new"), content))

			l := loaderIn(t, root)
			qCfg := resolve(t, l, root, "home/new/q.sql")
			mCfg := resolve(t, l, root, "home/new/models/a.sql")

			switch name {
			case "flat":
				assert.Equal(t, formatter.LowerCase, qCfg.PrintOptions.KeywordStyle)
				assert.Equal(t, 4, qCfg.PrintOptions.Indentation)
			case "styles":
				assert.Equal(t, formatter.LowerCase, qCfg.PrintOptions.KeywordStyle)
				wantModel := formatter.DefaultPrintOptions()
				wantModel.SoftMaxColumns = 70
				assert.Equal(t, wantModel, mCfg.PrintOptions, "legacy style stays complete option set after migration")
			case "lsp and lint":
				assert.Equal(t, []string{"DEFAULT", "AL06"}, qCfg.Lint.Select)
				assert.Equal(t, SeverityError, qCfg.Lint.Severity["BQP001"])
				assert.InDelta(t, 2.5, qCfg.LSP.CostWarningThresholdUSD, 0)
				assert.Equal(t, SeverityError, qCfg.LSP.CostDiagnosticSeverity)
				assert.InDelta(t, 5.0, qCfg.LSP.CostPricePerTiBUSD, 0)
				assert.Contains(t, notes, "[lsp] default_project is an editor setting now and was not copied")
				assert.Contains(t, notes, "[lsp] semantic_recheck_after_seconds is an editor setting now and was not copied")
				assert.Contains(t, notes, "[lsp] schema_dirs is an editor setting / CLI --schema-dir flag now and was not copied")
			}
		})
	}
}
