// Package bqconfig discovers, parses, validates and caches the bqlang
// configuration (.bqlang/config.toml, and legacy .bqfmt.toml files) for bqfmt,
// bqlint, bqpls and embedding applications. docs/config.md specifies the format.
package bqconfig

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/paulourio/bqlang/formatter"
)

const (
	defaultCacheTTLSeconds             = 86400
	defaultSemanticRecheckAfterSeconds = 60
	defaultPricePerTiBUSD              = 6.25
	defaultDryRunDebounceMs            = 800

	// DefaultCostCurrencySymbol is the default symbol prefixed to formatted cost estimates.
	DefaultCostCurrencySymbol = "$"
	maxCurrencySymbolRunes    = 8
)

// NormalizeCurrencySymbol validates a configured cost currency symbol (valid
// UTF-8, no control characters, non-empty after trimming outer whitespace, and
// at most 8 runes) and returns either the trimmed symbol or
// DefaultCostCurrencySymbol with a descriptive error.
func NormalizeCurrencySymbol(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return DefaultCostCurrencySymbol, errors.New("currency_symbol: must be valid UTF-8")
	}

	for _, r := range raw {
		if unicode.IsControl(r) {
			return DefaultCostCurrencySymbol, errors.New("currency_symbol: must not contain control characters")
		}
	}

	sym := strings.TrimSpace(raw)
	if sym == "" {
		return DefaultCostCurrencySymbol, errors.New("currency_symbol: must not be empty")
	}

	if utf8.RuneCountInString(sym) > maxCurrencySymbolRunes {
		return DefaultCostCurrencySymbol, fmt.Errorf("currency_symbol %q: must be at most %d characters", sym, maxCurrencySymbolRunes)
	}

	return sym, nil
}

// ErrInvalidLSPOption is returned when an [lsp] setting has an invalid value.
var ErrInvalidLSPOption = errors.New("invalid lsp option")

// Severity represents a diagnostic severity level for LSP rules.
type Severity string

// Supported Severity levels.
const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
	SeverityInfo    Severity = "info"
	SeverityHint    Severity = "hint"
	SeverityOff     Severity = "off"
)

// IsValid reports whether s is a recognized diagnostic severity.
func (s Severity) IsValid() bool {
	switch s {
	case SeverityError, SeverityWarning, SeverityInfo, SeverityHint, SeverityOff:
		return true
	default:
		return false
	}
}

