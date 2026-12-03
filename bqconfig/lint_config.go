package bqconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/BurntSushi/toml"
)

const (
	defaultMaxFixIterations = 32
	maxAllowedFixIterations = 100
	defaultCacheMaxMB       = 256
)

// ErrInvalidLintOption is returned when a [lint] setting has an invalid value.
var ErrInvalidLintOption = errors.New("invalid lint option")

// Canonical rule codes and slugs for legacy [lsp] severity bridging.
const (
	RuleCodeBQP001 = "BQP001"
	RuleCodeBQP002 = "BQP002"
	RuleCodeBQP003 = "BQP003"

	SlugRequirePartitionFilter       = "require-partition-filter"
	LegacySlugRequirePartitionFilter = "require_partition_filter"
	SlugMissingPartitionFilter       = "missing-partition-filter"
	LegacySlugMissingPartitionFilter = "missing_partition_filter"
	SlugClusteringFilter             = "clustering-filter"
	LegacySlugClusteringFilter       = "clustering_filter"
)

// ParseSeverity trims and lowercases raw and validates it as a Severity.
func ParseSeverity(raw string) (Severity, error) {
	sev := Severity(strings.ToLower(strings.TrimSpace(raw)))
	if !sev.IsValid() {
		return "", fmt.Errorf("invalid severity %q: %w", raw, ErrInvalidLintOption)
	}

	return sev, nil
}

// ResolveMode controls catalog/schema resolution: "false" | "true" | "auto".
type ResolveMode string

// Supported ResolveMode values.
const (
	ResolveModeFalse ResolveMode = "false"
	ResolveModeTrue  ResolveMode = "true"
	ResolveModeAuto  ResolveMode = "auto"
)

func isValidResolveMode(m ResolveMode) bool {
	switch m {
	case ResolveModeFalse, ResolveModeTrue, ResolveModeAuto:
		return true
	default:
		return false
	}
}

// UnmarshalTOML decodes a TOML boolean or "auto"/"true"/"false" string into ResolveMode.
func (m *ResolveMode) UnmarshalTOML(data any) error {
	switch v := data.(type) {
	case bool:
		if v {
			*m = ResolveModeTrue
		} else {
			*m = ResolveModeFalse
		}

		return nil
	case string:
		norm := ResolveMode(strings.ToLower(strings.TrimSpace(v)))
		if !isValidResolveMode(norm) {
			return fmt.Errorf("resolve=%q: %w", v, ErrInvalidLintOption)
		}

		*m = norm

		return nil
	default:
		return fmt.Errorf("resolve must be boolean or \"auto\", got %T: %w", data, ErrInvalidLintOption)
	}
}

// UnmarshalJSON decodes a JSON boolean or string into ResolveMode.
func (m *ResolveMode) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return fmt.Errorf("resolve must not be null: %w", ErrInvalidLintOption)
	}

	var b bool
	if err := json.Unmarshal(data, &b); err == nil {
		if b {
			*m = ResolveModeTrue
		} else {
			*m = ResolveModeFalse
		}

		return nil
	}

	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		norm := ResolveMode(strings.ToLower(strings.TrimSpace(s)))
		if !isValidResolveMode(norm) {
			return fmt.Errorf("resolve=%q: %w", s, ErrInvalidLintOption)
		}

		*m = norm

		return nil
	}

	return fmt.Errorf("resolve must be boolean or \"auto\": %w", ErrInvalidLintOption)
}

// FormatAfterFixMode controls bqfmt reformatting after autofix: "auto" | "true" | "false".
type FormatAfterFixMode string

// Supported FormatAfterFixMode values.
const (
	FormatAfterFixAuto  FormatAfterFixMode = "auto"
	FormatAfterFixTrue  FormatAfterFixMode = "true"
	FormatAfterFixFalse FormatAfterFixMode = "false"
)

func isValidFormatAfterFixMode(m FormatAfterFixMode) bool {
	switch m {
	case FormatAfterFixAuto, FormatAfterFixTrue, FormatAfterFixFalse:
		return true
	default:
		return false
	}
}

// ParseFormatAfterFixMode trims, lowercases, and validates a format_after_fix value.
func ParseFormatAfterFixMode(raw string) (FormatAfterFixMode, error) {
	norm := FormatAfterFixMode(strings.ToLower(strings.TrimSpace(raw)))
	if !isValidFormatAfterFixMode(norm) {
		return "", fmt.Errorf("invalid format_after_fix %q (expected auto, true, or false): %w", raw, ErrInvalidLintOption)
	}

	return norm, nil
}

// UnmarshalTOML decodes a TOML boolean or "auto"/"true"/"false" string into FormatAfterFixMode.
func (m *FormatAfterFixMode) UnmarshalTOML(data any) error {
	switch v := data.(type) {
	case bool:
		if v {
			*m = FormatAfterFixTrue
		} else {
			*m = FormatAfterFixFalse
		}

		return nil
	case string:
		norm := FormatAfterFixMode(strings.ToLower(strings.TrimSpace(v)))
		if !isValidFormatAfterFixMode(norm) {
			return fmt.Errorf("format_after_fix=%q: %w", v, ErrInvalidLintOption)
		}

		*m = norm

		return nil
	default:
		return fmt.Errorf("format_after_fix must be boolean or \"auto\", got %T: %w", data, ErrInvalidLintOption)
	}
}

// UnmarshalJSON decodes a JSON boolean or string into FormatAfterFixMode.
func (m *FormatAfterFixMode) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return fmt.Errorf("format_after_fix must not be null: %w", ErrInvalidLintOption)
	}

	var b bool
	if err := json.Unmarshal(data, &b); err == nil {
		if b {
			*m = FormatAfterFixTrue
		} else {
			*m = FormatAfterFixFalse
		}

		return nil
	}

	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		norm := FormatAfterFixMode(strings.ToLower(strings.TrimSpace(s)))
		if !isValidFormatAfterFixMode(norm) {
			return fmt.Errorf("format_after_fix=%q: %w", s, ErrInvalidLintOption)
		}

		*m = norm

		return nil
	}

	return fmt.Errorf("format_after_fix must be boolean or \"auto\": %w", ErrInvalidLintOption)
}

// RuleOptions holds normalized per-rule configuration values from [lint.rules.*].
type RuleOptions map[string]any

// Bool returns a boolean rule option value if present and boolean-typed.
func (r RuleOptions) Bool(key string) (bool, bool) {
	if r == nil {
		return false, false
	}

	v, ok := r[key]
	if !ok {
		return false, false
	}

	b, ok := v.(bool)

	return b, ok
}

// Int returns an integer rule option value if present and numeric.
func (r RuleOptions) Int(key string) (int, bool) {
	if r == nil {
		return 0, false
	}

	v, ok := r[key]
	if !ok {
		return 0, false
	}

	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

// String returns a string rule option value if present and string-typed.
func (r RuleOptions) String(key string) (string, bool) {
	if r == nil {
		return "", false
	}

	v, ok := r[key]
	if !ok {
		return "", false
	}

	s, ok := v.(string)

	return s, ok
}

// Strings returns a cloned string slice rule option value if present.
func (r RuleOptions) Strings(key string) ([]string, bool) {
	if r == nil {
		return nil, false
	}

	v, ok := r[key]
	if !ok {
		return nil, false
	}

	switch typed := v.(type) {
	case []string:
		return slices.Clone(typed), true
	case []any:
		out := make([]string, 0, len(typed))
		for _, elem := range typed {
			s, isStr := elem.(string)
			if !isStr {
				return nil, false
			}

			out = append(out, s)
		}

		return out, true
	default:
		return nil, false
	}
}

// LintOptions configures linting behavior ([lint] table in .bqlang/config.toml).
type LintOptions struct {
	Enabled          bool                   `toml:"enabled" json:"enabled"`
	Resolve          ResolveMode            `toml:"resolve" json:"resolve"`
	Select           []string               `toml:"select" json:"select"`
	ExtendSelect     []string               `toml:"extend_select" json:"extend_select"`
	Ignore           []string               `toml:"ignore" json:"ignore"`
	ExtendIgnore     []string               `toml:"extend_ignore" json:"extend_ignore"`
	Fixable          []string               `toml:"fixable" json:"fixable"`
	Unfixable        []string               `toml:"unfixable" json:"unfixable"`
	UnsafeFixes      bool                   `toml:"unsafe_fixes" json:"unsafe_fixes"`
	FormatAfterFix   FormatAfterFixMode     `toml:"format_after_fix" json:"format_after_fix"`
	MaxFixIterations int                    `toml:"max_fix_iterations" json:"max_fix_iterations"`
	RespectGitignore bool                   `toml:"respect_gitignore" json:"respect_gitignore"`
	Exclude          []string               `toml:"exclude" json:"exclude"`
	ExtendExclude    []string               `toml:"extend_exclude" json:"extend_exclude"`
	Cache            bool                   `toml:"cache" json:"cache"`
	CacheDir         string                 `toml:"cache_dir" json:"cache_dir"`
	CacheMaxMB       int                    `toml:"cache_max_mb" json:"cache_max_mb"`
	FailOn           Severity               `toml:"fail_on" json:"fail_on"`
	Preview          bool                   `toml:"preview" json:"preview"`
	Severity         map[string]Severity    `toml:"severity" json:"severity"`
	PerFileIgnores   map[string][]string    `toml:"per_file_ignores" json:"per_file_ignores"`
	Rules            map[string]RuleOptions `toml:"rules" json:"rules"`
}

// DefaultLintOptions returns the default [lint] configuration.
func DefaultLintOptions() *LintOptions {
	return &LintOptions{
		Enabled:          true,
		Resolve:          ResolveModeFalse,
		Select:           []string{"DEFAULT"},
		Fixable:          []string{"ALL"},
		UnsafeFixes:      false,
		FormatAfterFix:   FormatAfterFixAuto,
		MaxFixIterations: defaultMaxFixIterations,
		RespectGitignore: true,
		Cache:            true,
		CacheDir:         defaultCacheDir(),
		CacheMaxMB:       defaultCacheMaxMB,
		FailOn:           SeverityWarning,
		Preview:          false,
	}
}

// RuleConfig returns the RuleOptions for codeOrSlug (or family like "bqn"), if configured.
func (o *LintOptions) RuleConfig(codeOrSlug string) (RuleOptions, bool) {
	if o == nil || len(o.Rules) == 0 {
		return nil, false
	}

	key := normalizeRuleConfigKey(codeOrSlug)
	if key == "" {
		return nil, false
	}

	if opts, ok := o.Rules[key]; ok {
		return opts, true
	}

	if opts, ok := o.Rules[strings.ToUpper(key)]; ok {
		return opts, true
	}

	for rawKey, opts := range o.Rules {
		if normalizeRuleConfigKey(rawKey) == key {
			return opts, true
		}
	}

	return nil, false
}

// LintDefinedFields tracks which [lint] fields were explicitly specified in a
// config file or client payload so hierarchical and per-field precedence apply.
type LintDefinedFields struct {
	Section          bool
	Enabled          bool
	Resolve          bool
	Select           bool
	ExtendSelect     bool
	Ignore           bool
	ExtendIgnore     bool
	Fixable          bool
	Unfixable        bool
	UnsafeFixes      bool
	FormatAfterFix   bool
	MaxFixIterations bool
	RespectGitignore bool
	Exclude          bool
	ExtendExclude    bool
	Cache            bool
	CacheDir         bool
	CacheMaxMB       bool
	FailOn           bool
	Preview          bool
	Severity         bool
	PerFileIgnores   bool
	Rules            bool
}

// Any reports whether at least one [lint] option field was explicitly defined.
// Section presence alone (an empty [lint] table) returns false.
func (d LintDefinedFields) Any() bool {
	return d.anySelectionField() || d.anyBehaviorField() || d.anyMapField()
}

func (d LintDefinedFields) anySelectionField() bool {
	return d.Enabled ||
		d.Resolve ||
		d.Select ||
		d.ExtendSelect ||
		d.Ignore ||
		d.ExtendIgnore ||
		d.Fixable ||
		d.Unfixable ||
		d.UnsafeFixes
}

func (d LintDefinedFields) anyBehaviorField() bool {
	return d.FormatAfterFix ||
		d.MaxFixIterations ||
		d.RespectGitignore ||
		d.Exclude ||
		d.ExtendExclude ||
		d.Cache ||
		d.CacheDir ||
		d.CacheMaxMB ||
		d.FailOn ||
		d.Preview
}

func (d LintDefinedFields) anyMapField() bool {
	return d.Severity || d.PerFileIgnores || d.Rules
}

// Validate checks that all LintOptions fields hold valid values.
func (o *LintOptions) Validate() error {
	if o == nil {
		return nil
	}

	if err := o.validateScalars(); err != nil {
		return err
	}

	if err := o.validateLists(); err != nil {
		return err
	}

	return o.validateMaps()
}

func (o *LintOptions) validateScalars() error {
	if !isValidResolveMode(o.Resolve) {
		return fmt.Errorf("Validate resolve=%q: %w", o.Resolve, ErrInvalidLintOption)
	}

	if !isValidFormatAfterFixMode(o.FormatAfterFix) {
		return fmt.Errorf("Validate format_after_fix=%q: %w", o.FormatAfterFix, ErrInvalidLintOption)
	}

	if o.MaxFixIterations < 1 || o.MaxFixIterations > maxAllowedFixIterations {
		return fmt.Errorf("Validate max_fix_iterations=%d (must be between 1 and %d): %w", o.MaxFixIterations, maxAllowedFixIterations, ErrInvalidLintOption)
	}

	if o.CacheMaxMB < 0 {
		return fmt.Errorf("Validate cache_max_mb=%d: %w", o.CacheMaxMB, ErrInvalidLintOption)
	}

	if !o.FailOn.IsValid() {
		return fmt.Errorf("Validate fail_on=%q: %w", o.FailOn, ErrInvalidLintOption)
	}

	return nil
}

func (o *LintOptions) validateLists() error {
	nonGlobLists := []struct {
		name string
		vals []string
	}{
		{"select", o.Select},
		{"extend_select", o.ExtendSelect},
		{"ignore", o.Ignore},
		{"extend_ignore", o.ExtendIgnore},
		{"fixable", o.Fixable},
		{"unfixable", o.Unfixable},
	}

	for _, item := range nonGlobLists {
		if err := validateNonEmptyStrings(item.name, item.vals); err != nil {
			return err
		}

		if err := ValidateRuleSelectors(item.name, item.vals); err != nil {
			return fmt.Errorf("Validate %w", err)
		}
	}

	if err := validateGlobList("exclude", o.Exclude); err != nil {
		return err
	}

	return validateGlobList("extend_exclude", o.ExtendExclude)
}

func validateNonEmptyStrings(field string, vals []string) error {
	for i, s := range vals {
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("Validate %s[%d]=%q: %w", field, i, s, ErrInvalidLintOption)
		}
	}

	return nil
}

