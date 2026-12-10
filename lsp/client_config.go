package lsp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/paulourio/bqlang/bqconfig"
)

type rawClientLSPSettings struct {
	// Nested wrapper objects (optional; e.g. {"bqpls": {...}} or {"lsp": {...}}).
	BQPLS json.RawMessage `json:"bqpls,omitempty"`
	LSP   json.RawMessage `json:"lsp,omitempty"`

	// camelCase (VS Code extension settings)
	DefaultProjectCamel                        *string         `json:"defaultProject,omitempty"`
	DefaultDatasetCamel                        *string         `json:"defaultDataset,omitempty"`
	SchemaDirsCamel                            *[]string       `json:"schemaDirs,omitempty"`
	BigQueryAPIEnabledCamel                    *bool           `json:"bigqueryApiEnabled,omitempty"`
	GcloudPathCamel                            *string         `json:"gcloudPath,omitempty"`
	CacheDirCamel                              *string         `json:"cacheDir,omitempty"`
	CacheTTLSecondsCamel                       *int            `json:"cacheTtlSeconds,omitempty"`
	ProjectCacheTTLSecondsCamel                *map[string]int `json:"projectCacheTtlSeconds,omitempty"`
	SemanticRecheckAfterSecondsCamel           *int            `json:"semanticRecheckAfterSeconds,omitempty"`
	ExternalInfoSchemaColumnsIDCamel           *string         `json:"externalInformationSchemaColumnsId,omitempty"`
	ExternalInfoSchemaColumnsPartitionCamel    *string         `json:"externalInformationSchemaColumnsPartition,omitempty"`
	ExternalInfoSchemaPartitionsIDCamel        *string         `json:"externalInformationSchemaPartitionsId,omitempty"`
	ExternalInfoSchemaPartitionsPartitionCamel *string         `json:"externalInformationSchemaPartitionsPartition,omitempty"`
	DiagnosticsEnabledCamel                    *bool           `json:"diagnosticsEnabled,omitempty"`
	RequirePartitionFilterSeverityCamel        *string         `json:"requirePartitionFilterSeverity,omitempty"`
	MissingPartitionFilterSeverityCamel        *string         `json:"missingPartitionFilterSeverity,omitempty"`
	ClusteringFilterSeverityCamel              *string         `json:"clusteringFilterSeverity,omitempty"`
	CostEstimationEnabledCamel                 *bool           `json:"costEstimationEnabled,omitempty"`
	CostCodeLensEnabledCamel                   *bool           `json:"costCodeLensEnabled,omitempty"`
	CostStatusBarEnabledCamel                  *bool           `json:"costStatusBarEnabled,omitempty"`
	CostHoverEnabledCamel                      *bool           `json:"costHoverEnabled,omitempty"`
	CostDiagnosticSeverityCamel                *string         `json:"costDiagnosticSeverity,omitempty"`
	CostWarningThresholdBytesCamel             *int64          `json:"costWarningThresholdBytes,omitempty"`
	CostWarningThresholdUSDCamel               *float64        `json:"costWarningThresholdUsd,omitempty"`
	CostPricePerTiBUSDCamel                    *float64        `json:"costPricePerTibUsd,omitempty"`
	CostCurrencySymbolCamel                    *string         `json:"costCurrencySymbol,omitempty"`
	CostDryRunDebounceMsCamel                  *int            `json:"costDryRunDebounceMs,omitempty"`

	// snake_case (legacy .bqfmt.toml [lsp] / Neovim convention)
	DefaultProjectSnake                        *string         `json:"default_project,omitempty"`
	DefaultDatasetSnake                        *string         `json:"default_dataset,omitempty"`
	SchemaDirsSnake                            *[]string       `json:"schema_dirs,omitempty"`
	BigQueryAPIEnabledSnake                    *bool           `json:"bigquery_api_enabled,omitempty"`
	GcloudPathSnake                            *string         `json:"gcloud_path,omitempty"`
	CacheDirSnake                              *string         `json:"cache_dir,omitempty"`
	CacheTTLSecondsSnake                       *int            `json:"cache_ttl_seconds,omitempty"`
	ProjectCacheTTLSecondsSnake                *map[string]int `json:"project_cache_ttl_seconds,omitempty"`
	SemanticRecheckAfterSecondsSnake           *int            `json:"semantic_recheck_after_seconds,omitempty"`
	ExternalInfoSchemaColumnsIDSnake           *string         `json:"external_information_schema_columns_id,omitempty"`
	ExternalInfoSchemaColumnsPartitionSnake    *string         `json:"external_information_schema_columns_partition,omitempty"`
	ExternalInfoSchemaPartitionsIDSnake        *string         `json:"external_information_schema_partitions_id,omitempty"`
	ExternalInfoSchemaPartitionsPartitionSnake *string         `json:"external_information_schema_partitions_partition,omitempty"`
	DiagnosticsEnabledSnake                    *bool           `json:"diagnostics_enabled,omitempty"`
	RequirePartitionFilterSeveritySnake        *string         `json:"require_partition_filter_severity,omitempty"`
	MissingPartitionFilterSeveritySnake        *string         `json:"missing_partition_filter_severity,omitempty"`
	ClusteringFilterSeveritySnake              *string         `json:"clustering_filter_severity,omitempty"`
	CostEstimationEnabledSnake                 *bool           `json:"cost_estimation_enabled,omitempty"`
	CostCodeLensEnabledSnake                   *bool           `json:"cost_codelens_enabled,omitempty"`
	CostStatusBarEnabledSnake                  *bool           `json:"cost_status_bar_enabled,omitempty"`
	CostHoverEnabledSnake                      *bool           `json:"cost_hover_enabled,omitempty"`
	CostDiagnosticSeveritySnake                *string         `json:"cost_diagnostic_severity,omitempty"`
	CostWarningThresholdBytesSnake             *int64          `json:"cost_warning_threshold_bytes,omitempty"`
	CostWarningThresholdUSDSnake               *float64        `json:"cost_warning_threshold_usd,omitempty"`
	CostPricePerTiBUSDSnake                    *float64        `json:"cost_price_per_tib_usd,omitempty"`
	CostCurrencySymbolSnake                    *string         `json:"cost_currency_symbol,omitempty"`
	CostDryRunDebounceMsSnake                  *int            `json:"cost_dry_run_debounce_ms,omitempty"`
}

