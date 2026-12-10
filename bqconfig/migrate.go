package bqconfig

import (
	"bytes"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/fsbound"
)

// legacySeverityCodes maps legacy [lsp] severity keys to [lint.severity] codes.
var legacySeverityCodes = map[string]string{
	"require_partition_filter_severity": "BQP001",
	"missing_partition_filter_severity": "BQP002",
	"clustering_filter_severity":        "BQP003",
}

// editorOnlyLSPKeys moved out of the file (docs/config.md section 6).
var editorOnlyLSPKeys = []string{
	"default_project", "default_dataset", "bigquery_api_enabled", "gcloud_path",
	"cache_dir", "cache_ttl_seconds", "project_cache_ttl_seconds",
	"semantic_recheck_after_seconds",
	"external_information_schema_columns_id",
	"external_information_schema_columns_partition",
	"external_information_schema_partitions_id",
	"external_information_schema_partitions_partition",
	"diagnostics_enabled",
	"cost_estimation_enabled", "cost_codelens_enabled", "cost_status_bar_enabled",
	"cost_hover_enabled", "cost_dry_run_debounce_ms",
}

// MigrateLegacy converts the .bqfmt.toml at path to .bqlang/config.toml content. The
// notes list settings that changed place or were dropped. Formatting, lint
// and cost settings resolve identically before and after.
func MigrateLegacy(path string) (content []byte, notes []string, err error) {
	data, err := fsbound.ReadFile(path, MaxFileBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("read config %s: %w", path, err)
	}

	return MigrateLegacyBytes(path, data)
}

// MigrateLegacyBytes converts raw .bqfmt.toml bytes (labeled with path for
// diagnostics) to .bqlang/config.toml content. Callers that open the file
// through an os.Root use this so the file is never reopened via a host path.
func MigrateLegacyBytes(path string, data []byte) (content []byte, notes []string, err error) {
	cfg, err := parseLegacyFile(path, data)
	if err != nil {
		return nil, nil, err
	}

	var top map[string]any
	if _, err = toml.Decode(string(data), &top); err != nil {
		return nil, nil, fmt.Errorf("parse config %s: %w", path, err)
	}

	out := map[string]any{}

	format, err := migratedFormat(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("config %s: %w", path, err)
	}

	if len(format) > 0 {
		out["format"] = format
	}

	lint, _ := top["lint"].(map[string]any)
	lsp, _ := top["lsp"].(map[string]any)

	if lint, notes = migratedSeverities(lint, lsp, notes); len(lint) > 0 {
		out["lint"] = lint
	}

	cost, costNotes := migratedCost(lsp)
	notes = append(notes, costNotes...)

	if len(cost) > 0 {
		out["cost"] = cost
	}

	for _, k := range editorOnlyLSPKeys {
		if _, ok := lsp[k]; ok {
			notes = append(notes, fmt.Sprintf("[lsp] %s is an editor setting now and was not copied", k))
		}
	}

	if _, ok := lsp["schema_dirs"]; ok {
		notes = append(notes, "[lsp] schema_dirs is an editor setting / CLI --schema-dir flag now and was not copied")
	}

	var buf bytes.Buffer

	buf.WriteString("# Migrated from " + LegacyFileName + " by `bqfmt config migrate`; see docs/config.md.\n\n")

	if err := toml.NewEncoder(&buf).Encode(out); err != nil {
		return nil, nil, fmt.Errorf("encode %s: %w", FileName, err)
	}

	return buf.Bytes(), notes, nil
}

// migratedFormat returns the [format] table: base keys, plus style overlays
// reduced to the keys that differ from the base, which keeps the legacy rule
// that every style is a complete option set.
func migratedFormat(cfg *parsedConfig) (map[string]any, error) {
	if !cfg.stylesSet {
		return maps.Clone(cfg.format), nil
	}

	baseKeys, err := compiledKeys(cfg.format)
	if err != nil {
		return nil, err
	}

	defaultsKeys, err := defaultFormatKeys()
	if err != nil {
		return nil, err
	}

	format := diffKeys(baseKeys, defaultsKeys)
	styles := make([]map[string]any, 0, len(cfg.styleDefs))

	for _, s := range cfg.styleDefs {
		fullKeys, err := compiledKeys(s.keys)
		if err != nil {
			return nil, err
		}

		entry := map[string]any{"options": diffKeys(fullKeys, baseKeys)}
		if s.name != "" {
			entry["name"] = s.name
		}

		if s.include != "" {
			entry["include"] = s.include
		}

		if s.re != nil {
			entry["regex"] = s.re.String()
		}

		styles = append(styles, entry)
	}

	format["styles"] = styles

	return format, nil
}