func validateGlobList(field string, patterns []string) error {
	for i, pat := range patterns {
		if err := ValidateGlob(pat); err != nil {
			return fmt.Errorf("Validate %s[%d]: %w", field, i, err)
		}
	}

	return nil
}

func (o *LintOptions) validateMaps() error {
	for ruleSel, sev := range o.Severity {
		if strings.TrimSpace(ruleSel) == "" {
			return fmt.Errorf("Validate severity[%q]: %w", ruleSel, ErrInvalidLintOption)
		}

		if !sev.IsValid() {
			return fmt.Errorf("Validate severity[%q]=%q: %w", ruleSel, sev, ErrInvalidLintOption)
		}

		// A rule can belong to several rule sets, so a rule set key could
		// give it two severities with no order between them.
		if isRulePresetSelector(ruleSel) {
			return fmt.Errorf("Validate severity[%q]: rule sets are not severity keys; use a rule code, prefix, or ALL: %w",
				ruleSel, ErrInvalidLintOption)
		}
	}

	if err := validatePerFileIgnores(o.PerFileIgnores); err != nil {
		return err
	}

	return validateRulesMap(o.Rules)
}

func validatePerFileIgnores(ignores map[string][]string) error {
	for pat, rules := range ignores {
		if err := ValidateGlob(pat); err != nil {
			return fmt.Errorf("Validate per_file_ignores[%q]: %w", pat, err)
		}

		if len(rules) == 0 {
			return fmt.Errorf("Validate per_file_ignores[%q] empty rule list: %w", pat, ErrInvalidLintOption)
		}

		if err := validateNonEmptyStrings("per_file_ignores["+pat+"]", rules); err != nil {
			return err
		}

		if err := ValidateRuleSelectors("per_file_ignores["+pat+"]", rules); err != nil {
			return fmt.Errorf("Validate %w", err)
		}
	}

	return nil
}

func validateRulesMap(rules map[string]RuleOptions) error {
	for rawKey, opts := range rules {
		key := strings.TrimSpace(rawKey)
		if key == "" {
			return fmt.Errorf("Validate rules[%q]: %w", rawKey, ErrInvalidLintOption)
		}

		spec, ok := lookupRuleSchema(key)
		if !ok {
			return fmt.Errorf("Validate rules[%q] unknown rule: %w", rawKey, ErrInvalidLintOption)
		}

		if spec.validateMap != nil {
			if err := spec.validateMap(opts); err != nil {
				return fmt.Errorf("Validate rules[%q]: %w", rawKey, err)
			}
		}
	}

	return nil
}

// rawLintOptions mirrors LintOptions for two-phase TOML primitive decoding.
type rawLintOptions struct {
	Enabled          bool                      `toml:"enabled"`
	Resolve          ResolveMode               `toml:"resolve"`
	Select           []string                  `toml:"select"`
	ExtendSelect     []string                  `toml:"extend_select"`
	Ignore           []string                  `toml:"ignore"`
	ExtendIgnore     []string                  `toml:"extend_ignore"`
	Fixable          []string                  `toml:"fixable"`
	Unfixable        []string                  `toml:"unfixable"`
	UnsafeFixes      bool                      `toml:"unsafe_fixes"`
	FormatAfterFix   FormatAfterFixMode        `toml:"format_after_fix"`
	MaxFixIterations int                       `toml:"max_fix_iterations"`
	RespectGitignore bool                      `toml:"respect_gitignore"`
	Exclude          []string                  `toml:"exclude"`
	ExtendExclude    []string                  `toml:"extend_exclude"`
	Cache            bool                      `toml:"cache"`
	CacheDir         string                    `toml:"cache_dir"`
	CacheMaxMB       int                       `toml:"cache_max_mb"`
	FailOn           string                    `toml:"fail_on"`
	Preview          bool                      `toml:"preview"`
	Severity         map[string]string         `toml:"severity"`
	PerFileIgnores   map[string][]string       `toml:"per_file_ignores"`
	Rules            map[string]toml.Primitive `toml:"rules"`
}

func newRawLintOptions(def *LintOptions) rawLintOptions {
	return rawLintOptions{
		Enabled:          def.Enabled,
		Resolve:          def.Resolve,
		Select:           slices.Clone(def.Select),
		Fixable:          slices.Clone(def.Fixable),
		UnsafeFixes:      def.UnsafeFixes,
		FormatAfterFix:   def.FormatAfterFix,
		MaxFixIterations: def.MaxFixIterations,
		RespectGitignore: def.RespectGitignore,
		Cache:            def.Cache,
		CacheDir:         def.CacheDir,
		CacheMaxMB:       def.CacheMaxMB,
		FailOn:           string(def.FailOn),
		Preview:          def.Preview,
	}
}

func decodeLintOptions(
	cfgPath, baseDir string,
	md toml.MetaData,
	lintPrim *toml.Primitive,
) (*LintOptions, LintDefinedFields, error) {
	opts := DefaultLintOptions()
	if lintPrim == nil {
		return opts, LintDefinedFields{}, nil
	}

	raw := newRawLintOptions(opts)
	if err := md.PrimitiveDecode(*lintPrim, &raw); err != nil {
		if !errors.Is(err, ErrInvalidLintOption) && strings.Contains(err.Error(), ErrInvalidLintOption.Error()) {
			return nil, LintDefinedFields{}, fmt.Errorf("parse config %s: %w: %w", cfgPath, err, ErrInvalidLintOption)
		}

		return nil, LintDefinedFields{}, fmt.Errorf("parse config %s: %w", cfgPath, err)
	}

	failOn, err := ParseSeverity(raw.FailOn)
	if err != nil {
		return nil, LintDefinedFields{}, fmt.Errorf("config %s fail_on: %w", cfgPath, err)
	}

	var sevMap map[string]Severity
	if len(raw.Severity) > 0 {
		sevMap, err = normalizeSeverityMap(raw.Severity)
		if err != nil {
			return nil, LintDefinedFields{}, fmt.Errorf("config %s severity: %w", cfgPath, err)
		}
	}

	var ignoresMap map[string][]string
	if len(raw.PerFileIgnores) > 0 {
		ignoresMap, err = normalizePerFileIgnores(raw.PerFileIgnores)
		if err != nil {
			return nil, LintDefinedFields{}, fmt.Errorf("config %s per_file_ignores: %w", cfgPath, err)
		}
	}

	var rulesMap map[string]RuleOptions
	if len(raw.Rules) > 0 {
		rulesMap, err = decodeRuleTables(md, raw.Rules)
		if err != nil {
			return nil, LintDefinedFields{}, fmt.Errorf("config %s rules: %w", cfgPath, err)
		}
	}

	opts = &LintOptions{
		Enabled:          raw.Enabled,
		Resolve:          raw.Resolve,
		Select:           normalizeStringList(raw.Select),
		ExtendSelect:     normalizeStringList(raw.ExtendSelect),
		Ignore:           normalizeStringList(raw.Ignore),
		ExtendIgnore:     normalizeStringList(raw.ExtendIgnore),
		Fixable:          normalizeStringList(raw.Fixable),
		Unfixable:        normalizeStringList(raw.Unfixable),
		UnsafeFixes:      raw.UnsafeFixes,
		FormatAfterFix:   raw.FormatAfterFix,
		MaxFixIterations: raw.MaxFixIterations,
		RespectGitignore: raw.RespectGitignore,
		Exclude:          normalizeGlobList(raw.Exclude),
		ExtendExclude:    normalizeGlobList(raw.ExtendExclude),
		Cache:            raw.Cache,
		CacheDir:         raw.CacheDir,
		CacheMaxMB:       raw.CacheMaxMB,
		FailOn:           failOn,
		Preview:          raw.Preview,
		Severity:         sevMap,
		PerFileIgnores:   ignoresMap,
		Rules:            rulesMap,
	}

	if verr := opts.Validate(); verr != nil {
		return nil, LintDefinedFields{}, fmt.Errorf("config %s: %w", cfgPath, verr)
	}

	ResolveLintPaths(opts, baseDir)

	return opts, collectLintDefinedFields(md), nil
}

func collectLintDefinedFields(md toml.MetaData) LintDefinedFields {
	return LintDefinedFields{
		Section:          md.IsDefined("lint"),
		Enabled:          md.IsDefined("lint", "enabled"),
		Resolve:          md.IsDefined("lint", "resolve"),
		Select:           md.IsDefined("lint", "select"),
		ExtendSelect:     md.IsDefined("lint", "extend_select"),
		Ignore:           md.IsDefined("lint", "ignore"),
		ExtendIgnore:     md.IsDefined("lint", "extend_ignore"),
		Fixable:          md.IsDefined("lint", "fixable"),
		Unfixable:        md.IsDefined("lint", "unfixable"),
		UnsafeFixes:      md.IsDefined("lint", "unsafe_fixes"),
		FormatAfterFix:   md.IsDefined("lint", "format_after_fix"),
		MaxFixIterations: md.IsDefined("lint", "max_fix_iterations"),
		RespectGitignore: md.IsDefined("lint", "respect_gitignore"),
		Exclude:          md.IsDefined("lint", "exclude"),
		ExtendExclude:    md.IsDefined("lint", "extend_exclude"),
		Cache:            md.IsDefined("lint", "cache"),
		CacheDir:         md.IsDefined("lint", "cache_dir"),
		CacheMaxMB:       md.IsDefined("lint", "cache_max_mb"),
		FailOn:           md.IsDefined("lint", "fail_on"),
		Preview:          md.IsDefined("lint", "preview"),
		Severity:         md.IsDefined("lint", "severity"),
		PerFileIgnores:   md.IsDefined("lint", "per_file_ignores"),
		Rules:            md.IsDefined("lint", "rules"),
	}
}

func normalizeStringList(src []string) []string {
	if src == nil {
		return nil
	}

	out := make([]string, len(src))
	for i, s := range src {
		out[i] = strings.TrimSpace(s)
	}

	return out
}

func normalizeGlobList(src []string) []string {
	if src == nil {
		return nil
	}

	out := make([]string, len(src))
	for i, s := range src {
		out[i] = normalizeGlobPattern(s)
	}

	return out
}

// NormalizeSeverityMap parses severity values and canonicalizes their rule
// keys as [lint.severity] does, rejecting empty and duplicate keys.
func NormalizeSeverityMap(raw map[string]string) (map[string]Severity, error) {
	return normalizeSeverityMap(raw)
}