// parseClientLSPOptions decodes editor/extension LSP settings from initialize
// initializationOptions or workspace/didChangeConfiguration.settings.
// Both camelCase and snake_case keys are accepted, optionally wrapped in a
// top-level "bqpls" or "lsp" object (nested at most maxClientSettingsDepth
// deep). Unrelated keys are ignored.
func parseClientLSPOptions(raw json.RawMessage, rootDir string) (*bqconfig.LSPOptions, bqconfig.LSPDefinedFields, []string, error) {
	unwrapped, err := unwrapClientSettings(raw)
	if err != nil || len(unwrapped) == 0 {
		return nil, bqconfig.LSPDefinedFields{}, nil, err
	}

	var payload rawClientLSPSettings
	if err := json.Unmarshal(unwrapped, &payload); err != nil {
		return nil, bqconfig.LSPDefinedFields{}, nil, fmt.Errorf("decode client settings: %w", err)
	}

	opts := bqconfig.DefaultLSPOptions()
	var def bqconfig.LSPDefinedFields

	applyClientStringFields(&payload, opts, &def)
	warnings := applyClientScalarFields(&payload, opts, &def)

	if err := opts.Validate(); err != nil {
		return nil, bqconfig.LSPDefinedFields{}, nil, err
	}

	opts.ProjectCacheTTLSeconds = bqconfig.NormalizeProjectCacheTTLs(opts.ProjectCacheTTLSeconds)

	if def.SchemaDirs || def.CacheDir {
		bqconfig.ResolveLSPPaths(opts, rootDir)
	}

	return opts, def, warnings, nil
}