// compiledKeys returns every option key of keys laid over the defaults.
func compiledKeys(keys map[string]any) (map[string]any, error) {
	opts, err := printOptionsFrom(keys)
	if err != nil {
		return nil, err
	}

	return optionKeys(opts)
}

// diffKeys returns the keys of a whose values differ from b.
func diffKeys(a, b map[string]any) map[string]any {
	out := map[string]any{}

	for k, v := range a {
		if !reflect.DeepEqual(b[k], v) {
			out[k] = v
		}
	}

	return out
}

func optionKeys(opts *formatter.PrintOptions) (map[string]any, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(opts); err != nil {
		return nil, err
	}

	keys := map[string]any{}
	if _, err := toml.Decode(buf.String(), &keys); err != nil {
		return nil, err
	}

	return keys, nil
}

// migratedSeverities moves legacy [lsp] partition and clustering severities
// into [lint.severity], unless [lint.severity] already sets that code.
func migratedSeverities(lint, lsp map[string]any, notes []string) (map[string]any, []string) {
	for _, key := range slices.Sorted(maps.Keys(legacySeverityCodes)) {
		v, ok := lsp[key]
		if !ok {
			continue
		}

		if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
			continue
		}

		if lint == nil {
			lint = map[string]any{}
		}

		sev, _ := lint["severity"].(map[string]any)
		if sev == nil {
			sev = map[string]any{}
		}

		code := legacySeverityCodes[key]
		alreadySet := false
		for existingKey := range sev {
			if CanonicalRuleCode(existingKey) == code {
				alreadySet = true

				break
			}
		}

		if alreadySet {
			notes = append(notes, fmt.Sprintf("[lsp] %s dropped: [lint.severity] %s already set", key, code))

			continue
		}

		sev[code] = v
		lint["severity"] = sev
	}

	return lint, notes
}

func migratedCost(lsp map[string]any) (map[string]any, []string) {
	cost := map[string]any{}

	var notes []string

	bytesV, hasBytes := lsp["cost_warning_threshold_bytes"]
	usdV, hasUSD := lsp["cost_warning_threshold_usd"]

	bytesInt, bytesPos := toPositiveInt64(bytesV)

	switch {
	case hasUSD && toFloat(usdV) > 0:
		cost["warn_above"] = "$" + strconv.FormatFloat(toFloat(usdV), 'f', -1, 64)

		if hasBytes && bytesPos {
			notes = append(notes, "[lsp] cost_warning_threshold_bytes dropped: [cost] warn_above takes one threshold, the USD one was kept")
		}
	case hasBytes && bytesPos:
		cost["warn_above"] = FormatBytes(bytesInt)
	}

	if v, ok := lsp["cost_diagnostic_severity"]; ok {
		if s, isStr := v.(string); !isStr || strings.TrimSpace(s) != "" {
			cost["severity"] = v
		}
	}

	if v, ok := lsp["cost_price_per_tib_usd"]; ok {
		cost["price_per_tib"] = toFloat(v)
	}

	if v, ok := lsp["cost_currency_symbol"]; ok {
		if s, isStr := v.(string); isStr && strings.TrimSpace(s) != "" {
			cost["currency_symbol"] = s
		}
	}

	return cost, notes
}

func toPositiveInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, n > 0
	case float64:
		if n > 0 && n <= math.MaxInt64 {
			return int64(n), true
		}
	}

	return 0, false
}

func toFloat(v any) float64 {
	switch n := v.(type) {
	case int64:
		return float64(n)
	case float64:
		return n
	}

	return 0
}