// LSPOptions configures the BigQuery language server (editor settings, [cost]
// in .bqlang/config.toml, and legacy [lsp] migration).
type LSPOptions struct {
	DefaultProject                     string         `toml:"default_project" json:"default_project"`
	DefaultDataset                     string         `toml:"default_dataset" json:"default_dataset"`
	SchemaDirs                         []string       `toml:"schema_dirs" json:"schema_dirs"`
	BigQueryAPIEnabled                 bool           `toml:"bigquery_api_enabled" json:"bigquery_api_enabled"`
	GcloudPath                         string         `toml:"gcloud_path" json:"gcloud_path"`
	CacheDir                           string         `toml:"cache_dir" json:"cache_dir"`
	CacheTTLSeconds                    int            `toml:"cache_ttl_seconds" json:"cache_ttl_seconds"`
	ProjectCacheTTLSeconds             map[string]int `toml:"project_cache_ttl_seconds" json:"project_cache_ttl_seconds"`
	SemanticRecheckAfterSeconds        int            `toml:"semantic_recheck_after_seconds" json:"semantic_recheck_after_seconds"`
	ExternalInfoSchemaColumnsID        string         `toml:"external_information_schema_columns_id" json:"external_information_schema_columns_id"`
	ExternalInfoSchemaColumnsPartition string         `toml:"external_information_schema_columns_partition" json:"external_information_schema_columns_partition"`
	// ExternalInfoSchemaPartitionsID names a table or view holding a copy of
	// INFORMATION_SCHEMA.PARTITIONS across projects, for clients that list
	// partitions of tables the caller cannot read (authorized views). The
	// catalog does not read it.
	ExternalInfoSchemaPartitionsID        string   `toml:"external_information_schema_partitions_id" json:"external_information_schema_partitions_id"`
	ExternalInfoSchemaPartitionsPartition string   `toml:"external_information_schema_partitions_partition" json:"external_information_schema_partitions_partition"`
	DiagnosticsEnabled                    bool     `toml:"diagnostics_enabled" json:"diagnostics_enabled"`
	RequirePartitionFilterSeverity        Severity `toml:"require_partition_filter_severity" json:"require_partition_filter_severity"`
	MissingPartitionFilterSeverity        Severity `toml:"missing_partition_filter_severity" json:"missing_partition_filter_severity"`
	ClusteringFilterSeverity              Severity `toml:"clustering_filter_severity" json:"clustering_filter_severity"`
	CostEstimationEnabled                 bool     `toml:"cost_estimation_enabled" json:"cost_estimation_enabled"`
	CostCodeLensEnabled                   bool     `toml:"cost_codelens_enabled" json:"cost_codelens_enabled"`
	CostStatusBarEnabled                  bool     `toml:"cost_status_bar_enabled" json:"cost_status_bar_enabled"`
	CostHoverEnabled                      bool     `toml:"cost_hover_enabled" json:"cost_hover_enabled"`
	CostDiagnosticSeverity                Severity `toml:"cost_diagnostic_severity" json:"cost_diagnostic_severity"`
	CostWarningThresholdBytes             int64    `toml:"cost_warning_threshold_bytes" json:"cost_warning_threshold_bytes"`
	CostWarningThresholdUSD               float64  `toml:"cost_warning_threshold_usd" json:"cost_warning_threshold_usd"`
	CostPricePerTiBUSD                    float64  `toml:"cost_price_per_tib_usd" json:"cost_price_per_tib_usd"`
	CostCurrencySymbol                    string   `toml:"cost_currency_symbol" json:"cost_currency_symbol"`
	CostDryRunDebounceMs                  int      `toml:"cost_dry_run_debounce_ms" json:"cost_dry_run_debounce_ms"`
}

// StoreCacheKey identifies the settings used to construct a catalog store.
// Keep CLI and language-server reuse in sync. Formatting with %q separates
// strings even when a directory name contains a delimiter, and %#v sorts
// the normalized project map by key.
func (o *LSPOptions) StoreCacheKey() string {
	if o == nil {
		return ""
	}

	return fmt.Sprintf("%q %q %q %t %q %q %d %#v %q %q",
		o.DefaultProject, o.DefaultDataset, o.SchemaDirs, o.BigQueryAPIEnabled,
		o.GcloudPath, o.CacheDir, o.CacheTTLSeconds, NormalizeProjectCacheTTLs(o.ProjectCacheTTLSeconds),
		strings.TrimSpace(o.ExternalInfoSchemaColumnsID),
		strings.TrimSpace(o.ExternalInfoSchemaColumnsPartition))
}

// DefaultLSPOptions returns the default language server configuration.
func DefaultLSPOptions() *LSPOptions {
	return &LSPOptions{
		CacheDir:                       defaultCacheDir(),
		CacheTTLSeconds:                defaultCacheTTLSeconds,
		SemanticRecheckAfterSeconds:    defaultSemanticRecheckAfterSeconds,
		DiagnosticsEnabled:             true,
		RequirePartitionFilterSeverity: SeverityWarning,
		MissingPartitionFilterSeverity: SeverityWarning,
		ClusteringFilterSeverity:       SeverityWarning,
		CostEstimationEnabled:          true,
		CostCodeLensEnabled:            true,
		CostStatusBarEnabled:           true,
		CostHoverEnabled:               true,
		CostDiagnosticSeverity:         SeverityWarning,
		CostPricePerTiBUSD:             defaultPricePerTiBUSD,
		CostCurrencySymbol:             DefaultCostCurrencySymbol,
		CostDryRunDebounceMs:           defaultDryRunDebounceMs,
	}
}