func applyClientStringFields(p *rawClientLSPSettings, opts *bqconfig.LSPOptions, def *bqconfig.LSPDefinedFields) {
	if s, ok := pickNonEmptyString(p.DefaultProjectCamel, p.DefaultProjectSnake); ok {
		opts.DefaultProject = s
		def.DefaultProject = true
	}

	if s, ok := pickNonEmptyString(p.DefaultDatasetCamel, p.DefaultDatasetSnake); ok {
		opts.DefaultDataset = s
		def.DefaultDataset = true
	}

	if s, ok := pickNonEmptyString(p.GcloudPathCamel, p.GcloudPathSnake); ok {
		opts.GcloudPath = s
		def.GcloudPath = true
	}

	if s, ok := pickNonEmptyString(p.CacheDirCamel, p.CacheDirSnake); ok {
		opts.CacheDir = s
		def.CacheDir = true
	}

	if s, ok := pickNonEmptyString(p.ExternalInfoSchemaColumnsIDCamel, p.ExternalInfoSchemaColumnsIDSnake); ok {
		opts.ExternalInfoSchemaColumnsID = s
		def.ExternalInfoSchemaColumnsID = true
	}

	if s, ok := pickNonEmptyString(p.ExternalInfoSchemaColumnsPartitionCamel, p.ExternalInfoSchemaColumnsPartitionSnake); ok {
		opts.ExternalInfoSchemaColumnsPartition = s
		def.ExternalInfoSchemaColumnsPartition = true
	}

	if s, ok := pickNonEmptyString(p.ExternalInfoSchemaPartitionsIDCamel, p.ExternalInfoSchemaPartitionsIDSnake); ok {
		opts.ExternalInfoSchemaPartitionsID = s
		def.ExternalInfoSchemaPartitionsID = true
	}

	if s, ok := pickNonEmptyString(p.ExternalInfoSchemaPartitionsPartitionCamel, p.ExternalInfoSchemaPartitionsPartitionSnake); ok {
		opts.ExternalInfoSchemaPartitionsPartition = s
		def.ExternalInfoSchemaPartitionsPartition = true
	}

	if dirs := pickStringSlice(p.SchemaDirsCamel, p.SchemaDirsSnake); len(dirs) > 0 {
		clean := make([]string, 0, len(dirs))
		for _, d := range dirs {
			if t := strings.TrimSpace(d); t != "" {
				clean = append(clean, t)
			}
		}
		if len(clean) > 0 {
			opts.SchemaDirs = clean
			def.SchemaDirs = true
		}
	}
}

func applyClientScalarFields(p *rawClientLSPSettings, opts *bqconfig.LSPOptions, def *bqconfig.LSPDefinedFields) []string {
	if v, ok := pickBool(p.BigQueryAPIEnabledCamel, p.BigQueryAPIEnabledSnake); ok {
		opts.BigQueryAPIEnabled = v
		def.BigQueryAPIEnabled = true
	}

	if v, ok := pickInt(p.CacheTTLSecondsCamel, p.CacheTTLSecondsSnake); ok {
		opts.CacheTTLSeconds = v
		def.CacheTTLSeconds = true
	}

	if m, ok := pickMergedIntMap(p.ProjectCacheTTLSecondsCamel, p.ProjectCacheTTLSecondsSnake); ok {
		opts.ProjectCacheTTLSeconds = m
		def.ProjectCacheTTLSeconds = true
	}

	if v, ok := pickInt(p.SemanticRecheckAfterSecondsCamel, p.SemanticRecheckAfterSecondsSnake); ok {
		opts.SemanticRecheckAfterSeconds = v
		def.SemanticRecheckAfterSeconds = true
	}

	if v, ok := pickBool(p.DiagnosticsEnabledCamel, p.DiagnosticsEnabledSnake); ok {
		opts.DiagnosticsEnabled = v
		def.DiagnosticsEnabled = true
	}

	applyClientLintFields(p, opts, def)

	return applyClientCostFields(p, opts, def)
}