func normalizeSeverityMap(raw map[string]string) (map[string]Severity, error) {
	out := make(map[string]Severity, len(raw))
	for rawKey, rawSev := range raw {
		trimmedKey := strings.TrimSpace(rawKey)
		if trimmedKey == "" {
			return nil, fmt.Errorf("empty severity key %q: %w", rawKey, ErrInvalidLintOption)
		}

		normKey := CanonicalRuleCode(trimmedKey)
		sev, err := ParseSeverity(rawSev)
		if err != nil {
			return nil, fmt.Errorf("key %q: %w", rawKey, err)
		}

		if _, exists := out[normKey]; exists {
			return nil, fmt.Errorf("duplicate severity key %q (%s): %w", rawKey, normKey, ErrInvalidLintOption)
		}

		out[normKey] = sev
	}

	return out, nil
}

func normalizePerFileIgnores(raw map[string][]string) (map[string][]string, error) {
	out := make(map[string][]string, len(raw))
	for rawPat, rules := range raw {
		pat := normalizeGlobPattern(rawPat)
		if pat == "" {
			return nil, fmt.Errorf("empty per_file_ignores pattern %q: %w", rawPat, ErrInvalidLintOption)
		}

		if _, exists := out[pat]; exists {
			return nil, fmt.Errorf("duplicate per_file_ignores pattern %q: %w", rawPat, ErrInvalidLintOption)
		}

		out[pat] = normalizeStringList(rules)
	}

	return out, nil
}

func decodeRuleTables(md toml.MetaData, rawRules map[string]toml.Primitive) (map[string]RuleOptions, error) {
	out := make(map[string]RuleOptions, len(rawRules))
	for rawKey, prim := range rawRules {
		trimmed := strings.TrimSpace(rawKey)
		if trimmed == "" {
			return nil, fmt.Errorf("empty rule key %q: %w", rawKey, ErrInvalidLintOption)
		}

		spec, ok := lookupRuleSchema(trimmed)
		if !ok {
			return nil, fmt.Errorf("unknown rule %q: %w", rawKey, ErrInvalidLintOption)
		}

		if _, dup := out[spec.canonicalKey]; dup {
			return nil, fmt.Errorf("duplicate rule section %q (%s): %w", rawKey, spec.canonicalKey, ErrInvalidLintOption)
		}

		ruleOpts, err := decodeSingleRuleTable(md, rawKey, prim, spec)
		if err != nil {
			return nil, fmt.Errorf("rule %q: %w", rawKey, err)
		}

		out[spec.canonicalKey] = ruleOpts
	}

	return out, nil
}

func decodeSingleRuleTable(
	md toml.MetaData,
	rawKey string,
	prim toml.Primitive,
	spec ruleSchema,
) (RuleOptions, error) {
	if spec.decode == nil {
		var empty struct{}
		if err := md.PrimitiveDecode(prim, &empty); err != nil {
			return nil, err
		}

		return RuleOptions{}, nil
	}

	return spec.decode(md, rawKey, prim)
}

// ResolveLintPaths resolves a non-empty relative CacheDir against baseDir.
func ResolveLintPaths(opts *LintOptions, baseDir string) {
	if baseDir == "" || opts == nil {
		return
	}

	if opts.CacheDir != "" && !filepath.IsAbs(opts.CacheDir) {
		opts.CacheDir = filepath.Join(baseDir, opts.CacheDir)
	}
}

// Clone returns a deep copy of o, or nil when o is nil.
func (o *LintOptions) Clone() *LintOptions {
	if o == nil {
		return nil
	}

	cp := *o
	cp.Select = slices.Clone(o.Select)
	cp.ExtendSelect = slices.Clone(o.ExtendSelect)
	cp.Ignore = slices.Clone(o.Ignore)
	cp.ExtendIgnore = slices.Clone(o.ExtendIgnore)
	cp.Fixable = slices.Clone(o.Fixable)
	cp.Unfixable = slices.Clone(o.Unfixable)
	cp.Exclude = slices.Clone(o.Exclude)
	cp.ExtendExclude = slices.Clone(o.ExtendExclude)
	cp.Severity = maps.Clone(o.Severity)
	cp.PerFileIgnores = clonePerFileIgnores(o.PerFileIgnores)
	cp.Rules = cloneRulesMap(o.Rules)

	return &cp
}

func cloneLintOptions(src *LintOptions) *LintOptions {
	if src == nil {
		return DefaultLintOptions()
	}

	return src.Clone()
}

func clonePerFileIgnores(src map[string][]string) map[string][]string {
	if src == nil {
		return nil
	}

	out := make(map[string][]string, len(src))
	for k, v := range src {
		out[k] = slices.Clone(v)
	}

	return out
}

func cloneRulesMap(src map[string]RuleOptions) map[string]RuleOptions {
	if src == nil {
		return nil
	}

	out := make(map[string]RuleOptions, len(src))
	for k, v := range src {
		out[k] = cloneRuleOptions(v)
	}

	return out
}

func cloneRuleOptions(src RuleOptions) RuleOptions {
	if src == nil {
		return nil
	}

	out := make(RuleOptions, len(src))
	for k, v := range src {
		out[k] = cloneRuleOptValue(v)
	}

	return out
}

func cloneRuleOptValue(v any) any {
	switch typed := v.(type) {
	case []string:
		return slices.Clone(typed)
	case []any:
		return slices.Clone(typed)
	default:
		return v
	}
}

// MergeLintOptions layers fileOpts (higher priority, per fileDefined) over
// clientOpts (editor/extension settings, per clientDefined) over DefaultLintOptions.
func MergeLintOptions(
	fileOpts *LintOptions,
	fileDefined LintDefinedFields,
	clientOpts *LintOptions,
	clientDefined LintDefinedFields,
) *LintOptions {
	if clientOpts == nil || !clientDefined.Any() {
		return cloneLintOptions(fileOpts)
	}

	return MergeLintOptionsOver(DefaultLintOptions(), fileOpts, fileDefined, clientOpts, clientDefined)
}

// MergeLintOptionsOver layers fileOpts (higher priority, per fileDefined) over
// clientOpts (per clientDefined) over base instead of DefaultLintOptions.
func MergeLintOptionsOver(
	base *LintOptions,
	fileOpts *LintOptions,
	fileDefined LintDefinedFields,
	clientOpts *LintOptions,
	clientDefined LintDefinedFields,
) *LintOptions {
	out := cloneLintOptions(base)
	if clientOpts != nil && clientDefined.Any() {
		applyDefinedLintOptions(out, clientOpts, clientDefined)
	}

	if fileOpts != nil && fileDefined.Any() {
		applyDefinedLintOptions(out, fileOpts, fileDefined)
	}

	return out
}

// MergeLintHierarchy merges a child .bqlang/config.toml [lint] configuration over a
// parent ancestor's [lint] configuration, rebasing directory-relative exclude
// and per_file_ignores globs from parentBaseDir to childBaseDir.
func MergeLintHierarchy(
	parent *LintOptions,
	child *LintOptions,
	childDefined LintDefinedFields,
	parentBaseDir string,
	childBaseDir string,
) *LintOptions {
	rebased := rebaseLintOptions(parent, parentBaseDir, childBaseDir)

	return MergeLintOptionsOver(rebased, child, childDefined, nil, LintDefinedFields{})
}

func mergeLintDefinedFields(a, b LintDefinedFields) LintDefinedFields {
	out := a
	mergeLintDefinedSelection(&out, b)
	mergeLintDefinedBehavior(&out, b)

	out.Section = out.Section || b.Section
	out.Severity = out.Severity || b.Severity
	out.PerFileIgnores = out.PerFileIgnores || b.PerFileIgnores
	out.Rules = out.Rules || b.Rules

	return out
}

func mergeLintDefinedSelection(dst *LintDefinedFields, src LintDefinedFields) {
	dst.Enabled = dst.Enabled || src.Enabled
	dst.Resolve = dst.Resolve || src.Resolve
	dst.Select = dst.Select || src.Select
	dst.ExtendSelect = dst.ExtendSelect || src.ExtendSelect
	dst.Ignore = dst.Ignore || src.Ignore
	dst.ExtendIgnore = dst.ExtendIgnore || src.ExtendIgnore
	dst.Fixable = dst.Fixable || src.Fixable
	dst.Unfixable = dst.Unfixable || src.Unfixable
	dst.UnsafeFixes = dst.UnsafeFixes || src.UnsafeFixes
}

func mergeLintDefinedBehavior(dst *LintDefinedFields, src LintDefinedFields) {
	dst.FormatAfterFix = dst.FormatAfterFix || src.FormatAfterFix
	dst.MaxFixIterations = dst.MaxFixIterations || src.MaxFixIterations
	dst.RespectGitignore = dst.RespectGitignore || src.RespectGitignore
	dst.Exclude = dst.Exclude || src.Exclude
	dst.ExtendExclude = dst.ExtendExclude || src.ExtendExclude
	dst.Cache = dst.Cache || src.Cache
	dst.CacheDir = dst.CacheDir || src.CacheDir
	dst.CacheMaxMB = dst.CacheMaxMB || src.CacheMaxMB
	dst.FailOn = dst.FailOn || src.FailOn
	dst.Preview = dst.Preview || src.Preview
}

func rebaseLintOptions(src *LintOptions, fromBaseDir, toBaseDir string) *LintOptions {
	out := cloneLintOptions(src)
	if fromBaseDir == "" || toBaseDir == "" || fromBaseDir == toBaseDir {
		return out
	}

	relChild, err := filepath.Rel(fromBaseDir, toBaseDir)
	if err != nil {
		return out
	}

	relSlash := strings.ReplaceAll(filepath.ToSlash(filepath.Clean(relChild)), "\\", "/")
	if relSlash == "." || relSlash == ".." || strings.HasPrefix(relSlash, "../") {
		return out
	}

	dirSegs := strings.Split(relSlash, "/")
	out.Exclude = rebaseGlobSlice(out.Exclude, dirSegs)
	out.ExtendExclude = rebaseGlobSlice(out.ExtendExclude, dirSegs)

	if len(out.PerFileIgnores) > 0 {
		rebasedIgnores := make(map[string][]string, len(out.PerFileIgnores))
		for pat, rules := range out.PerFileIgnores {
			for _, rebasedPat := range rebaseGlob(pat, dirSegs) {
				rebasedIgnores[rebasedPat] = appendUniqueStrings(rebasedIgnores[rebasedPat], rules)
			}
		}

		out.PerFileIgnores = rebasedIgnores
	}

	return out
}

func rebaseGlobSlice(patterns, dirSegs []string) []string {
	if patterns == nil {
		return nil
	}

	var out []string
	for _, pat := range patterns {
		out = appendUniqueStrings(out, rebaseGlob(pat, dirSegs))
	}

	return out
}

func rebaseGlob(pattern string, dirSegs []string) []string {
	norm := normalizeGlobPattern(pattern)
	if norm == "" {
		return nil
	}

	if isAbsSlashPath(norm) {
		return []string{norm}
	}

	patSegs := collapseDoubleStars(strings.Split(norm, "/"))

	return rebaseGlobSegments(patSegs, dirSegs)
}

type globRebaser struct {
	patSegs []string
	dirSegs []string
	memo    map[[2]int][]string
}

func rebaseGlobSegments(patSegs, dirSegs []string) []string {
	r := globRebaser{
		patSegs: patSegs,
		dirSegs: dirSegs,
		memo:    make(map[[2]int][]string),
	}

	return r.visit(0, 0)
}

func (r *globRebaser) visit(pi, di int) []string {
	if di >= len(r.dirSegs) {
		if pi >= len(r.patSegs) {
			return nil
		}

		return []string{strings.Join(r.patSegs[pi:], "/")}
	}

	if pi >= len(r.patSegs) {
		return nil
	}

	key := [2]int{pi, di}
	if cached, ok := r.memo[key]; ok {
		return cached
	}

	var out []string
	switch {
	case r.patSegs[pi] == "**":
		out = r.visitDoubleStar(pi, di)
	case matchSegment(r.patSegs[pi], r.dirSegs[di]):
		out = r.visit(pi+1, di+1)
	}

	r.memo[key] = out

	return out
}

func (r *globRebaser) visitDoubleStar(pi, di int) []string {
	if pi+1 >= len(r.patSegs) {
		return []string{"**"}
	}

	out := []string{strings.Join(r.patSegs[pi:], "/")}
	for i := di; i < len(r.dirSegs); i++ {
		if matchSegment(r.patSegs[pi+1], r.dirSegs[i]) {
			out = appendUniqueStrings(out, r.visit(pi+2, i+1))
		}
	}

	return out
}

func applyDefinedLintOptions(dst, src *LintOptions, def LintDefinedFields) {
	if src == nil {
		return
	}

	applyDefinedLintScalars(dst, src, def)
	applyDefinedLintLists(dst, src, def)
	applyDefinedLintMaps(dst, src, def)
}

