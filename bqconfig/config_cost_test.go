package bqconfig_test

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestDefaultCostLSPOptions(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	require.NoError(t, opts.Validate())
	assert.True(t, opts.CostEstimationEnabled)
	assert.True(t, opts.CostCodeLensEnabled)
	assert.True(t, opts.CostStatusBarEnabled)
	assert.True(t, opts.CostHoverEnabled)
	assert.Equal(t, bqconfig.SeverityWarning, opts.CostDiagnosticSeverity)
	assert.Equal(t, int64(0), opts.CostWarningThresholdBytes)
	assert.InDelta(t, 0.0, opts.CostWarningThresholdUSD, 1e-9)
	assert.InDelta(t, 6.25, opts.CostPricePerTiBUSD, 1e-9)
	assert.Equal(t, 800, opts.CostDryRunDebounceMs)
}

func TestCostLSPOptionsTOMLDecodeAndMerge(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfgPath := bqconfig.FolderConfigPath(dir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
	content := `
[cost]
severity = "error"
warn_above = "$2.5"
price_per_tib = 7.5
`
	require.NoError(t, os.WriteFile(cfgPath, []byte(content), 0o600))

	loader, err := bqconfig.NewLoader(cfgPath, bqconfig.WithUserConfig(""))
	require.NoError(t, err)

	loaded, err := loader.ConfigFor(filepath.Join(dir, "query.sql"), false)
	require.NoError(t, err)

	assert.Equal(t, bqconfig.SeverityError, loaded.LSP.CostDiagnosticSeverity)
	assert.Equal(t, int64(0), loaded.LSP.CostWarningThresholdBytes)
	assert.InDelta(t, 2.5, loaded.LSP.CostWarningThresholdUSD, 1e-9)
	assert.InDelta(t, 7.5, loaded.LSP.CostPricePerTiBUSD, 1e-9)

	assert.True(t, loaded.LSPDefined.CostDiagnosticSeverity)
	assert.True(t, loaded.LSPDefined.CostWarningThresholdBytes)
	assert.True(t, loaded.LSPDefined.CostWarningThresholdUSD)
	assert.True(t, loaded.LSPDefined.CostPricePerTiBUSD)

	// Client sets cost_codelens_enabled = true and cost_price_per_tib_usd = 9.0,
	// while file only defines cost_codelens_enabled = false: file wins on codelens, client wins on price.
	clientOpts := bqconfig.DefaultLSPOptions()
	clientOpts.CostCodeLensEnabled = true
	clientOpts.CostPricePerTiBUSD = 9.0
	clientDef := bqconfig.LSPDefinedFields{
		CostCodeLensEnabled: true,
		CostPricePerTiBUSD:  true,
	}

	filePartial := bqconfig.DefaultLSPOptions()
	filePartial.CostCodeLensEnabled = false
	filePartialDef := bqconfig.LSPDefinedFields{
		CostCodeLensEnabled: true,
	}

	merged := bqconfig.MergeLSPOptions(filePartial, filePartialDef, clientOpts, clientDef)
	assert.False(t, merged.CostCodeLensEnabled)
	assert.InDelta(t, 9.0, merged.CostPricePerTiBUSD, 1e-9)
}

func TestCostLSPOptionsValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		mutate func(*bqconfig.LSPOptions)
	}{
		{
			name:   "invalid cost severity",
			mutate: func(o *bqconfig.LSPOptions) { o.CostDiagnosticSeverity = "fatal" },
		},
		{
			name:   "negative threshold bytes",
			mutate: func(o *bqconfig.LSPOptions) { o.CostWarningThresholdBytes = -1 },
		},
		{
			name:   "negative threshold usd",
			mutate: func(o *bqconfig.LSPOptions) { o.CostWarningThresholdUSD = -0.1 },
		},
		{
			name:   "nan threshold usd",
			mutate: func(o *bqconfig.LSPOptions) { o.CostWarningThresholdUSD = math.NaN() },
		},
		{
			name:   "inf threshold usd",
			mutate: func(o *bqconfig.LSPOptions) { o.CostWarningThresholdUSD = math.Inf(1) },
		},
		{
			name:   "negative price per tib",
			mutate: func(o *bqconfig.LSPOptions) { o.CostPricePerTiBUSD = -1 },
		},
		{
			name:   "nan price per tib",
			mutate: func(o *bqconfig.LSPOptions) { o.CostPricePerTiBUSD = math.NaN() },
		},
		{
			name:   "negative debounce ms",
			mutate: func(o *bqconfig.LSPOptions) { o.CostDryRunDebounceMs = -5 },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := bqconfig.DefaultLSPOptions()
			tc.mutate(opts)
			err := opts.Validate()
			require.ErrorIs(t, err, bqconfig.ErrInvalidLSPOption)
		})
	}
}