func defaultCacheDir() string {
	userCacheDir, err := os.UserCacheDir()
	if err != nil || userCacheDir == "" {
		userCacheDir = os.TempDir()
	}

	return filepath.Join(userCacheDir, "bqpls")
}

// Validate checks that all LSPOptions fields hold valid values.
func (o *LSPOptions) Validate() error {
	if o == nil {
		return nil
	}

	if o.CacheTTLSeconds < 0 {
		return fmt.Errorf("Validate cache_ttl_seconds=%d: %w", o.CacheTTLSeconds, ErrInvalidLSPOption)
	}

	if o.SemanticRecheckAfterSeconds < 0 {
		return fmt.Errorf("Validate semantic_recheck_after_seconds=%d: %w", o.SemanticRecheckAfterSeconds, ErrInvalidLSPOption)
	}

	if err := o.validateProjectCacheTTLs(); err != nil {
		return err
	}

	if err := o.validateLintOptions(); err != nil {
		return err
	}

	if err := o.validateCostOptions(); err != nil {
		return err
	}

	if err := o.validateExternalMetadataOptions(); err != nil {
		return err
	}

	for i, dir := range o.SchemaDirs {
		if strings.TrimSpace(dir) == "" {
			return fmt.Errorf("Validate schema_dirs[%d]=%q: %w", i, dir, ErrInvalidLSPOption)
		}
	}

	return nil
}

func (o *LSPOptions) validateLintOptions() error {
	if !o.RequirePartitionFilterSeverity.IsValid() {
		return fmt.Errorf(
			"Validate require_partition_filter_severity=%q: %w",
			o.RequirePartitionFilterSeverity,
			ErrInvalidLSPOption,
		)
	}

	if o.MissingPartitionFilterSeverity != "" && !o.MissingPartitionFilterSeverity.IsValid() {
		return fmt.Errorf(
			"Validate missing_partition_filter_severity=%q: %w",
			o.MissingPartitionFilterSeverity,
			ErrInvalidLSPOption,
		)
	}

	if o.ClusteringFilterSeverity != "" && !o.ClusteringFilterSeverity.IsValid() {
		return fmt.Errorf(
			"Validate clustering_filter_severity=%q: %w",
			o.ClusteringFilterSeverity,
			ErrInvalidLSPOption,
		)
	}

	return nil
}

func (o *LSPOptions) validateCostOptions() error {
	if o.CostDiagnosticSeverity != "" && !o.CostDiagnosticSeverity.IsValid() {
		return fmt.Errorf(
			"Validate cost_diagnostic_severity=%q: %w",
			o.CostDiagnosticSeverity,
			ErrInvalidLSPOption,
		)
	}

	if o.CostWarningThresholdBytes < 0 {
		return fmt.Errorf(
			"Validate cost_warning_threshold_bytes=%d: %w",
			o.CostWarningThresholdBytes,
			ErrInvalidLSPOption,
		)
	}

	if o.CostWarningThresholdUSD < 0 || math.IsNaN(o.CostWarningThresholdUSD) || math.IsInf(o.CostWarningThresholdUSD, 0) {
		return fmt.Errorf(
			"Validate cost_warning_threshold_usd=%v: %w",
			o.CostWarningThresholdUSD,
			ErrInvalidLSPOption,
		)
	}

	if o.CostPricePerTiBUSD < 0 || math.IsNaN(o.CostPricePerTiBUSD) || math.IsInf(o.CostPricePerTiBUSD, 0) {
		return fmt.Errorf(
			"Validate cost_price_per_tib_usd=%v: %w",
			o.CostPricePerTiBUSD,
			ErrInvalidLSPOption,
		)
	}

	if o.CostCurrencySymbol != "" {
		if _, err := NormalizeCurrencySymbol(o.CostCurrencySymbol); err != nil {
			return fmt.Errorf(
				"Validate cost_currency_symbol=%q (%w): %w",
				o.CostCurrencySymbol,
				err,
				ErrInvalidLSPOption,
			)
		}
	}

	if o.CostDryRunDebounceMs < 0 {
		return fmt.Errorf(
			"Validate cost_dry_run_debounce_ms=%d: %w",
			o.CostDryRunDebounceMs,
			ErrInvalidLSPOption,
		)
	}

	return nil
}