func applyDefinedLintScalars(dst, src *LintOptions, def LintDefinedFields) {
	if def.Enabled {
		dst.Enabled = src.Enabled
	}

	if def.Resolve {
		dst.Resolve = src.Resolve
	}

	if def.UnsafeFixes {
		dst.UnsafeFixes = src.UnsafeFixes
	}

	if def.FormatAfterFix {
		dst.FormatAfterFix = src.FormatAfterFix
	}

	if def.MaxFixIterations {
		dst.MaxFixIterations = src.MaxFixIterations
	}

	if def.RespectGitignore {
		dst.RespectGitignore = src.RespectGitignore
	}

	if def.Cache {
		dst.Cache = src.Cache
	}

	if def.CacheDir {
		dst.CacheDir = src.CacheDir
	}

	if def.CacheMaxMB {
		dst.CacheMaxMB = src.CacheMaxMB
	}

	if def.FailOn {
		dst.FailOn = src.FailOn
	}

	if def.Preview {
		dst.Preview = src.Preview
	}
}

func applyDefinedLintLists(dst, src *LintOptions, def LintDefinedFields) {
	if def.Select {
		dst.Select = slices.Clone(src.Select)
		dst.ExtendSelect = nil
	}

	if def.ExtendSelect {
		dst.ExtendSelect = appendUniqueStrings(dst.ExtendSelect, src.ExtendSelect)
	}

	if def.Ignore {
		dst.Ignore = slices.Clone(src.Ignore)
		dst.ExtendIgnore = nil
	}

	if def.ExtendIgnore {
		dst.ExtendIgnore = appendUniqueStrings(dst.ExtendIgnore, src.ExtendIgnore)
	}

	if def.Fixable {
		dst.Fixable = slices.Clone(src.Fixable)
	}

	if def.Unfixable {
		dst.Unfixable = slices.Clone(src.Unfixable)
	}

	if def.Exclude {
		dst.Exclude = normalizeGlobList(src.Exclude)
		dst.ExtendExclude = nil
	}

	if def.ExtendExclude {
		dst.ExtendExclude = appendUniqueStrings(dst.ExtendExclude, normalizeGlobList(src.ExtendExclude))
	}
}

func applyDefinedLintMaps(dst, src *LintOptions, def LintDefinedFields) {
	if def.Severity && len(src.Severity) > 0 {
		applyDefinedLintSeverity(dst, src.Severity)
	}

	if def.PerFileIgnores && len(src.PerFileIgnores) > 0 {
		applyDefinedLintPerFileIgnores(dst, src.PerFileIgnores)
	}

	if def.Rules && len(src.Rules) > 0 {
		applyDefinedLintRules(dst, src.Rules)
	}
}

func applyDefinedLintSeverity(dst *LintOptions, src map[string]Severity) {
	if dst.Severity == nil {
		dst.Severity = make(map[string]Severity, len(src))
	}

	for k, v := range src {
		dst.Severity[CanonicalRuleCode(k)] = v
	}
}

func applyDefinedLintPerFileIgnores(dst *LintOptions, src map[string][]string) {
	if dst.PerFileIgnores == nil {
		dst.PerFileIgnores = make(map[string][]string, len(src))
	}

	for k, v := range src {
		pat := normalizeGlobPattern(k)
		dst.PerFileIgnores[pat] = appendUniqueStrings(dst.PerFileIgnores[pat], v)
	}
}

func applyDefinedLintRules(dst *LintOptions, src map[string]RuleOptions) {
	if dst.Rules == nil {
		dst.Rules = make(map[string]RuleOptions, len(src))
	}

	for rawKey, srcRuleOpts := range src {
		key := normalizeRuleConfigKey(rawKey)
		if dst.Rules[key] == nil {
			dst.Rules[key] = make(RuleOptions, len(srcRuleOpts))
		}

		for optKey, optVal := range srcRuleOpts {
			dst.Rules[key][optKey] = cloneRuleOptValue(optVal)
		}
	}
}

func appendUniqueStrings(dst, add []string) []string {
	for _, item := range add {
		if !slices.Contains(dst, item) {
			dst = append(dst, item)
		}
	}

	return dst
}

// ValidateGlob reports whether pattern is a valid non-empty doublestar glob pattern.
func ValidateGlob(pattern string) error {
	norm := normalizeGlobPattern(pattern)
	if norm == "" {
		return fmt.Errorf("empty glob pattern %q: %w", pattern, ErrInvalidLintOption)
	}

	for seg := range strings.SplitSeq(norm, "/") {
		if seg == "**" {
			continue
		}

		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("invalid glob pattern %q: %w: %w", pattern, err, ErrInvalidLintOption)
		}
	}

	return nil
}

// MatchGlob reports whether relSlashPath matches pattern, supporting "**", "*", "?", and "[...]".
func MatchGlob(pattern, relSlashPath string) bool {
	normPat := normalizeGlobPattern(pattern)
	rawPath := normalizeDriveCase(strings.ReplaceAll(strings.TrimSpace(relSlashPath), "\\", "/"))
	if normPat == "" || rawPath == "" {
		return false
	}

	patIsAbs := isAbsSlashPath(normPat)
	pathIsAbs := isAbsSlashPath(rawPath)
	if patIsAbs != pathIsAbs {
		return false
	}

	normPath := cleanGlobMatchTarget(rawPath, pathIsAbs)
	if normPath == "" {
		return false
	}

	patSegs := collapseDoubleStars(strings.Split(normPat, "/"))
	pathSegs := cleanPathSegments(strings.Split(normPath, "/"))
	if len(patSegs) == 0 || len(pathSegs) == 0 {
		return false
	}

	if !pathIsAbs && pathSegs[0] == ".." && patSegs[0] != ".." {
		return false
	}

	if strings.HasPrefix(rawPath, "/") {
		pathSegs = append([]string{"/"}, pathSegs...)
	}

	if strings.HasPrefix(normPat, "/") {
		patSegs = append([]string{"/"}, patSegs...)
	}

	return matchGlobSegments(patSegs, pathSegs)
}

func matchGlobSegments(patSegs, pathSegs []string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0

	for si < len(pathSegs) {
		if pi < len(patSegs) && patSegs[pi] == "**" {
			starIdx = pi
			matchIdx = si
			pi++

			continue
		}

		if pi < len(patSegs) && matchSegment(patSegs[pi], pathSegs[si]) {
			pi++
			si++

			continue
		}

		if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx

			continue
		}

		return false
	}

	for pi < len(patSegs) && patSegs[pi] == "**" {
		pi++
	}

	return pi == len(patSegs)
}

func matchSegment(patSeg, pathSeg string) bool {
	if patSeg == "*" {
		return true
	}

	matched, err := path.Match(patSeg, pathSeg)

	return err == nil && matched
}

func collapseDoubleStars(segs []string) []string {
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		if s == "" || s == "." {
			continue
		}

		if s == "**" && len(out) > 0 && out[len(out)-1] == "**" {
			continue
		}

		out = append(out, s)
	}

	return out
}

func cleanPathSegments(segs []string) []string {
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		if s == "" || s == "." {
			continue
		}

		out = append(out, s)
	}

	return out
}

func cleanAnchoredPathSegments(segs []string) []string {
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		switch s {
		case "", ".":
			continue
		case "..":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		default:
			out = append(out, s)
		}
	}

	return out
}

func normalizeGlobPattern(raw string) string {
	s := normalizeDriveCase(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
	if s == "" {
		return ""
	}

	var prefix string
	rest := s

	switch {
	case isWindowsDriveAbs(s):
		prefix = s[:3]
		rest = s[3:]
	case strings.HasPrefix(s, "/"):
		prefix = "/"
		rest = strings.TrimLeft(s, "/")
	}

	var segs []string
	if prefix != "" {
		segs = cleanAnchoredPathSegments(strings.Split(rest, "/"))
	} else {
		segs = cleanPathSegments(strings.Split(rest, "/"))
	}

	if len(segs) == 0 {
		return ""
	}

	return prefix + strings.Join(segs, "/")
}

func normalizeDriveCase(slashPath string) string {
	if isWindowsDriveAbs(slashPath) {
		return strings.ToUpper(slashPath[:2]) + slashPath[2:]
	}

	return slashPath
}

func cleanGlobMatchTarget(rawPath string, isAbs bool) string {
	if isWindowsDriveAbs(rawPath) {
		drive := rawPath[:2]
		cleaned := path.Clean("/" + rawPath[3:])
		if cleaned == "/" {
			return drive + "/"
		}

		return drive + cleaned
	}

	if isAbs {
		return path.Clean(rawPath)
	}

	return normalizeRelativeMatchPath(rawPath)
}

func isWindowsDriveAbs(slashPath string) bool {
	return len(slashPath) >= 3 &&
		((slashPath[0] >= 'A' && slashPath[0] <= 'Z') || (slashPath[0] >= 'a' && slashPath[0] <= 'z')) &&
		slashPath[1] == ':' &&
		slashPath[2] == '/'
}

func isAbsSlashPath(slashPath string) bool {
	return strings.HasPrefix(slashPath, "/") || isWindowsDriveAbs(slashPath)
}

func normalizeRelativeMatchPath(slashPath string) string {
	s := path.Clean(slashPath)
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}

	if s == "." {
		return "."
	}

	return strings.TrimSuffix(s, "/")
}

// NormalizeMatchPath normalizes filePath to a slash-separated path relative to baseDir when possible.
func NormalizeMatchPath(baseDir, filePath string) string {
	trimmedFile := strings.TrimSpace(filePath)
	if trimmedFile == "" {
		return ""
	}

	slashFile := strings.ReplaceAll(trimmedFile, "\\", "/")
	fileIsAbs := isAbsSlashPath(slashFile)

	if relSlash, ok := relativeMatchPath(baseDir, slashFile, fileIsAbs); ok {
		return relSlash
	}

	if fileIsAbs {
		return cleanGlobMatchTarget(normalizeDriveCase(slashFile), true)
	}

	return normalizeRelativeMatchPath(slashFile)
}

func relativeMatchPath(baseDir, slashFile string, fileIsAbs bool) (string, bool) {
	trimmedBase := strings.TrimSpace(baseDir)
	if trimmedBase == "" {
		return "", false
	}

	slashBase := strings.ReplaceAll(trimmedBase, "\\", "/")
	nativeFile := filepath.FromSlash(slashFile)

	// On POSIX, Windows drive paths (e.g. "C:/...") have empty VolumeName and are not native-abs.
	if isWindowsDriveAbs(slashFile) && filepath.VolumeName(nativeFile) == "" {
		return "", false
	}

	absBase, errBase := filepath.Abs(filepath.FromSlash(slashBase))
	absFile, errFile := filepath.Abs(nativeFile)
	if errBase != nil || errFile != nil {
		return "", false
	}

	rel, relErr := filepath.Rel(absBase, absFile)
	if relErr != nil {
		return "", false
	}

	relSlash := strings.ReplaceAll(filepath.ToSlash(rel), "\\", "/")
	if !fileIsAbs && (rel == ".." || strings.HasPrefix(relSlash, "../")) {
		return "", false
	}

	return relSlash, true
}

// MatchPerFileIgnore reports whether any glob in perFileIgnores matches relSlashPath
// and targets any rule identifier (code, slug, alias, prefix, or "ALL") in identifiers.
// Rule set selectors ("@name") need the rule's metadata, so they match nothing
// here; ResolveRule evaluates them.
func MatchPerFileIgnore(perFileIgnores map[string][]string, relSlashPath string, identifiers ...string) bool {
	if len(identifiers) == 0 {
		return false
	}

	return matchPerFileIgnore(perFileIgnores, relSlashPath, func(sel string) bool {
		return selectorMatchesAny(sel, identifiers)
	})
}

// matchPerFileIgnore reports whether any glob in perFileIgnores matches
// relSlashPath and lists a selector for which matches is true.
func matchPerFileIgnore(perFileIgnores map[string][]string, relSlashPath string, matches func(string) bool) bool {
	if len(perFileIgnores) == 0 || relSlashPath == "" {
		return false
	}

	for pat, selectors := range perFileIgnores {
		if MatchGlob(pat, relSlashPath) && slices.ContainsFunc(selectors, matches) {
			return true
		}
	}

	return false
}

// RulePrefix returns the leading ASCII letters of code uppercased (e.g. "BQ01" -> "BQ", "BQP001" -> "BQP").
func RulePrefix(code string) string {
	trimmed := strings.TrimSpace(code)
	end := 0

	for end < len(trimmed) {
		ch := trimmed[end]
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') {
			end++

			continue
		}

		break
	}

	return strings.ToUpper(trimmed[:end])
}

