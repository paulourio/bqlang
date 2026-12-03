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
	assert.Equal(t, "$", opts.CostCurrencySymbol)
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
			name:   "whitespace currency symbol",
			mutate: func(o *bqconfig.LSPOptions) { o.CostCurrencySymbol = "   " },
		},
		{
			name:   "control char currency symbol",
			mutate: func(o *bqconfig.LSPOptions) { o.CostCurrencySymbol = "$\n" },
		},
		{
			name:   "too long currency symbol",
			mutate: func(o *bqconfig.LSPOptions) { o.CostCurrencySymbol = "123456789" },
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

func TestCurrencySymbolNormalization(t *testing.T) {
	t.Parallel()

	validCases := []struct {
		raw  string
		want string
	}{
		{raw: "$", want: "$"},
		{raw: "€", want: "€"},
		{raw: "£", want: "£"},
		{raw: "R$", want: "R$"},
		{raw: "CHF", want: "CHF"},
		{raw: "  €  ", want: "€"},
		{raw: "12345678", want: "12345678"},
	}

	for _, tc := range validCases {
		got, err := bqconfig.NormalizeCurrencySymbol(tc.raw)
		require.NoError(t, err, "raw=%q", tc.raw)
		assert.Equal(t, tc.want, got)
	}

	invalidCases := []string{
		"",
		"   ",
		"\t",
		"$\n",
		"€\r",
		"$\x00",
		"$\x7f",
		"123456789",
		string([]byte{0xff, 0xfe}),
	}

	for _, raw := range invalidCases {
		got, err := bqconfig.NormalizeCurrencySymbol(raw)
		require.Error(t, err, "raw=%q", raw)
		assert.Equal(t, bqconfig.DefaultCostCurrencySymbol, got)
	}
}

func TestCurrencySymbolTOMLCheckExplainUnsetAndSchema(t *testing.T) {
	t.Parallel()

	// Schema: cost.price_per_tib no longer claims US dollars; cost.currency_symbol validates cleanly.
	priceSetting, ok := bqconfig.SettingFor("cost.price_per_tib")
	require.True(t, ok)
	assert.NotContains(t, priceSetting.Description, "US dollars")
	assert.NotContains(t, priceSetting.Description, "USD")

	symSetting, ok := bqconfig.SettingFor("cost.currency_symbol")
	require.True(t, ok)
	assert.Equal(t, "$", symSetting.Default)
	require.NoError(t, symSetting.Validate("€"))
	require.Error(t, symSetting.Validate(""))
	require.Error(t, symSetting.Validate("€\n"))
	require.Error(t, symSetting.Validate("123456789"))

	// Folder file with valid currency_symbol + child file unsetting it.
	root := t.TempDir()
	parentCfg := bqconfig.FolderConfigPath(root)
	require.NoError(t, os.MkdirAll(filepath.Dir(parentCfg), 0o755))
	require.NoError(t, os.WriteFile(parentCfg, []byte(`
[cost]
warn_above = "$5"
price_per_tib = 5.5
currency_symbol = "€"
`), 0o600))

	childDir := filepath.Join(root, "child")
	childCfg := bqconfig.FolderConfigPath(childDir)
	require.NoError(t, os.MkdirAll(filepath.Dir(childCfg), 0o755))
	require.NoError(t, os.WriteFile(childCfg, []byte(`
extends = ".."
unset = ["cost.currency_symbol"]
`), 0o600))

	loader, err := bqconfig.NewLoader("", bqconfig.WithUserConfig(""))
	require.NoError(t, err)

	parentLoaded, err := loader.ConfigFor(filepath.Join(root, "q.sql"), false)
	require.NoError(t, err)
	assert.Empty(t, parentLoaded.Warnings)
	assert.Equal(t, "€", parentLoaded.LSP.CostCurrencySymbol)
	assert.True(t, parentLoaded.LSPDefined.CostCurrencySymbol)

	explained, err := loader.Explain(filepath.Join(root, "q.sql"), "")
	require.NoError(t, err)
	assert.Equal(t, "€", explained["cost.currency_symbol"].Value)
	assert.Equal(t, parentCfg, explained["cost.currency_symbol"].Source)
	assert.Equal(t, "€5", explained["cost.warn_above"].Value)

	childLoaded, err := loader.ConfigFor(filepath.Join(childDir, "q.sql"), false)
	require.NoError(t, err)
	assert.Empty(t, childLoaded.Warnings)
	assert.Equal(t, "$", childLoaded.LSP.CostCurrencySymbol)
	assert.False(t, childLoaded.LSPDefined.CostCurrencySymbol)

	// Invalid string in [cost].currency_symbol loads with a warning and falls back to "$".
	badDir := t.TempDir()
	badCfg := bqconfig.FolderConfigPath(badDir)
	require.NoError(t, os.MkdirAll(filepath.Dir(badCfg), 0o755))
	badContent := "[cost]\nprice_per_tib = 7.0\ncurrency_symbol = \"   \"\n"
	require.NoError(t, os.WriteFile(badCfg, []byte(badContent), 0o600))

	badLoaded, err := loader.ConfigFor(filepath.Join(badDir, "q.sql"), false)
	require.NoError(t, err)
	assert.Equal(t, "$", badLoaded.LSP.CostCurrencySymbol)
	assert.True(t, badLoaded.LSPDefined.CostCurrencySymbol)
	assert.InDelta(t, 7.0, badLoaded.LSP.CostPricePerTiBUSD, 1e-9)
	require.Len(t, badLoaded.Warnings, 1)
	assert.Contains(t, badLoaded.Warnings[0], "currency_symbol")

	// CheckFile reports invalid string as a warning (no errors) at its exact line, and wrong type as an error.
	probs := bqconfig.CheckFile(badCfg, []byte(badContent))
	require.Len(t, probs, 1)
	assert.True(t, probs[0].Warning)
	assert.Equal(t, "cost.currency_symbol", probs[0].Key)
	assert.Equal(t, 3, probs[0].Line)

	typeProbs := bqconfig.CheckFile(badCfg, []byte("[cost]\ncurrency_symbol = 123\n"))
	require.Len(t, typeProbs, 1)
	assert.False(t, typeProbs[0].Warning)
	assert.Equal(t, "cost.currency_symbol", typeProbs[0].Key)

	// MergeLSPOptions: file overrides client; client applies when file omits currency_symbol.
	clientOpts := bqconfig.DefaultLSPOptions()
	clientOpts.CostCurrencySymbol = "R$"
	clientDef := bqconfig.LSPDefinedFields{CostCurrencySymbol: true}

	mergedFromClient := bqconfig.MergeLSPOptions(bqconfig.DefaultLSPOptions(), bqconfig.LSPDefinedFields{}, clientOpts, clientDef)
	assert.Equal(t, "R$", mergedFromClient.CostCurrencySymbol)

	mergedFileWins := bqconfig.MergeLSPOptions(parentLoaded.LSP, parentLoaded.LSPDefined, clientOpts, clientDef)
	assert.Equal(t, "€", mergedFileWins.CostCurrencySymbol)
}