func (o *LSPOptions) validateProjectCacheTTLs() error {
	for proj, ttl := range o.ProjectCacheTTLSeconds {
		if strings.TrimSpace(proj) == "" {
			return fmt.Errorf("Validate project_cache_ttl_seconds[%q]: %w", proj, ErrInvalidLSPOption)
		}

		if ttl < 0 {
			return fmt.Errorf("Validate project_cache_ttl_seconds[%q]=%d: %w", proj, ttl, ErrInvalidLSPOption)
		}
	}

	return nil
}

const (
	maxExternalMetadataIDRunes        = 1024
	maxExternalMetadataPartitionRunes = 300
)

func (o *LSPOptions) validateExternalMetadataOptions() error {
	if err := validateExternalMetadataID("external_information_schema_columns_id", o.ExternalInfoSchemaColumnsID); err != nil {
		return err
	}

	if err := validateExternalMetadataPartition("external_information_schema_columns_partition",
		o.ExternalInfoSchemaColumnsPartition); err != nil {
		return err
	}

	if err := validateExternalMetadataID("external_information_schema_partitions_id", o.ExternalInfoSchemaPartitionsID); err != nil {
		return err
	}

	return validateExternalMetadataPartition("external_information_schema_partitions_partition",
		o.ExternalInfoSchemaPartitionsPartition)
}

func validateExternalMetadataID(key, raw string) error {
	if raw == "" {
		return nil
	}

	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !utf8.ValidString(raw) || utf8.RuneCountInString(trimmed) > maxExternalMetadataIDRunes {
		return fmt.Errorf("Validate %s=%q: %w", key, raw, ErrInvalidLSPOption)
	}

	for _, r := range trimmed {
		if unicode.IsControl(r) || r == ';' || r == '\'' || r == '"' {
			return fmt.Errorf("Validate %s=%q: %w", key, raw, ErrInvalidLSPOption)
		}
	}

	return nil
}

func validateExternalMetadataPartition(key, raw string) error {
	if raw == "" {
		return nil
	}

	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !utf8.ValidString(raw) || utf8.RuneCountInString(trimmed) > maxExternalMetadataPartitionRunes {
		return fmt.Errorf("Validate %s=%q: %w", key, raw, ErrInvalidLSPOption)
	}

	for _, r := range trimmed {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isAlphaNum && r != '_' && r != '$' && r != '-' {
			return fmt.Errorf("Validate %s=%q: %w", key, raw, ErrInvalidLSPOption)
		}
	}

	return nil
}

// EffectiveCacheTTL returns the effective metadata cache TTL for project.
// Per-project entries extend (never shrink) the base CacheTTLSeconds value.
func (o *LSPOptions) EffectiveCacheTTL(project string) time.Duration {
	if o == nil {
		return time.Duration(defaultCacheTTLSeconds) * time.Second
	}

	seconds := max(0, o.CacheTTLSeconds)
	p := strings.ToLower(strings.TrimSpace(project))
	if p == "" || len(o.ProjectCacheTTLSeconds) == 0 {
		return time.Duration(seconds) * time.Second
	}

	if ext, ok := o.ProjectCacheTTLSeconds[p]; ok {
		return time.Duration(max(seconds, ext)) * time.Second
	}

	for k, v := range o.ProjectCacheTTLSeconds {
		if strings.EqualFold(strings.TrimSpace(k), p) && v > seconds {
			seconds = v
		}
	}

	return time.Duration(seconds) * time.Second
}