// CanonicalRuleCode normalizes known rule codes, slugs, legacy aliases, and prefixes
// (e.g. "require_partition_filter" -> "BQP001", "table-alias-length" -> "AL06", "bqp" -> "BQP").
func CanonicalRuleCode(raw string) string {
	if v, ok := canonicalCodeCache.Load(raw); ok {
		if code, isStr := v.(string); isStr {
			return code
		}
	}

	out := canonicalRuleCodeUncached(raw)
	if canonicalCodeCacheLen.Load() < canonicalCodeCacheMax {
		if _, loaded := canonicalCodeCache.LoadOrStore(strings.Clone(raw), strings.Clone(out)); !loaded {
			canonicalCodeCacheLen.Add(1)
		}
	}

	return out
}

// canonicalCodeCache memoizes CanonicalRuleCode. Rule resolution
// canonicalizes the same few selector strings once per rule for every
// linted file; the inputs come from configuration, so the set is small, and
// canonicalCodeCacheMax bounds it anyway.
var (
	canonicalCodeCache    sync.Map
	canonicalCodeCacheLen atomic.Int32
)

const canonicalCodeCacheMax = 4096

func canonicalRuleCodeUncached(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}

	lower := strings.ToLower(trimmed)
	if upper, ok := canonicalCodeByAlias[lower]; ok {
		return upper
	}

	upper := strings.ToUpper(trimmed)
	if upper == "ALL" || upper == "DEFAULT" {
		return upper
	}

	if isKnownPrefix(upper) {
		return upper
	}

	return trimmed
}

func isKnownPrefix(upper string) bool {
	switch upper {
	case "AL", "AM", "BQ", "CV", "JJ", "RF", "ST", "BQP", "BQC", "BQM", "BQG", "BQI", "BQN", "BQL":
		return true
	default:
		return false
	}
}

func normalizeRuleConfigKey(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}

	lower := strings.ToLower(trimmed)
	if upper, ok := canonicalCodeByAlias[lower]; ok {
		return strings.ToLower(upper)
	}

	return lower
}

// LegacyLSPSeverities returns canonical "BQP001"-"BQP003" severities for legacy
// [lsp] fields explicitly marked true in def.
func LegacyLSPSeverities(lsp *LSPOptions, def LSPDefinedFields) map[string]Severity {
	if lsp == nil {
		return nil
	}

	var out map[string]Severity
	setIfValid := func(code string, enabled bool, sev Severity) {
		if !enabled || !sev.IsValid() {
			return
		}

		if out == nil {
			out = make(map[string]Severity, 3)
		}

		out[code] = sev
	}

	setIfValid(RuleCodeBQP001, def.RequirePartitionFilterSeverity, lsp.RequirePartitionFilterSeverity)
	setIfValid(RuleCodeBQP002, def.MissingPartitionFilterSeverity, lsp.MissingPartitionFilterSeverity)
	setIfValid(RuleCodeBQP003, def.ClusteringFilterSeverity, lsp.ClusteringFilterSeverity)

	return out
}

// BridgeLegacyLSPSeverities populates dst.Severity["BQP001".."BQP003"] from lsp
// (gated by def) only when dst.Severity does not already specify a severity for that rule.
func BridgeLegacyLSPSeverities(dst *LintOptions, lsp *LSPOptions, def LSPDefinedFields) {
	if dst == nil || lsp == nil {
		return
	}

	legacy := LegacyLSPSeverities(lsp, def)
	if len(legacy) == 0 {
		return
	}

	if dst.Severity == nil {
		dst.Severity = make(map[string]Severity, len(legacy))
	}

	specByCode := map[string]RuleSpec{
		RuleCodeBQP001: {Code: RuleCodeBQP001, Slug: SlugRequirePartitionFilter, Aliases: []string{LegacySlugRequirePartitionFilter}},
		RuleCodeBQP002: {Code: RuleCodeBQP002, Slug: SlugMissingPartitionFilter, Aliases: []string{LegacySlugMissingPartitionFilter}},
		RuleCodeBQP003: {Code: RuleCodeBQP003, Slug: SlugClusteringFilter, Aliases: []string{LegacySlugClusteringFilter}},
	}

	for code, sev := range legacy {
		if _, has := lookupRuleSeverity(dst.Severity, specByCode[code]); has {
			continue
		}

		dst.Severity[code] = sev
	}
}

// RuleSpec describes rule metadata needed to resolve 5-level configuration precedence.
type RuleSpec struct {
	Code            string
	Slug            string
	Aliases         []string
	DefaultEnabled  bool
	DefaultSeverity Severity
	// Presets holds the rule sets the rule belongs to by its registry
	// metadata. InPreset decides @default and @all without it.
	Presets RulePresetSet

	// ids caches the match identifiers; see Prepared.
	ids []string
}

// Prepared returns s with its selector-match identifiers computed once.
// ResolveRule otherwise rebuilds them on every call, and callers resolve
// every registry rule for every linted file. The result must not be
// modified afterwards.
func (s RuleSpec) Prepared() RuleSpec {
	s.ids = buildRuleIdentifiers(s)

	return s
}

// LintOverrides carries CLI flag overrides for 5-level precedence evaluation.
type LintOverrides struct {
	Select         []string
	SelectDefined  bool
	ExtendSelect   []string
	Ignore         []string
	ExtendIgnore   []string
	Severity       map[string]Severity
	Fixable        []string
	FixableDefined bool
	Unfixable      []string
	UnsafeFixes    *bool
	Resolve        *ResolveMode
	FailOn         *Severity
}

// PrecedenceInput supplies all 5 configuration layers for ResolveRule.
type PrecedenceInput struct {
	CLI               *LintOverrides
	FilePath          string
	BaseDir           string
	FileLint          *LintOptions
	FileLintDefined   LintDefinedFields
	FileLSP           *LSPOptions
	FileLSPDefined    LSPDefinedFields
	ClientLint        *LintOptions
	ClientLintDefined LintDefinedFields
	ClientLSP         *LSPOptions
	ClientLSPDefined  LSPDefinedFields
}

// EffectiveRule represents the resolved enablement, severity, fixability, and winning source.
type EffectiveRule struct {
	Enabled  bool
	Severity Severity
	Fixable  bool
	Source   string
}

// PrecedenceInput constructs a PrecedenceInput initialized from c and filePath.
func (c *LoadedConfig) PrecedenceInput(filePath string) PrecedenceInput {
	if c == nil {
		return PrecedenceInput{FilePath: filePath}
	}

	return PrecedenceInput{
		FilePath:        filePath,
		BaseDir:         c.BaseDir,
		FileLint:        c.Lint,
		FileLintDefined: c.LintDefined,
		FileLSP:         c.LSP,
		FileLSPDefined:  c.LSPDefined,
	}
}

type resolvedRuleState struct {
	eff                EffectiveRule
	disabledBySeverity bool
}

// ResolveRule resolves effective enablement, severity, and fixability for spec across:
// CLI > [lint.per_file_ignores] > [lint.severity]/[lint] > legacy [lsp].*_severity > client settings > rule default.
func ResolveRule(spec RuleSpec, in PrecedenceInput) EffectiveRule {
	defaultSev := spec.DefaultSeverity
	if !defaultSev.IsValid() {
		defaultSev = SeverityWarning
	}

	state := resolvedRuleState{
		eff: EffectiveRule{
			Enabled:  spec.DefaultEnabled,
			Severity: defaultSev,
			Fixable:  true,
			Source:   "default",
		},
	}

	clientGloballyDisabled := in.ClientLint != nil && in.ClientLintDefined.Enabled && !in.ClientLint.Enabled
	fileLintGloballyEnabled := in.FileLint != nil && in.FileLintDefined.Enabled && in.FileLint.Enabled

	applyClientPrecedence(spec, &state, defaultSev, in, fileLintGloballyEnabled)
	if !clientGloballyDisabled || fileLintGloballyEnabled {
		applyFileLSPPrecedence(spec, &state, in)
	}

	applyFileLintPrecedence(spec, &state, defaultSev, in)
	applyPerFileIgnoresPrecedence(spec, &state, in)
	applyCLIPrecedence(spec, &state, defaultSev, in)

	state.eff.Fixable = resolveRuleFixable(spec, in)

	return state.eff
}

func applyClientPrecedence(
	spec RuleSpec,
	state *resolvedRuleState,
	defaultSev Severity,
	in PrecedenceInput,
	overriddenByFileEnable bool,
) {
	if sev, ok := legacyLSPSeverity(in.ClientLSP, in.ClientLSPDefined, spec); ok {
		applyExplicitSeverity(state, sev, "client_lsp")
	}

	if in.ClientLint == nil {
		return
	}

	def := in.ClientLintDefined
	if overriddenByFileEnable {
		def.Enabled = false
	}

	applyLintLayer(spec, state, defaultSev, in.ClientLint, def, "client")
}

func applyFileLSPPrecedence(spec RuleSpec, state *resolvedRuleState, in PrecedenceInput) {
	if sev, ok := legacyLSPSeverity(in.FileLSP, in.FileLSPDefined, spec); ok {
		applyExplicitSeverity(state, sev, "lsp")
	}
}

// legacyLSPSeverity looks up spec in LegacyLSPSeverities, canonicalizing the
// code only when the legacy [lsp] block sets a severity.
func legacyLSPSeverity(lsp *LSPOptions, def LSPDefinedFields, spec RuleSpec) (Severity, bool) {
	m := LegacyLSPSeverities(lsp, def)
	if len(m) == 0 {
		return "", false
	}

	sev, ok := m[CanonicalRuleCode(spec.Code)]

	return sev, ok
}

func applyFileLintPrecedence(spec RuleSpec, state *resolvedRuleState, defaultSev Severity, in PrecedenceInput) {
	if in.FileLint == nil {
		return
	}

	applyLintLayer(spec, state, defaultSev, in.FileLint, in.FileLintDefined, "lint")
}

func applyLintLayer(
	spec RuleSpec,
	state *resolvedRuleState,
	defaultSev Severity,
	opts *LintOptions,
	def LintDefinedFields,
	src string,
) {
	if def.Enabled && !opts.Enabled {
		state.eff.Enabled = false
		state.eff.Source = src
		state.disabledBySeverity = false

		return
	}

	if def.Select {
		state.eff.Enabled = selectorListMatchesRule(spec, opts.Select)
		state.eff.Source = src
		state.disabledBySeverity = false
	}

	if (def.ExtendSelect || len(opts.ExtendSelect) > 0) && selectorListMatchesRule(spec, opts.ExtendSelect) {
		state.eff.Enabled = true
		state.eff.Source = src
		state.disabledBySeverity = false
	}

	ignored := (def.Ignore && selectorListMatchesRule(spec, opts.Ignore)) ||
		((def.ExtendIgnore || len(opts.ExtendIgnore) > 0) && selectorListMatchesRule(spec, opts.ExtendIgnore))
	if ignored {
		state.eff.Enabled = false
		state.eff.Source = src
		state.disabledBySeverity = false
	}

	if (def.Severity || len(opts.Severity) > 0) && !ignored {
		applyLintLayerSeverity(spec, state, opts.Severity, def.Select, src)
	}

	if state.eff.Enabled && (!state.eff.Severity.IsValid() || state.eff.Severity == SeverityOff) {
		state.eff.Severity = defaultSev
	}
}

func applyLintLayerSeverity(
	spec RuleSpec,
	state *resolvedRuleState,
	sevMap map[string]Severity,
	selectDefined bool,
	src string,
) {
	sev, ok := lookupRuleSeverity(sevMap, spec)
	if !ok {
		return
	}

	if sev == SeverityOff {
		state.disabledBySeverity = state.eff.Enabled || state.disabledBySeverity
		state.eff.Enabled = false
		state.eff.Severity = SeverityOff
		state.eff.Source = src

		return
	}

	state.eff.Severity = sev
	state.eff.Source = src
	if !selectDefined && !state.eff.Enabled && state.disabledBySeverity {
		// Re-enable a rule only when an earlier layer disabled it via
		// a severity "off" override (not via enabled=false, select, or ignore).
		state.eff.Enabled = true
		state.disabledBySeverity = false
	}
}

func applyExplicitSeverity(state *resolvedRuleState, sev Severity, src string) {
	if sev == SeverityOff {
		state.disabledBySeverity = state.eff.Enabled || state.disabledBySeverity
		state.eff.Enabled = false
		state.eff.Severity = SeverityOff
		state.eff.Source = src

		return
	}

	state.eff.Enabled = true
	state.eff.Severity = sev
	state.eff.Source = src
	state.disabledBySeverity = false
}

