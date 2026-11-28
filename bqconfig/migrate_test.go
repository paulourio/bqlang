package bqconfig

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMigrateLegacy checks that a migrated file resolves exactly like the
// legacy file for formatting, lint severities and cost.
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

			newDir := filepath.Join(root, "home/new")
			require.NoError(t, os.MkdirAll(newDir, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(newDir, FileName), content, 0o600))

			l := loaderIn(t, root)

			for _, q := range []string{"q.sql", "models/a.sql"} {
				before := resolve(t, l, root, "home/old/"+q)
				after := resolve(t, l, root, "home/new/"+q)

				assert.Equal(t, before.PrintOptions, after.PrintOptions, "%s\n%s", q, content)
				assert.Equal(t, before.Lint.Select, after.Lint.Select)
				assert.InDelta(t, before.LSP.CostWarningThresholdUSD, after.LSP.CostWarningThresholdUSD, 0)
				assert.Equal(t, before.LSP.CostDiagnosticSeverity, after.LSP.CostDiagnosticSeverity)
				assert.InDelta(t, before.LSP.CostPricePerTiBUSD, after.LSP.CostPricePerTiBUSD, 0)
			}

			if name == "lsp and lint" {
				after := resolve(t, l, root, "home/new/q.sql")
				assert.Equal(t, SeverityError, after.Lint.Severity["BQP001"])
				assert.Contains(t, notes, "[lsp] default_project is an editor setting now and was not copied")
				assert.Contains(t, notes, "[lsp] schema_dirs was removed; table metadata comes from the catalog cache")
			}
		})
	}
}