// NormalizeProjectCacheTTLs returns a normalized copy of src with lowercase
// trimmed project keys, retaining the maximum TTL on case-insensitive collisions.
func NormalizeProjectCacheTTLs(src map[string]int) map[string]int {
	if len(src) == 0 {
		return nil
	}

	var out map[string]int
	ExtendProjectCacheTTLs(&out, src)

	return out
}

// ExtendProjectCacheTTLs additively merges src into *dst using normalized
// lowercase project keys and retaining max(existing, incoming) on key collisions.
func ExtendProjectCacheTTLs(dst *map[string]int, src map[string]int) {
	if dst == nil || len(src) == 0 {
		return
	}

	if *dst == nil {
		*dst = make(map[string]int, len(src))
	}

	for rawProj, ttl := range src {
		proj := strings.ToLower(strings.TrimSpace(rawProj))
		if proj == "" || ttl < 0 {
			continue
		}

		if cur, exists := (*dst)[proj]; !exists || ttl > cur {
			(*dst)[proj] = ttl
		}
	}
}

// LSPDefinedFields tracks which [lsp] fields were explicitly specified in a
// config file or editor settings payload so per-field precedence can be applied.
type LSPDefinedFields struct {
	DefaultProject                        bool
	DefaultDataset                        bool
	SchemaDirs                            bool
	BigQueryAPIEnabled                    bool
	GcloudPath                            bool
	CacheDir                              bool
	CacheTTLSeconds                       bool
	ProjectCacheTTLSeconds                bool
	SemanticRecheckAfterSeconds           bool
	ExternalInfoSchemaColumnsID           bool
	ExternalInfoSchemaColumnsPartition    bool
	ExternalInfoSchemaPartitionsID        bool
	ExternalInfoSchemaPartitionsPartition bool
	DiagnosticsEnabled                    bool
	RequirePartitionFilterSeverity        bool
	MissingPartitionFilterSeverity        bool
	ClusteringFilterSeverity              bool
	CostEstimationEnabled                 bool
	CostCodeLensEnabled                   bool
	CostStatusBarEnabled                  bool
	CostHoverEnabled                      bool
	CostDiagnosticSeverity                bool
	CostWarningThresholdBytes             bool
	CostWarningThresholdUSD               bool
	CostPricePerTiBUSD                    bool
	CostCurrencySymbol                    bool
	CostDryRunDebounceMs                  bool
}

// Any reports whether at least one LSP field was explicitly defined.
func (d LSPDefinedFields) Any() bool {
	return d.DefaultProject ||
		d.DefaultDataset ||
		d.SchemaDirs ||
		d.BigQueryAPIEnabled ||
		d.GcloudPath ||
		d.CacheDir ||
		d.CacheTTLSeconds ||
		d.ProjectCacheTTLSeconds ||
		d.SemanticRecheckAfterSeconds ||
		d.ExternalInfoSchemaColumnsID ||
		d.ExternalInfoSchemaColumnsPartition ||
		d.ExternalInfoSchemaPartitionsID ||
		d.ExternalInfoSchemaPartitionsPartition ||
		d.DiagnosticsEnabled ||
		d.RequirePartitionFilterSeverity ||
		d.MissingPartitionFilterSeverity ||
		d.ClusteringFilterSeverity ||
		d.anyCostField()
}

func (d LSPDefinedFields) anyCostField() bool {
	return d.CostEstimationEnabled ||
		d.CostCodeLensEnabled ||
		d.CostStatusBarEnabled ||
		d.CostHoverEnabled ||
		d.CostDiagnosticSeverity ||
		d.CostWarningThresholdBytes ||
		d.CostWarningThresholdUSD ||
		d.CostPricePerTiBUSD ||
		d.CostCurrencySymbol ||
		d.CostDryRunDebounceMs
}