func applyClientLintFields(p *rawClientLSPSettings, opts *bqconfig.LSPOptions, def *bqconfig.LSPDefinedFields) {
	if s, ok := pickNonEmptyString(p.RequirePartitionFilterSeverityCamel, p.RequirePartitionFilterSeveritySnake); ok {
		opts.RequirePartitionFilterSeverity = bqconfig.Severity(strings.ToLower(s))
		def.RequirePartitionFilterSeverity = true
	}

	if s, ok := pickNonEmptyString(p.MissingPartitionFilterSeverityCamel, p.MissingPartitionFilterSeveritySnake); ok {
		opts.MissingPartitionFilterSeverity = bqconfig.Severity(strings.ToLower(s))
		def.MissingPartitionFilterSeverity = true
	}

	if s, ok := pickNonEmptyString(p.ClusteringFilterSeverityCamel, p.ClusteringFilterSeveritySnake); ok {
		opts.ClusteringFilterSeverity = bqconfig.Severity(strings.ToLower(s))
		def.ClusteringFilterSeverity = true
	}
}

func applyClientCostFields(p *rawClientLSPSettings, opts *bqconfig.LSPOptions, def *bqconfig.LSPDefinedFields) []string {
	var warnings []string

	if v, ok := pickBool(p.CostEstimationEnabledCamel, p.CostEstimationEnabledSnake); ok {
		opts.CostEstimationEnabled = v
		def.CostEstimationEnabled = true
	}

	if v, ok := pickBool(p.CostCodeLensEnabledCamel, p.CostCodeLensEnabledSnake); ok {
		opts.CostCodeLensEnabled = v
		def.CostCodeLensEnabled = true
	}

	if v, ok := pickBool(p.CostStatusBarEnabledCamel, p.CostStatusBarEnabledSnake); ok {
		opts.CostStatusBarEnabled = v
		def.CostStatusBarEnabled = true
	}

	if v, ok := pickBool(p.CostHoverEnabledCamel, p.CostHoverEnabledSnake); ok {
		opts.CostHoverEnabled = v
		def.CostHoverEnabled = true
	}

	if s, ok := pickNonEmptyString(p.CostDiagnosticSeverityCamel, p.CostDiagnosticSeveritySnake); ok {
		opts.CostDiagnosticSeverity = bqconfig.Severity(strings.ToLower(s))
		def.CostDiagnosticSeverity = true
	}

	if v, ok := pickInt64(p.CostWarningThresholdBytesCamel, p.CostWarningThresholdBytesSnake); ok {
		opts.CostWarningThresholdBytes = v
		def.CostWarningThresholdBytes = true
	}

	if v, ok := pickFloat64(p.CostWarningThresholdUSDCamel, p.CostWarningThresholdUSDSnake); ok {
		opts.CostWarningThresholdUSD = v
		def.CostWarningThresholdUSD = true
	}

	if v, ok := pickFloat64(p.CostPricePerTiBUSDCamel, p.CostPricePerTiBUSDSnake); ok {
		opts.CostPricePerTiBUSD = v
		def.CostPricePerTiBUSD = true
	}

	if rawSym, ok := pickRawString(p.CostCurrencySymbolCamel, p.CostCurrencySymbolSnake); ok {
		keyName := "costCurrencySymbol"
		if p.CostCurrencySymbolCamel == nil {
			keyName = "cost_currency_symbol"
		}
		sym, symErr := bqconfig.NormalizeCurrencySymbol(rawSym)
		if symErr != nil {
			warnings = append(warnings, fmt.Sprintf("client settings %s: %v; using %q", keyName, symErr, bqconfig.DefaultCostCurrencySymbol))
		}
		opts.CostCurrencySymbol = sym
		def.CostCurrencySymbol = true
	}

	if v, ok := pickInt(p.CostDryRunDebounceMsCamel, p.CostDryRunDebounceMsSnake); ok {
		opts.CostDryRunDebounceMs = v
		def.CostDryRunDebounceMs = true
	}

	return warnings
}

func pickRawString(primary, fallback *string) (string, bool) {
	if primary != nil {
		return *primary, true
	}

	if fallback != nil {
		return *fallback, true
	}

	return "", false
}

func pickNonEmptyString(primary, fallback *string) (string, bool) {
	if primary != nil {
		if s := strings.TrimSpace(*primary); s != "" {
			return s, true
		}
	}

	if fallback != nil {
		if s := strings.TrimSpace(*fallback); s != "" {
			return s, true
		}
	}

	return "", false
}