func applyPerFileIgnoresPrecedence(spec RuleSpec, state *resolvedRuleState, in PrecedenceInput) {
	if in.FileLint == nil || len(in.FileLint.PerFileIgnores) == 0 || in.FilePath == "" {
		return
	}

	ids := ruleIdentifiers(spec)
	matches := func(sel string) bool {
		if isRulePresetSelector(sel) {
			p, ok := LookupRulePreset(sel)

			return ok && spec.InPreset(p)
		}

		return selectorMatchesAny(sel, ids)
	}

	relPath := NormalizeMatchPath(in.BaseDir, in.FilePath)
	matched := matchPerFileIgnore(in.FileLint.PerFileIgnores, relPath, matches)
	if !matched && in.BaseDir != "" && (relPath == ".." || strings.HasPrefix(relPath, "../")) {
		slashFile := normalizeDriveCase(strings.ReplaceAll(strings.TrimSpace(in.FilePath), "\\", "/"))
		if isAbsSlashPath(slashFile) {
			matched = matchPerFileIgnore(in.FileLint.PerFileIgnores, NormalizeMatchPath("", in.FilePath), matches)
		}
	}

	if matched {
		state.eff.Enabled = false
		state.eff.Source = "per_file_ignores"
		state.disabledBySeverity = false
	}
}

// PerFileIgnoreKey names the [lint.per_file_ignores] patterns that match
// in.FilePath, sorted and NUL-separated, using the same paths as ResolveRule.
// ResolveRule depends on in.FilePath only through this set, so inputs that
// agree on every other field and on this key resolve every rule identically.
// It returns "" when no pattern matches.
func PerFileIgnoreKey(in PrecedenceInput) string {
	if in.FileLint == nil || len(in.FileLint.PerFileIgnores) == 0 || in.FilePath == "" {
		return ""
	}

	relPath := NormalizeMatchPath(in.BaseDir, in.FilePath)
	absPath := ""
	if in.BaseDir != "" && (relPath == ".." || strings.HasPrefix(relPath, "../")) {
		slashFile := normalizeDriveCase(strings.ReplaceAll(strings.TrimSpace(in.FilePath), "\\", "/"))
		if isAbsSlashPath(slashFile) {
			absPath = NormalizeMatchPath("", in.FilePath)
		}
	}

	var matched []string
	for pat := range in.FileLint.PerFileIgnores {
		if (relPath != "" && MatchGlob(pat, relPath)) || (absPath != "" && MatchGlob(pat, absPath)) {
			matched = append(matched, pat)
		}
	}

	slices.Sort(matched)

	return strings.Join(matched, "\x00")
}

func applyCLIPrecedence(spec RuleSpec, state *resolvedRuleState, defaultSev Severity, in PrecedenceInput) {
	cli := in.CLI
	if cli == nil {
		return
	}

	if cli.SelectDefined {
		state.eff.Enabled = selectorListMatchesRule(spec, cli.Select)
		state.eff.Source = "cli"
		state.disabledBySeverity = false
	}

	if selectorListMatchesRule(spec, cli.ExtendSelect) {
		state.eff.Enabled = true
		state.eff.Source = "cli"
		state.disabledBySeverity = false
	}

	cliIgnored := selectorListMatchesRule(spec, cli.Ignore) || selectorListMatchesRule(spec, cli.ExtendIgnore)
	if cliIgnored {
		state.eff.Enabled = false
		state.eff.Source = "cli"
		state.disabledBySeverity = false
	}

	if !cliIgnored {
		applyCLISeverity(spec, state, cli)
	}

	if state.eff.Enabled && (!state.eff.Severity.IsValid() || state.eff.Severity == SeverityOff) {
		state.eff.Severity = defaultSev
	}
}

func applyCLISeverity(spec RuleSpec, state *resolvedRuleState, cli *LintOverrides) {
	sev, ok := lookupRuleSeverity(cli.Severity, spec)
	if !ok {
		return
	}

	if sev == SeverityOff {
		state.disabledBySeverity = state.eff.Enabled || state.disabledBySeverity
		state.eff.Enabled = false
		state.eff.Severity = SeverityOff
		state.eff.Source = "cli"

		return
	}

	state.eff.Severity = sev
	state.eff.Source = "cli"
	if !cli.SelectDefined && !state.eff.Enabled && state.disabledBySeverity {
		state.eff.Enabled = true
		state.disabledBySeverity = false
	}
}

func resolveRuleFixable(spec RuleSpec, in PrecedenceInput) bool {
	fixable := true

	applyFixLayer := func(fixList []string, fixDef bool, unfixList []string) {
		if fixDef {
			fixable = selectorListMatchesRule(spec, fixList)
		}

		if selectorListMatchesRule(spec, unfixList) {
			fixable = false
		}
	}

	if in.ClientLint != nil {
		applyFixLayer(in.ClientLint.Fixable, in.ClientLintDefined.Fixable, in.ClientLint.Unfixable)
	}

	if in.FileLint != nil {
		applyFixLayer(in.FileLint.Fixable, in.FileLintDefined.Fixable, in.FileLint.Unfixable)
	}

	if in.CLI != nil {
		applyFixLayer(in.CLI.Fixable, in.CLI.FixableDefined, in.CLI.Unfixable)
	}

	return fixable
}

func ruleIdentifiers(spec RuleSpec) []string {
	if spec.ids != nil {
		return spec.ids
	}

	return buildRuleIdentifiers(spec)
}

func buildRuleIdentifiers(spec RuleSpec) []string {
	ids := make([]string, 0, 3+len(spec.Aliases))
	if spec.Code != "" {
		ids = append(ids, CanonicalRuleCode(spec.Code))
	}

	if spec.Slug != "" {
		ids = append(ids, strings.ToLower(strings.TrimSpace(spec.Slug)))
	}

	for _, alias := range spec.Aliases {
		if trimmed := strings.TrimSpace(alias); trimmed != "" {
			ids = append(ids, strings.ToLower(trimmed))
		}
	}

	return ids
}

func selectorListMatchesRule(spec RuleSpec, selectors []string) bool {
	// ResolveRule calls this several times per rule for every linted file,
	// usually with empty lists; build identifiers only when a selector needs them.
	if len(selectors) == 0 {
		return false
	}

	var ids []string
	prefix := RulePrefix(spec.Code)

	for _, sel := range selectors {
		norm := strings.TrimSpace(sel)
		if norm == "" {
			continue
		}

		if match, handled := keywordSelectorMatches(spec, norm); handled {
			if match {
				return true
			}

			continue
		}

		if prefix != "" && strings.EqualFold(norm, prefix) {
			return true
		}

		if ids == nil {
			ids = ruleIdentifiers(spec)
		}

		if selectorMatchesAny(norm, ids) {
			return true
		}
	}

	return false
}

// keywordSelectorMatches evaluates the selectors that need no rule
// identifiers: ALL, DEFAULT, and rule sets. handled reports whether norm, a
// trimmed selector, is one of them.
func keywordSelectorMatches(spec RuleSpec, norm string) (match, handled bool) {
	// EqualFold instead of ToUpper: selectors are matched against every
	// rule, and ToUpper allocates for each lowercase selector.
	switch {
	case strings.EqualFold(norm, "ALL"):
		return true, true
	case strings.EqualFold(norm, "DEFAULT"):
		return spec.DefaultEnabled, true
	case isRulePresetSelector(norm):
		p, ok := LookupRulePreset(norm)

		return ok && spec.InPreset(p), true
	default:
		return false, false
	}
}

func selectorMatchesAny(selector string, identifiers []string) bool {
	norm := strings.TrimSpace(selector)
	if norm == "" {
		return false
	}

	if strings.EqualFold(norm, "ALL") {
		return true
	}

	canon := CanonicalRuleCode(norm)
	for _, id := range identifiers {
		if strings.EqualFold(norm, id) || strings.EqualFold(canon, id) {
			return true
		}

		trimmedID := strings.TrimSpace(id)
		if !strings.ContainsAny(trimmedID, "-_") {
			if p := RulePrefix(trimmedID); p != "" && isKnownPrefix(p) && strings.EqualFold(norm, p) {
				return true
			}
		}
	}

	return false
}

func lookupRuleSeverity(sevMap map[string]Severity, spec RuleSpec) (Severity, bool) {
	if len(sevMap) == 0 {
		return "", false
	}

	// 1. Exact match by canonical code, slug, or alias.
	for _, id := range ruleIdentifiers(spec) {
		if sev, ok := findSeverityKey(sevMap, id); ok {
			return sev, true
		}
	}

	// 2. Prefix match (using RulePrefix so "BQ" does not match "BQP001").
	if prefix := RulePrefix(spec.Code); prefix != "" {
		if sev, ok := findSeverityKey(sevMap, prefix); ok {
			return sev, true
		}
	}

	// 3. Global "ALL" fallback.
	if sev, ok := findSeverityKey(sevMap, "ALL"); ok {
		return sev, true
	}

	return "", false
}

func findSeverityKey(sevMap map[string]Severity, target string) (Severity, bool) {
	if sev, ok := sevMap[target]; ok {
		return sev, true
	}

	canonTarget := CanonicalRuleCode(target)
	if sev, ok := sevMap[canonTarget]; ok {
		return sev, true
	}

	for k, sev := range sevMap {
		if strings.EqualFold(strings.TrimSpace(k), target) || strings.EqualFold(CanonicalRuleCode(k), canonTarget) {
			return sev, true
		}
	}

	return "", false
}

// --- 109-rule + "bqn" family schema registry for [lint.rules.*] ---

type ruleSchema struct {
	canonicalKey string
	decode       func(md toml.MetaData, rawKey string, prim toml.Primitive) (RuleOptions, error)
	validateMap  func(opts RuleOptions) error
}

type ruleEntryDef struct {
	code    string
	slug    string
	aliases []string
	schema  *ruleSchema
}

var (
	ruleSchemasByAlias   map[string]ruleSchema
	canonicalCodeByAlias map[string]string
)

func init() {
	ruleSchemasByAlias, canonicalCodeByAlias = buildRuleRegistry()
}

func lookupRuleSchema(key string) (ruleSchema, bool) {
	s, ok := ruleSchemasByAlias[strings.ToLower(strings.TrimSpace(key))]

	return s, ok
}

func buildRuleRegistry() (map[string]ruleSchema, map[string]string) {
	entries := allRuleEntryDefs()
	schemas := make(map[string]ruleSchema, len(entries)*3)
	aliases := make(map[string]string, len(entries)*3)

	for _, e := range entries {
		upperCode := strings.ToUpper(e.code)
		lowerKey := strings.ToLower(e.code)

		var sch ruleSchema
		if e.schema != nil {
			sch = *e.schema
			sch.canonicalKey = lowerKey
		} else {
			sch = ruleSchema{canonicalKey: lowerKey}
		}

		registerKey := func(k string) {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk == "" {
				return
			}

			schemas[lk] = sch
			aliases[lk] = upperCode
		}

		registerKey(e.code)
		if e.slug != "" {
			registerKey(e.slug)
		}

		for _, a := range e.aliases {
			registerKey(a)
		}
	}

	return schemas, aliases
}