// MergeLSPOptions layers fileOpts (highest priority, per fileDefined) over
// clientOpts (editor/extension settings, per clientDefined) over DefaultLSPOptions.
func MergeLSPOptions(
	fileOpts *LSPOptions,
	fileDefined LSPDefinedFields,
	clientOpts *LSPOptions,
	clientDefined LSPDefinedFields,
) *LSPOptions {
	if clientOpts == nil || !clientDefined.Any() {
		return CloneOrDefaultLSPOptions(fileOpts)
	}

	return MergeLSPOptionsOver(DefaultLSPOptions(), fileOpts, fileDefined, clientOpts, clientDefined)
}

// MergeLSPOptionsOver layers fileOpts (highest priority, per fileDefined) over
// clientOpts (editor/extension settings, per clientDefined) over base instead of
// DefaultLSPOptions.
func MergeLSPOptionsOver(
	base *LSPOptions,
	fileOpts *LSPOptions,
	fileDefined LSPDefinedFields,
	clientOpts *LSPOptions,
	clientDefined LSPDefinedFields,
) *LSPOptions {
	out := CloneOrDefaultLSPOptions(base)
	if clientOpts != nil && clientDefined.Any() {
		applyDefinedLSPOptions(out, clientOpts, clientDefined)
	}

	if fileOpts != nil && fileDefined.Any() {
		applyDefinedLSPOptions(out, fileOpts, fileDefined)
	}

	return out
}

func applyDefinedLSPOptions(dst, src *LSPOptions, def LSPDefinedFields) {
	if src == nil {
		return
	}

	if def.DefaultProject {
		dst.DefaultProject = src.DefaultProject
	}

	if def.DefaultDataset {
		dst.DefaultDataset = src.DefaultDataset
	}

	if def.SchemaDirs {
		dst.SchemaDirs = slices.Clone(src.SchemaDirs)
	}

	if def.BigQueryAPIEnabled {
		dst.BigQueryAPIEnabled = src.BigQueryAPIEnabled
	}

	if def.GcloudPath {
		dst.GcloudPath = src.GcloudPath
	}

	if def.CacheDir {
		dst.CacheDir = src.CacheDir
	}

	if def.CacheTTLSeconds {
		dst.CacheTTLSeconds = src.CacheTTLSeconds
	}

	if def.ProjectCacheTTLSeconds {
		ExtendProjectCacheTTLs(&dst.ProjectCacheTTLSeconds, src.ProjectCacheTTLSeconds)
	}

	if def.SemanticRecheckAfterSeconds {
		dst.SemanticRecheckAfterSeconds = src.SemanticRecheckAfterSeconds
	}

	if def.ExternalInfoSchemaColumnsID {
		dst.ExternalInfoSchemaColumnsID = src.ExternalInfoSchemaColumnsID
	}

	if def.ExternalInfoSchemaColumnsPartition {
		dst.ExternalInfoSchemaColumnsPartition = src.ExternalInfoSchemaColumnsPartition
	}

	if def.ExternalInfoSchemaPartitionsID {
		dst.ExternalInfoSchemaPartitionsID = src.ExternalInfoSchemaPartitionsID
	}

	if def.ExternalInfoSchemaPartitionsPartition {
		dst.ExternalInfoSchemaPartitionsPartition = src.ExternalInfoSchemaPartitionsPartition
	}

	if def.DiagnosticsEnabled {
		dst.DiagnosticsEnabled = src.DiagnosticsEnabled
	}

	applyDefinedLintLSPOptions(dst, src, def)
	applyDefinedCostLSPOptions(dst, src, def)
}

func applyDefinedLintLSPOptions(dst, src *LSPOptions, def LSPDefinedFields) {
	if def.RequirePartitionFilterSeverity {
		dst.RequirePartitionFilterSeverity = src.RequirePartitionFilterSeverity
	}

	if def.MissingPartitionFilterSeverity {
		dst.MissingPartitionFilterSeverity = src.MissingPartitionFilterSeverity
	}

	if def.ClusteringFilterSeverity {
		dst.ClusteringFilterSeverity = src.ClusteringFilterSeverity
	}
}