func pickStringSlice(primary, fallback *[]string) []string {
	if primary != nil {
		return *primary
	}

	if fallback != nil {
		return *fallback
	}

	return nil
}

func pickBool(primary, fallback *bool) (bool, bool) {
	if primary != nil {
		return *primary, true
	}

	if fallback != nil {
		return *fallback, true
	}

	return false, false
}

func pickInt(primary, fallback *int) (int, bool) {
	if primary != nil {
		return *primary, true
	}

	if fallback != nil {
		return *fallback, true
	}

	return 0, false
}

func pickMergedIntMap(primary, fallback *map[string]int) (map[string]int, bool) {
	if primary == nil && fallback == nil {
		return nil, false
	}

	merged := make(map[string]int)
	mergeRawProjectTTLMap(merged, fallback)
	mergeRawProjectTTLMap(merged, primary)

	return merged, true
}

func mergeRawProjectTTLMap(dst map[string]int, src *map[string]int) {
	if src == nil {
		return
	}

	for rawKey, ttl := range *src {
		trimmed := strings.TrimSpace(rawKey)
		if trimmed == "" || ttl < 0 {
			// Preserve invalid entries verbatim so opts.Validate() surfaces a structured error.
			dst[rawKey] = ttl
			continue
		}

		key := strings.ToLower(trimmed)
		if cur, exists := dst[key]; !exists || ttl > cur {
			dst[key] = ttl
		}
	}
}

func pickInt64(primary, fallback *int64) (int64, bool) {
	if primary != nil {
		return *primary, true
	}

	if fallback != nil {
		return *fallback, true
	}

	return 0, false
}

func pickFloat64(primary, fallback *float64) (float64, bool) {
	if primary != nil {
		return *primary, true
	}

	if fallback != nil {
		return *fallback, true
	}

	return 0, false
}

// Client lint settings are user input, so their lists and map are bounded.
const (
	maxClientLintSelectors    = 1024
	maxClientLintSeverityKeys = 1024
	maxClientSettingsDepth    = 4
)

type rawClientSettingsWrapper struct {
	BQPLS json.RawMessage `json:"bqpls,omitempty"`
	LSP   json.RawMessage `json:"lsp,omitempty"`
	Lint  json.RawMessage `json:"lint,omitempty"`
}

// rawClientLint mirrors the selector keys of the [lint] table. Keys outside
// it are errors, so a misspelled key does not silently select nothing.
type rawClientLint struct {
	Enabled           *bool              `json:"enabled,omitempty"`
	Select            *[]string          `json:"select,omitempty"`
	ExtendSelectCamel *[]string          `json:"extendSelect,omitempty"`
	ExtendSelectSnake *[]string          `json:"extend_select,omitempty"`
	Ignore            *[]string          `json:"ignore,omitempty"`
	ExtendIgnoreCamel *[]string          `json:"extendIgnore,omitempty"`
	ExtendIgnoreSnake *[]string          `json:"extend_ignore,omitempty"`
	Fixable           *[]string          `json:"fixable,omitempty"`
	Unfixable         *[]string          `json:"unfixable,omitempty"`
	Severity          *map[string]string `json:"severity,omitempty"`
}