func allRuleEntryDefs() []ruleEntryDef {
	al01Schema := schemaAliasing()
	forceEnableSchema := schemaForceEnable()

	return []ruleEntryDef{
		// 46 SQLFluff-compatible rules
		{code: "AL01", slug: "explicit-table-alias", schema: &al01Schema},
		{code: "AL02", slug: "explicit-column-alias", schema: &al01Schema},
		{code: "AL03", slug: "unaliased-expression", schema: new(schemaAL03())},
		{code: "AL04", slug: "duplicate-table-alias"},
		{code: "AL05", slug: "unused-table-alias", schema: new(schemaAL05())},
		{code: "AL06", slug: "table-alias-length", schema: new(schemaAL06())},
		{code: "AL08", slug: "duplicate-column-alias"},
		{code: "AL09", slug: "self-alias-column"},
		{code: "AM01", slug: "distinct-with-group-by"},
		{code: "AM03", slug: "ambiguous-order-by"},
		{code: "AM04", slug: "unknown-column-count", schema: new(schemaAM04())},
		{code: "AM05", slug: "unqualified-join", schema: new(schemaAM05())},
		{code: "AM06", slug: "inconsistent-group-order-refs", schema: new(schemaAM06())},
		{code: "AM07", slug: "mismatched-set-columns"},
		{code: "AM08", slug: "implicit-cross-join"},
		{code: "AM09", slug: "limit-offset-without-order-by", schema: new(schemaAM09())},
		{code: "BQ01", slug: "forbid-with-expression", schema: new(schemaBQ01())},
		{code: "CV01", slug: "not-equal-style", schema: new(schemaCV01())},
		{code: "CV02", slug: "prefer-coalesce", schema: new(schemaCV02())},
		{code: "CV04", slug: "count-rows-style", schema: new(schemaCV04())},
		{code: "CV05", slug: "null-comparison"},
		{code: "CV07", slug: "top-level-statement-brackets"},
		{code: "CV08", slug: "prefer-left-join"},
		{code: "CV09", slug: "blocked-words", schema: new(schemaCV09())},
		{code: "CV12", slug: "where-join-condition"},
		{code: "CV13", slug: "final-cte-select-star", schema: &forceEnableSchema},
		{code: "JJ01", slug: "jinja-tag-padding"},
		{code: "RF01", slug: "undefined-table-qualifier", schema: &forceEnableSchema},
		{code: "RF02", slug: "unqualified-column-multi-table", schema: new(schemaRF02())},
		{code: "RF03", slug: "inconsistent-single-table-qual", schema: new(schemaRF03())},
		{code: "RF04", slug: "keyword-as-identifier", schema: new(schemaRF04())},
		{code: "RF05", slug: "special-chars-in-identifier", schema: new(schemaRF05())},
		{code: "RF06", slug: "unnecessary-backticks", schema: new(schemaRF06())},
		{code: "RF07", slug: "window-references-own-alias", schema: &forceEnableSchema},
		{code: "ST01", slug: "redundant-else-null"},
		{code: "ST02", slug: "unnecessary-case"},
		{code: "ST03", slug: "unused-cte"},
		{code: "ST04", slug: "nested-case-in-else"},
		{code: "ST05", slug: "derived-table-subquery", schema: new(schemaST05())},
		{code: "ST06", slug: "select-column-order"},
		{code: "ST07", slug: "forbid-using-join"},
		{code: "ST08", slug: "distinct-parentheses"},
		{code: "ST09", slug: "join-condition-table-order", schema: new(schemaST09())},
		{code: "ST10", slug: "constant-predicate"},
		{code: "ST11", slug: "unused-join"},
		{code: "ST12", slug: "consecutive-semicolons"},

		// 62 BigQuery-native and meta rules + bqn family
		{code: "BQP001", slug: SlugRequirePartitionFilter, aliases: []string{LegacySlugRequirePartitionFilter}},
		{code: "BQP002", slug: SlugMissingPartitionFilter, aliases: []string{LegacySlugMissingPartitionFilter}},
		{code: "BQP003", slug: SlugClusteringFilter, aliases: []string{LegacySlugClusteringFilter}},
		{code: "BQP004", slug: "select-star-persistent", schema: new(schemaBQP004())},
		{code: "BQP005", slug: "select-star-external"},
		{code: "BQP006", slug: "non-sargable-partition-predicate"},
		{code: "BQP007", slug: "unbounded-information-schema"},
		{code: "BQP008", slug: "multi-consumer-heavy-cte", schema: new(schemaBQP008())},
		{code: "BQP009", slug: "self-join-dedup"},
		{code: "BQP010", slug: "unfiltered-cross-join"},
		{code: "BQP011", slug: "numeric-before-shuffle"},
		{code: "BQP012", slug: "bignumeric-overuse"},
		{code: "BQP013", slug: "count-distinct-approx"},
		{code: "BQP014", slug: "order-by-without-limit-in-write"},
		{code: "BQP015", slug: "dml-in-procedural-loop"},
		{code: "BQP016", slug: "ddl-missing-require-partition-filter"},
		{code: "BQP017", slug: "cluster-low-cardinality-lead"},
		{code: "BQP018", slug: "unused-unnest"},
		{code: "BQP019", slug: "function-wrapped-join-key"},
		{code: "BQP020", slug: "delete-all-use-truncate"},
		{code: "BQP021", slug: "wildcard-table-unbounded"},
		{code: "BQC001", slug: "not-in-nullable-subquery"},
		{code: "BQC002", slug: "comma-unnest-drops-rows"},
		{code: "BQC003", slug: "merge-partition-purge-trap"},
		{code: "BQC004", slug: "unshielded-rollback-in-exception"},
		{code: "BQC005", slug: "prohibited-stmt-in-transaction"},
		{code: "BQC006", slug: "division-without-safe-divide"},
		{code: "BQC007", slug: "window-default-range-frame"},
		{code: "BQC008", slug: "float64-equality"},
		{code: "BQC009", slug: "recursive-cte-union-distinct"},
		{code: "BQC010", slug: "not-in-list-with-null"},
		{code: "BQC011", slug: "implicit-timezone-temporal"},
		{code: "BQC012", slug: "concat-nullable-arg"},
		{code: "BQC013", slug: "insert-without-column-list"},
		{code: "BQC014", slug: "unrounded-float64-output", schema: new(schemaBQC014())},
		{code: "BQC015", slug: "float64-column-equality"},
		{code: "BQM001", slug: "ml-scaler-missing-over"},
		{code: "BQM002", slug: "unbounded-ai-inference"},
		{code: "BQM003", slug: "cte-inlined-ai-inference"},
		{code: "BQM004", slug: "ml-external-feature-transform"},
		{code: "BQM005", slug: "materialized-view-unsupported"},
		{code: "BQG001", slug: "gql-unbounded-path-quantifier", schema: new(schemaBQG001())},
		{code: "BQG002", slug: "gql-missing-acyclic-guard", schema: new(schemaBQG002())},
		{code: "BQG003", slug: "gql-raw-element-return"},
		{code: "BQG004", slug: "gql-unused-declare-or-let"},
		{code: "BQI001", slug: "prefer-qualify"},
		{code: "BQI002", slug: "prefer-countif"},
		{code: "BQI003", slug: "prefer-logical-agg"},
		{code: "BQI004", slug: "prefer-group-by-all"},
		{code: "BQI005", slug: "prefer-chained-calls", schema: new(schemaBQI005())},
		{code: "BQI006", slug: "prefer-with-expression", schema: new(schemaBQI006())},
		{code: "BQI007", slug: "prefer-named-window"},
		{code: "BQI008", slug: "prefer-if-over-case"},
		{code: "BQI009", slug: "pipe-prefer-extend"},
		{code: "BQI010", slug: "prefer-typed-literal"},
		{code: "BQI011", slug: "legacy-sql-syntax"},
		{code: "BQN001", slug: "dataset-naming-layer", schema: new(schemaBQN001())},
		{code: "BQN002", slug: "table-naming-suffix", schema: new(schemaBQN002())},
		{code: "BQN003", slug: "column-iso11179-class-word", schema: new(schemaBQN003())},
		{code: "BQN004", slug: "class-word-type-mismatch", schema: new(schemaBQN004())},
		{code: "BQN", schema: new(schemaBQNFamily())},
		{code: "BQL001", slug: "unused-noqa"},
		{code: "BQL002", slug: "unknown-noqa-code"},
		{code: "BQL003", slug: "format-drift"},
	}
}

// --- Typed rule option decode/validate helpers ---

func validateEnumOption(field, val string, allowed ...string) error {
	if slices.Contains(allowed, val) {
		return nil
	}

	return fmt.Errorf("%s=%q: %w", field, val, ErrInvalidLintOption)
}

func validateRegexOption(field, pattern string) error {
	if _, err := regexp.Compile(pattern); err != nil {
		return fmt.Errorf("%s=%q: %w: %w", field, pattern, err, ErrInvalidLintOption)
	}

	return nil
}

func setPtrBool(dst RuleOptions, key string, val *bool) {
	if val != nil {
		dst[key] = *val
	}
}

func setPtrString(dst RuleOptions, key string, val *string) {
	if val != nil {
		dst[key] = *val
	}
}

func setPtrInt(dst RuleOptions, key string, val *int) {
	if val != nil {
		dst[key] = *val
	}
}

func setSliceStrings(dst RuleOptions, md toml.MetaData, rawKey, key string, vals []string) {
	if vals != nil || md.IsDefined("lint", "rules", rawKey, key) {
		if vals == nil {
			dst[key] = []string{}
		} else {
			dst[key] = slices.Clone(vals)
		}
	}
}