func applyDefinedCostLSPOptions(dst, src *LSPOptions, def LSPDefinedFields) {
	if def.CostEstimationEnabled {
		dst.CostEstimationEnabled = src.CostEstimationEnabled
	}

	if def.CostCodeLensEnabled {
		dst.CostCodeLensEnabled = src.CostCodeLensEnabled
	}

	if def.CostStatusBarEnabled {
		dst.CostStatusBarEnabled = src.CostStatusBarEnabled
	}

	if def.CostHoverEnabled {
		dst.CostHoverEnabled = src.CostHoverEnabled
	}

	if def.CostDiagnosticSeverity {
		dst.CostDiagnosticSeverity = src.CostDiagnosticSeverity
	}

	if def.CostWarningThresholdBytes {
		dst.CostWarningThresholdBytes = src.CostWarningThresholdBytes
	}

	if def.CostWarningThresholdUSD {
		dst.CostWarningThresholdUSD = src.CostWarningThresholdUSD
	}

	if def.CostPricePerTiBUSD {
		dst.CostPricePerTiBUSD = src.CostPricePerTiBUSD
	}

	if def.CostCurrencySymbol {
		dst.CostCurrencySymbol = src.CostCurrencySymbol
	}

	if def.CostDryRunDebounceMs {
		dst.CostDryRunDebounceMs = src.CostDryRunDebounceMs
	}
}

var bqlSuffixes = []string{
	".bql",
	".sql",
	".bql.j2",
	".sql.j2",
	".bql.tpl",
	".sql.tpl",
}

// IsBQLFilename reports whether name has a supported BigQuery SQL or template filename suffix.
func IsBQLFilename(name string) bool {
	if name == "" || strings.HasSuffix(name, "/") || strings.HasSuffix(name, string(filepath.Separator)) {
		return false
	}

	base := filepath.Base(name)
	if base == "." || base == ".." {
		return false
	}

	for _, suffix := range bqlSuffixes {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}

	return false
}

// matchPathFor returns filename relative to baseDir in slash form, or
// filename itself when it lies outside baseDir.
func matchPathFor(baseDir, filename string) string {
	if baseDir != "" {
		if absFile, err := filepath.Abs(filename); err == nil {
			rel, relErr := filepath.Rel(baseDir, absFile)
			if relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return filepath.ToSlash(rel)
			}
		}
	}

	return filepath.ToSlash(filename)
}

func (s compiledStyle) matches(matchPath, baseName string) bool {
	if s.re != nil && s.re.MatchString(matchPath) {
		return true
	}

	if s.include != "" {
		target := baseName
		if strings.Contains(s.include, "/") {
			target = matchPath
		}

		if MatchGlob(s.include, target) {
			return true
		}
	}

	return false
}

// Clone returns a deep copy of o, or nil when o is nil.
func (o *LSPOptions) Clone() *LSPOptions {
	if o == nil {
		return nil
	}

	cp := *o
	cp.SchemaDirs = slices.Clone(o.SchemaDirs)
	cp.ProjectCacheTTLSeconds = NormalizeProjectCacheTTLs(o.ProjectCacheTTLSeconds)

	return &cp
}

func clonePrintOptions(src *formatter.PrintOptions) *formatter.PrintOptions {
	if src == nil {
		return formatter.DefaultPrintOptions()
	}

	return src.Clone()
}

// CloneOrDefaultLSPOptions returns a deep copy of src, or DefaultLSPOptions
// when src is nil.
func CloneOrDefaultLSPOptions(src *LSPOptions) *LSPOptions {
	if src == nil {
		return DefaultLSPOptions()
	}

	return src.Clone()
}