// parseClientLintOptions decodes the "lint" object of the client settings,
// optionally wrapped like the LSP keys in a top-level "bqpls" or "lsp"
// object. It returns nil options when there is no "lint" object. The keys
// and values follow the [lint] table: selectors, rule sets and severities
// are validated the same way.
func parseClientLintOptions(raw json.RawMessage) (*bqconfig.LintOptions, bqconfig.LintDefinedFields, error) {
	lintRaw, err := clientLintObject(raw)
	if err != nil || lintRaw == nil {
		return nil, bqconfig.LintDefinedFields{}, err
	}

	dec := json.NewDecoder(bytes.NewReader(lintRaw))
	dec.DisallowUnknownFields()

	var p rawClientLint
	if err := dec.Decode(&p); err != nil {
		return nil, bqconfig.LintDefinedFields{}, fmt.Errorf("decode client lint settings: %w", err)
	}

	opts := bqconfig.DefaultLintOptions()
	def := bqconfig.LintDefinedFields{Section: true}

	if p.Enabled != nil {
		opts.Enabled, def.Enabled = *p.Enabled, true
	}

	lists := []struct {
		name string
		val  *[]string
		dst  *[]string
		set  *bool
	}{
		{"select", p.Select, &opts.Select, &def.Select},
		{"extend_select", firstList(p.ExtendSelectCamel, p.ExtendSelectSnake), &opts.ExtendSelect, &def.ExtendSelect},
		{"ignore", p.Ignore, &opts.Ignore, &def.Ignore},
		{"extend_ignore", firstList(p.ExtendIgnoreCamel, p.ExtendIgnoreSnake), &opts.ExtendIgnore, &def.ExtendIgnore},
		{"fixable", p.Fixable, &opts.Fixable, &def.Fixable},
		{"unfixable", p.Unfixable, &opts.Unfixable, &def.Unfixable},
	}

	for _, l := range lists {
		if l.val == nil {
			continue
		}

		if len(*l.val) > maxClientLintSelectors {
			return nil, bqconfig.LintDefinedFields{}, fmt.Errorf("client lint.%s has %d entries; the limit is %d",
				l.name, len(*l.val), maxClientLintSelectors)
		}

		*l.dst, *l.set = slices.Clone(*l.val), true
	}

	if p.Severity != nil {
		if len(*p.Severity) > maxClientLintSeverityKeys {
			return nil, bqconfig.LintDefinedFields{}, fmt.Errorf("client lint.severity has %d keys; the limit is %d",
				len(*p.Severity), maxClientLintSeverityKeys)
		}

		sev, err := bqconfig.NormalizeSeverityMap(*p.Severity)
		if err != nil {
			return nil, bqconfig.LintDefinedFields{}, fmt.Errorf("client lint.severity: %w", err)
		}

		opts.Severity, def.Severity = sev, true
	}

	if err := opts.Validate(); err != nil {
		return nil, bqconfig.LintDefinedFields{}, fmt.Errorf("client lint settings: %w", err)
	}

	return opts, def, nil
}

// unwrapClientSettings strips up to maxClientSettingsDepth nested "bqpls" or
// "lsp" wrapper objects from raw and returns the innermost JSON object.
func unwrapClientSettings(raw json.RawMessage) (json.RawMessage, error) {
	cur := raw
	for depth := 0; ; depth++ {
		trimmed := bytes.TrimSpace(cur)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return nil, nil
		}

		if trimmed[0] != '{' {
			return nil, errors.New("client settings must be a JSON object")
		}

		if depth > maxClientSettingsDepth {
			return nil, fmt.Errorf("client settings nest bqpls or lsp wrappers more than %d deep", maxClientSettingsDepth)
		}

		var w rawClientSettingsWrapper
		if err := json.Unmarshal(trimmed, &w); err != nil {
			return nil, fmt.Errorf("decode client settings: %w", err)
		}

		var next json.RawMessage
		for _, inner := range []json.RawMessage{w.BQPLS, w.LSP} {
			if t := bytes.TrimSpace(inner); len(t) > 0 && !bytes.Equal(t, []byte("null")) {
				next = inner
				break
			}
		}

		if next == nil {
			return trimmed, nil
		}

		cur = next
	}
}

// clientLintObject returns the "lint" object of raw, looking inside a
// top-level "bqpls" or "lsp" wrapper as parseClientLSPOptions does.
func clientLintObject(raw json.RawMessage) (json.RawMessage, error) {
	unwrapped, err := unwrapClientSettings(raw)
	if err != nil || len(unwrapped) == 0 {
		return nil, err
	}

	var w rawClientSettingsWrapper
	if err := json.Unmarshal(unwrapped, &w); err != nil {
		return nil, fmt.Errorf("decode client settings: %w", err)
	}

	lint := bytes.TrimSpace(w.Lint)
	if len(lint) == 0 || bytes.Equal(lint, []byte("null")) {
		return nil, nil
	}

	if lint[0] != '{' {
		return nil, errors.New("client lint settings must be a JSON object")
	}

	return lint, nil
}

func firstList(camel, snake *[]string) *[]string {
	if camel != nil {
		return camel
	}

	return snake
}