func schemaAliasing() ruleSchema {
	type opts struct {
		Aliasing *string `toml:"aliasing"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.String("aliasing"); ok {
			return validateEnumOption("aliasing", v, "explicit", "implicit")
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrString(out, "aliasing", t.Aliasing)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaForceEnable() ruleSchema {
	type opts struct {
		ForceEnable *bool `toml:"force_enable"`
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrBool(out, "force_enable", t.ForceEnable)

			return out, nil
		},
	}
}

func schemaAL03() ruleSchema {
	type opts struct {
		AllowScalar *bool `toml:"allow_scalar"`
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrBool(out, "allow_scalar", t.AllowScalar)

			return out, nil
		},
	}
}

func schemaAL05() ruleSchema {
	type opts struct {
		AliasCaseCheck *string `toml:"alias_case_check"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.String("alias_case_check"); ok {
			return validateEnumOption("alias_case_check", v, "dialect", "case_insensitive", "quoted_cs_sensitive")
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrString(out, "alias_case_check", t.AliasCaseCheck)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaAL06() ruleSchema {
	type opts struct {
		MinAliasLength *int `toml:"min_alias_length"`
		MaxAliasLength *int `toml:"max_alias_length"`
	}

	validate := func(m RuleOptions) error {
		minLen, hasMin := m.Int("min_alias_length")
		maxLen, hasMax := m.Int("max_alias_length")
		if hasMin && minLen < 1 {
			return fmt.Errorf("min_alias_length=%d: %w", minLen, ErrInvalidLintOption)
		}

		if hasMax && maxLen < 1 {
			return fmt.Errorf("max_alias_length=%d: %w", maxLen, ErrInvalidLintOption)
		}

		if hasMin && hasMax && maxLen < minLen {
			return fmt.Errorf("max_alias_length=%d < min_alias_length=%d: %w", maxLen, minLen, ErrInvalidLintOption)
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrInt(out, "min_alias_length", t.MinAliasLength)
			setPtrInt(out, "max_alias_length", t.MaxAliasLength)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaAM04() ruleSchema {
	type opts struct {
		AllowCTEAndTempStar *bool `toml:"allow_cte_and_temp_star"`
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrBool(out, "allow_cte_and_temp_star", t.AllowCTEAndTempStar)

			return out, nil
		},
	}
}

func schemaAM05() ruleSchema {
	type opts struct {
		FullyQualifyJoinTypes *string `toml:"fully_qualify_join_types"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.String("fully_qualify_join_types"); ok {
			return validateEnumOption("fully_qualify_join_types", v, "inner", "outer", "both")
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrString(out, "fully_qualify_join_types", t.FullyQualifyJoinTypes)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaAM06() ruleSchema {
	type opts struct {
		GroupByAndOrderByStyle *string `toml:"group_by_and_order_by_style"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.String("group_by_and_order_by_style"); ok {
			return validateEnumOption("group_by_and_order_by_style", v, "consistent", "explicit", "implicit")
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrString(out, "group_by_and_order_by_style", t.GroupByAndOrderByStyle)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaAM09() ruleSchema {
	type opts struct {
		RequireOrderByWithoutOffset *bool `toml:"require_order_by_without_offset"`
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrBool(out, "require_order_by_without_offset", t.RequireOrderByWithoutOffset)

			return out, nil
		},
	}
}

func schemaBQ01() ruleSchema {
	type opts struct {
		ForbidWithExpressions *bool `toml:"forbid_with_expressions"`
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrBool(out, "forbid_with_expressions", t.ForbidWithExpressions)

			return out, nil
		},
	}
}

func schemaCV01() ruleSchema {
	type opts struct {
		PreferredNotEqualStyle *string `toml:"preferred_not_equal_style"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.String("preferred_not_equal_style"); ok {
			return validateEnumOption("preferred_not_equal_style", v, "c_style", "ansi", "consistent")
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrString(out, "preferred_not_equal_style", t.PreferredNotEqualStyle)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaCV02() ruleSchema {
	type opts struct {
		IgnoreChainedIfnull *bool `toml:"ignore_chained_ifnull"`
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrBool(out, "ignore_chained_ifnull", t.IgnoreChainedIfnull)

			return out, nil
		},
	}
}

func schemaCV04() ruleSchema {
	type opts struct {
		PreferCount  *string `toml:"prefer_count"`
		PreferCount1 *bool   `toml:"prefer_count_1"`
		PreferCount0 *bool   `toml:"prefer_count_0"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.String("prefer_count"); ok {
			return validateEnumOption("prefer_count", v, "star", "1", "0")
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrString(out, "prefer_count", t.PreferCount)
			setPtrBool(out, "prefer_count_1", t.PreferCount1)
			setPtrBool(out, "prefer_count_0", t.PreferCount0)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaCV09() ruleSchema {
	type opts struct {
		BlockedWords []string `toml:"blocked_words"`
		BlockedRegex *string  `toml:"blocked_regex"`
		MatchSource  *bool    `toml:"match_source"`
	}

	validate := func(m RuleOptions) error {
		if words, ok := m.Strings("blocked_words"); ok {
			if err := validateNonEmptyStrings("blocked_words", words); err != nil {
				return err
			}
		}

		if pat, ok := m.String("blocked_regex"); ok {
			return validateRegexOption("blocked_regex", pat)
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, rawKey string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setSliceStrings(out, md, rawKey, "blocked_words", t.BlockedWords)
			setPtrString(out, "blocked_regex", t.BlockedRegex)
			setPtrBool(out, "match_source", t.MatchSource)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaRF02() ruleSchema {
	type opts struct {
		IgnoreWords                       []string `toml:"ignore_words"`
		IgnoreWordsRegex                  *string  `toml:"ignore_words_regex"`
		SubqueriesIgnoreExternalReference *bool    `toml:"subqueries_ignore_external_references"`
	}

	validate := func(m RuleOptions) error {
		if words, ok := m.Strings("ignore_words"); ok {
			if err := validateNonEmptyStrings("ignore_words", words); err != nil {
				return err
			}
		}

		if pat, ok := m.String("ignore_words_regex"); ok {
			return validateRegexOption("ignore_words_regex", pat)
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, rawKey string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setSliceStrings(out, md, rawKey, "ignore_words", t.IgnoreWords)
			setPtrString(out, "ignore_words_regex", t.IgnoreWordsRegex)
			setPtrBool(out, "subqueries_ignore_external_references", t.SubqueriesIgnoreExternalReference)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaRF03() ruleSchema {
	type opts struct {
		SingleTableReferences *string `toml:"single_table_references"`
		ForceEnable           *bool   `toml:"force_enable"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.String("single_table_references"); ok {
			return validateEnumOption("single_table_references", v, "consistent", "qualified", "unqualified")
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrString(out, "single_table_references", t.SingleTableReferences)
			setPtrBool(out, "force_enable", t.ForceEnable)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaRF04() ruleSchema {
	type opts struct {
		UnquotedPolicy   *string  `toml:"unquoted_identifiers_policy"`
		QuotedPolicy     *string  `toml:"quoted_identifiers_policy"`
		IgnoreWords      []string `toml:"ignore_words"`
		IgnoreWordsRegex *string  `toml:"ignore_words_regex"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.String("unquoted_identifiers_policy"); ok {
			if err := validateEnumOption("unquoted_identifiers_policy", v, "all", "aliases", "column_aliases", "none"); err != nil {
				return err
			}
		}

		if v, ok := m.String("quoted_identifiers_policy"); ok {
			if err := validateEnumOption("quoted_identifiers_policy", v, "all", "aliases", "column_aliases", "none"); err != nil {
				return err
			}
		}

		if words, ok := m.Strings("ignore_words"); ok {
			if err := validateNonEmptyStrings("ignore_words", words); err != nil {
				return err
			}
		}

		if pat, ok := m.String("ignore_words_regex"); ok {
			return validateRegexOption("ignore_words_regex", pat)
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, rawKey string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrString(out, "unquoted_identifiers_policy", t.UnquotedPolicy)
			setPtrString(out, "quoted_identifiers_policy", t.QuotedPolicy)
			setSliceStrings(out, md, rawKey, "ignore_words", t.IgnoreWords)
			setPtrString(out, "ignore_words_regex", t.IgnoreWordsRegex)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaRF05() ruleSchema {
	type opts struct {
		AllowSpaceInIdentifier      *bool    `toml:"allow_space_in_identifier"`
		AdditionalAllowedCharacters *string  `toml:"additional_allowed_characters"`
		IgnoreWords                 []string `toml:"ignore_words"`
		IgnoreWordsRegex            *string  `toml:"ignore_words_regex"`
	}

	validate := func(m RuleOptions) error {
		if words, ok := m.Strings("ignore_words"); ok {
			if err := validateNonEmptyStrings("ignore_words", words); err != nil {
				return err
			}
		}

		if pat, ok := m.String("ignore_words_regex"); ok {
			return validateRegexOption("ignore_words_regex", pat)
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, rawKey string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrBool(out, "allow_space_in_identifier", t.AllowSpaceInIdentifier)
			setPtrString(out, "additional_allowed_characters", t.AdditionalAllowedCharacters)
			setSliceStrings(out, md, rawKey, "ignore_words", t.IgnoreWords)
			setPtrString(out, "ignore_words_regex", t.IgnoreWordsRegex)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaRF06() ruleSchema {
	type opts struct {
		PreserveTablePathBackticks *bool    `toml:"preserve_table_path_backticks"`
		CaseSensitive              *bool    `toml:"case_sensitive"`
		IgnoreWords                []string `toml:"ignore_words"`
	}

	validate := func(m RuleOptions) error {
		if words, ok := m.Strings("ignore_words"); ok {
			return validateNonEmptyStrings("ignore_words", words)
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, rawKey string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrBool(out, "preserve_table_path_backticks", t.PreserveTablePathBackticks)
			setPtrBool(out, "case_sensitive", t.CaseSensitive)
			setSliceStrings(out, md, rawKey, "ignore_words", t.IgnoreWords)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaST05() ruleSchema {
	type opts struct {
		ForbidSubqueryIn *string `toml:"forbid_subquery_in"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.String("forbid_subquery_in"); ok {
			return validateEnumOption("forbid_subquery_in", v, "both", "from", "join")
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrString(out, "forbid_subquery_in", t.ForbidSubqueryIn)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaST09() ruleSchema {
	type opts struct {
		PreferredFirstTableInJoinClause *string `toml:"preferred_first_table_in_join_clause"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.String("preferred_first_table_in_join_clause"); ok {
			return validateEnumOption("preferred_first_table_in_join_clause", v, "earlier", "later")
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrString(out, "preferred_first_table_in_join_clause", t.PreferredFirstTableInJoinClause)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaBQP004() ruleSchema {
	type opts struct {
		AllowCTEs             *bool    `toml:"allow_ctes"`
		AllowTempTables       *bool    `toml:"allow_temp_tables"`
		AllowSelectStarExcept *bool    `toml:"allow_select_star_except"`
		ExemptTables          []string `toml:"exempt_tables"`
	}

	validate := func(m RuleOptions) error {
		if tables, ok := m.Strings("exempt_tables"); ok {
			return validateNonEmptyStrings("exempt_tables", tables)
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, rawKey string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrBool(out, "allow_ctes", t.AllowCTEs)
			setPtrBool(out, "allow_temp_tables", t.AllowTempTables)
			setPtrBool(out, "allow_select_star_except", t.AllowSelectStarExcept)
			setSliceStrings(out, md, rawKey, "exempt_tables", t.ExemptTables)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaBQP008() ruleSchema {
	type opts struct {
		MinConsumers   *int  `toml:"min_consumers"`
		RequireHeavyOp *bool `toml:"require_heavy_op"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.Int("min_consumers"); ok && v < 1 {
			return fmt.Errorf("min_consumers=%d: %w", v, ErrInvalidLintOption)
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrInt(out, "min_consumers", t.MinConsumers)
			setPtrBool(out, "require_heavy_op", t.RequireHeavyOp)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaBQC014() ruleSchema {
	type opts struct {
		DefaultScale *int `toml:"default_scale"`
		AmountScale  *int `toml:"amount_scale"`
		RateScale    *int `toml:"rate_scale"`
	}

	validate := func(m RuleOptions) error {
		for _, k := range []string{"default_scale", "amount_scale", "rate_scale"} {
			if v, ok := m.Int(k); ok && v < 0 {
				return fmt.Errorf("%s=%d: %w", k, v, ErrInvalidLintOption)
			}
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrInt(out, "default_scale", t.DefaultScale)
			setPtrInt(out, "amount_scale", t.AmountScale)
			setPtrInt(out, "rate_scale", t.RateScale)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaBQG001() ruleSchema {
	type opts struct {
		MaxQuantifierBound *int `toml:"max_quantifier_bound"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.Int("max_quantifier_bound"); ok && v < 1 {
			return fmt.Errorf("max_quantifier_bound=%d: %w", v, ErrInvalidLintOption)
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrInt(out, "max_quantifier_bound", t.MaxQuantifierBound)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaBQG002() ruleSchema {
	type opts struct {
		MaxUnguardedHops *int `toml:"max_unguarded_hops"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.Int("max_unguarded_hops"); ok && v < 1 {
			return fmt.Errorf("max_unguarded_hops=%d: %w", v, ErrInvalidLintOption)
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrInt(out, "max_unguarded_hops", t.MaxUnguardedHops)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func schemaBQI005() ruleSchema {
	type opts struct {
		MinNestingDepth *int `toml:"min_nesting_depth"`
		MinChainDepth   *int `toml:"min_chain_depth"`
	}

	validate := func(m RuleOptions) error {
		for _, k := range []string{"min_nesting_depth", "min_chain_depth"} {
			if v, ok := m.Int(k); ok && v < 1 {
				return fmt.Errorf("%s=%d: %w", k, v, ErrInvalidLintOption)
			}
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrInt(out, "min_nesting_depth", t.MinNestingDepth)
			setPtrInt(out, "min_chain_depth", t.MinChainDepth)

			return out, validate(out)
		},
		validateMap: validate,
	}
}

func validateBQNRuleOptions(m RuleOptions) error {
	if pat, ok := m.String("dataset_pattern"); ok {
		if err := validateRegexOption("dataset_pattern", pat); err != nil {
			return err
		}
	}

	for _, key := range []string{"allowed_layers", "ignore_datasets", "table_suffixes", "column_class_words", "exempt_columns"} {
		if vals, ok := m.Strings(key); ok {
			if err := validateNonEmptyStrings(key, vals); err != nil {
				return err
			}
		}
	}

	return nil
}

func schemaBQN001() ruleSchema {
	type opts struct {
		DatasetPattern *string  `toml:"dataset_pattern"`
		AllowedLayers  []string `toml:"allowed_layers"`
		IgnoreDatasets []string `toml:"ignore_datasets"`
	}

	return ruleSchema{
		decode: func(md toml.MetaData, rawKey string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrString(out, "dataset_pattern", t.DatasetPattern)
			setSliceStrings(out, md, rawKey, "allowed_layers", t.AllowedLayers)
			setSliceStrings(out, md, rawKey, "ignore_datasets", t.IgnoreDatasets)

			return out, validateBQNRuleOptions(out)
		},
		validateMap: validateBQNRuleOptions,
	}
}

func schemaBQN002() ruleSchema {
	type opts struct {
		TableSuffixes []string `toml:"table_suffixes"`
	}

	return ruleSchema{
		decode: func(md toml.MetaData, rawKey string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setSliceStrings(out, md, rawKey, "table_suffixes", t.TableSuffixes)

			return out, validateBQNRuleOptions(out)
		},
		validateMap: validateBQNRuleOptions,
	}
}

func schemaBQN003() ruleSchema {
	type opts struct {
		ColumnClassWords []string `toml:"column_class_words"`
		ExemptColumns    []string `toml:"exempt_columns"`
	}

	return ruleSchema{
		decode: func(md toml.MetaData, rawKey string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setSliceStrings(out, md, rawKey, "column_class_words", t.ColumnClassWords)
			setSliceStrings(out, md, rawKey, "exempt_columns", t.ExemptColumns)

			return out, validateBQNRuleOptions(out)
		},
		validateMap: validateBQNRuleOptions,
	}
}

func schemaBQN004() ruleSchema {
	type opts struct {
		ExemptColumns []string `toml:"exempt_columns"`
	}

	return ruleSchema{
		decode: func(md toml.MetaData, rawKey string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setSliceStrings(out, md, rawKey, "exempt_columns", t.ExemptColumns)

			return out, validateBQNRuleOptions(out)
		},
		validateMap: validateBQNRuleOptions,
	}
}

func schemaBQNFamily() ruleSchema {
	type opts struct {
		DatasetPattern   *string  `toml:"dataset_pattern"`
		AllowedLayers    []string `toml:"allowed_layers"`
		IgnoreDatasets   []string `toml:"ignore_datasets"`
		TableSuffixes    []string `toml:"table_suffixes"`
		ColumnClassWords []string `toml:"column_class_words"`
		ExemptColumns    []string `toml:"exempt_columns"`
	}

	return ruleSchema{
		decode: func(md toml.MetaData, rawKey string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrString(out, "dataset_pattern", t.DatasetPattern)
			setSliceStrings(out, md, rawKey, "allowed_layers", t.AllowedLayers)
			setSliceStrings(out, md, rawKey, "ignore_datasets", t.IgnoreDatasets)
			setSliceStrings(out, md, rawKey, "table_suffixes", t.TableSuffixes)
			setSliceStrings(out, md, rawKey, "column_class_words", t.ColumnClassWords)
			setSliceStrings(out, md, rawKey, "exempt_columns", t.ExemptColumns)

			return out, validateBQNRuleOptions(out)
		},
		validateMap: validateBQNRuleOptions,
	}
}