func decodeLSPOptions(
	cfgPath, baseDir string,
	md toml.MetaData,
	lspPrim *toml.Primitive,
) (*LSPOptions, LSPDefinedFields, error) {
	lspOpts := DefaultLSPOptions()
	if lspPrim == nil {
		return lspOpts, LSPDefinedFields{}, nil
	}

	if err := md.PrimitiveDecode(*lspPrim, lspOpts); err != nil {
		return nil, LSPDefinedFields{}, fmt.Errorf("parse config %s: %w", cfgPath, err)
	}

	if err := lspOpts.Validate(); err != nil {
		return nil, LSPDefinedFields{}, fmt.Errorf("config %s: %w", cfgPath, err)
	}

	lspOpts.ProjectCacheTTLSeconds = NormalizeProjectCacheTTLs(lspOpts.ProjectCacheTTLSeconds)

	def := LSPDefinedFields{
		DefaultProject:                        md.IsDefined("lsp", "default_project"),
		DefaultDataset:                        md.IsDefined("lsp", "default_dataset"),
		SchemaDirs:                            md.IsDefined("lsp", "schema_dirs"),
		BigQueryAPIEnabled:                    md.IsDefined("lsp", "bigquery_api_enabled"),
		GcloudPath:                            md.IsDefined("lsp", "gcloud_path"),
		CacheDir:                              md.IsDefined("lsp", "cache_dir"),
		CacheTTLSeconds:                       md.IsDefined("lsp", "cache_ttl_seconds"),
		ProjectCacheTTLSeconds:                md.IsDefined("lsp", "project_cache_ttl_seconds"),
		SemanticRecheckAfterSeconds:           md.IsDefined("lsp", "semantic_recheck_after_seconds"),
		ExternalInfoSchemaColumnsID:           md.IsDefined("lsp", "external_information_schema_columns_id"),
		ExternalInfoSchemaColumnsPartition:    md.IsDefined("lsp", "external_information_schema_columns_partition"),
		ExternalInfoSchemaPartitionsID:        md.IsDefined("lsp", "external_information_schema_partitions_id"),
		ExternalInfoSchemaPartitionsPartition: md.IsDefined("lsp", "external_information_schema_partitions_partition"),
		DiagnosticsEnabled:                    md.IsDefined("lsp", "diagnostics_enabled"),
		RequirePartitionFilterSeverity:        md.IsDefined("lsp", "require_partition_filter_severity"),
		MissingPartitionFilterSeverity:        md.IsDefined("lsp", "missing_partition_filter_severity"),
		ClusteringFilterSeverity:              md.IsDefined("lsp", "clustering_filter_severity"),
		CostEstimationEnabled:                 md.IsDefined("lsp", "cost_estimation_enabled"),
		CostCodeLensEnabled:                   md.IsDefined("lsp", "cost_codelens_enabled"),
		CostStatusBarEnabled:                  md.IsDefined("lsp", "cost_status_bar_enabled"),
		CostHoverEnabled:                      md.IsDefined("lsp", "cost_hover_enabled"),
		CostDiagnosticSeverity:                md.IsDefined("lsp", "cost_diagnostic_severity"),
		CostWarningThresholdBytes:             md.IsDefined("lsp", "cost_warning_threshold_bytes"),
		CostWarningThresholdUSD:               md.IsDefined("lsp", "cost_warning_threshold_usd"),
		CostPricePerTiBUSD:                    md.IsDefined("lsp", "cost_price_per_tib_usd"),
		CostCurrencySymbol:                    md.IsDefined("lsp", "cost_currency_symbol"),
		CostDryRunDebounceMs:                  md.IsDefined("lsp", "cost_dry_run_debounce_ms"),
	}

	ResolveLSPPaths(lspOpts, baseDir)

	return lspOpts, def, nil
}

// ResolveLSPPaths resolves relative SchemaDirs and CacheDir entries against baseDir.
func ResolveLSPPaths(opts *LSPOptions, baseDir string) {
	if baseDir == "" || opts == nil {
		return
	}

	for i, dir := range opts.SchemaDirs {
		if !filepath.IsAbs(dir) {
			opts.SchemaDirs[i] = filepath.Join(baseDir, dir)
		}
	}

	if opts.CacheDir != "" && !filepath.IsAbs(opts.CacheDir) {
		opts.CacheDir = filepath.Join(baseDir, opts.CacheDir)
	}
}
