package bqconfig

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/directives"
	"github.com/paulourio/bqlang/internal/syntax"
)

// DirectiveProblem reports a syntax, placement, unknown-key, disallowed-key,
// or invalid-value problem found while resolving `-- bqlang:` comment directives.
type DirectiveProblem struct {
	Start   int
	End     int
	Message string
}

type stmtByteRange struct {
	lineStart int
	end       int
	hasSemi   bool
}

// DirectiveOverlay holds the resolved configuration after applying `-- bqlang:`
// directives from a SQL document.
type DirectiveOverlay struct {
	// File is the base configuration with file-wide (header and footer)
	// directives applied.
	File *LoadedConfig
	// Statements maps 0-based top-level statement index to its statement-scoped
	// effective configuration (File overlaid with that statement's directives).
	// Only statements with valid statement-scoped directives are present.
	Statements map[int]*LoadedConfig
	// Problems lists every directive problem across the file (syntax, placement,
	// unknown/disallowed keys, and invalid values).
	Problems []DirectiveProblem

	stmts     []stmtByteRange
	skipFile  bool
	stmtSkip  map[int]bool
	offRanges []directives.FormatOffRange
}

// ContainsDirectiveMarker reports whether src contains a case-insensitive
// "bqlang:" directive marker.
func ContainsDirectiveMarker(src string) bool {
	return syntax.ContainsDirectiveMarker(src)
}

// ForStatement returns the effective configuration for top-level statement
// stmtIndex, falling back to File when no statement-scoped override applies.
func (o *DirectiveOverlay) ForStatement(stmtIndex int) *LoadedConfig {
	if o == nil {
		return nil
	}

	if cfg, ok := o.Statements[stmtIndex]; ok {
		return cfg
	}

	return o.File
}

// StatementAtOffset returns the 0-based top-level statement index covering
// byteOffset (including leading horizontal indentation on a statement's first
// line and trailing lines of an unterminated statement), or -1 when byteOffset
// lies outside every statement.
func (o *DirectiveOverlay) StatementAtOffset(byteOffset int) int {
	if o == nil || byteOffset < 0 {
		return -1
	}

	for i, sp := range o.stmts {
		if byteOffset < sp.lineStart {
			return -1
		}

		if byteOffset < sp.end {
			return i
		}

		if !sp.hasSemi && (i+1 == len(o.stmts) || byteOffset < o.stmts[i+1].lineStart) {
			return i
		}
	}

	return -1
}

// ForOffset returns the effective configuration at byteOffset, applying any
// statement-scoped overrides for StatementAtOffset(byteOffset) and falling
// back to File.
func (o *DirectiveOverlay) ForOffset(byteOffset int) *LoadedConfig {
	if o == nil {
		return nil
	}

	if len(o.Statements) > 0 {
		if si := o.StatementAtOffset(byteOffset); si >= 0 {
			return o.ForStatement(si)
		}
	}

	return o.File
}

// IsFormatSkippedAt reports whether formatting is disabled at byteOffset by a
// file-level `format skip`, a statement-level `format skip`, or an active
// `format off` .. `format on` region.
func (o *DirectiveOverlay) IsFormatSkippedAt(byteOffset int) bool {
	if o == nil || byteOffset < 0 {
		return false
	}

	if o.skipFile {
		return true
	}

	for _, r := range o.offRanges {
		if byteOffset >= r.StartByte && byteOffset <= r.EndByte {
			return true
		}
	}

	if len(o.stmtSkip) > 0 {
		if si := o.StatementAtOffset(byteOffset); si >= 0 && o.stmtSkip[si] {
			return true
		}
	}

	return false
}

// disallowedDirectiveReasons maps configuration schema paths that cannot be
// overridden from inside a SQL file to the reason reported to the user.
var disallowedDirectiveReasons = map[string]string{
	"extends":                 "configuration inheritance cannot be set in a SQL directive",
	"unset":                   "unset is only supported in .bqlang/config.toml",
	"format.styles":           "style overlays belong in .bqlang/config.toml; set format.<option> directly",
	"lint.max_fix_iterations": "max_fix_iterations is a CLI/workspace setting and cannot be set in a SQL directive",
	"lint.respect_gitignore":  "respect_gitignore is a file-discovery setting and cannot be set in a SQL directive",
	"lint.exclude":            "exclude is a file-discovery setting and cannot be set in a SQL directive",
	"lint.extend_exclude":     "extend_exclude is a file-discovery setting and cannot be set in a SQL directive",
	"lint.cache":              "cache settings belong in .bqlang/config.toml or CLI flags",
	"lint.cache_dir":          "cache_dir is a machine setting and cannot be set in a SQL directive",
	"lint.cache_max_mb":       "cache_max_mb is a machine setting and cannot be set in a SQL directive",
	"lint.per_file_ignores":   "per_file_ignores belongs in .bqlang/config.toml; use lint.ignore or lint.extend_ignore directly",
	"billing_labels":          "billing_labels belongs in .bqlang/config.toml; use labels.<key> directly",
}

// DirectiveKeys returns every schema Setting that is allowed in `-- bqlang:`
// directives, in canonical schema order.
func DirectiveKeys() []Setting {
	all := Schema()
	out := make([]Setting, 0, len(all))
	for _, s := range all {
		if _, banned := disallowedDirectiveReasons[s.Path]; banned {
			continue
		}

		if s.Kind == KindComplex {
			continue
		}

		out = append(out, s)
	}

	return out
}

// IsDirectiveKeyAllowed reports whether dotted key path may be set in a
// `-- bqlang:` directive. When disallowed, reason explains why.
func IsDirectiveKeyAllowed(path string) (bool, string) {
	if reason, banned := disallowedDirectiveReasons[path]; banned {
		return false, reason
	}

	if strings.HasPrefix(path, "billing_labels.") {
		return false, disallowedDirectiveReasons["billing_labels"]
	}

	if strings.HasPrefix(path, "ui.") || path == "ui" {
		return false, "ui settings belong in the user configuration file and cannot be set in a SQL directive"
	}

	if strings.HasPrefix(path, "lint.severity.") {
		if len(path) == len("lint.severity.") {
			return false, "missing rule code after lint.severity."
		}

		return true, ""
	}

	if rest, ok := strings.CutPrefix(path, "lint.rules."); ok {
		parts := strings.Split(rest, ".")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return false, "rule options use lint.rules.<rule>.<option>"
		}

		return true, ""
	}

	if strings.HasPrefix(path, "labels.") {
		if len(path) == len("labels.") {
			return false, "missing label key after labels."
		}

		return true, ""
	}

	if s, ok := SettingFor(path); ok {
		if s.Kind == KindComplex {
			return false, path + " cannot be set directly in a SQL directive"
		}

		return true, ""
	}

	return false, ""
}

// ResolveDirectives parses `-- bqlang:` directives in src and returns a
// DirectiveOverlay containing the file-level effective config, any
// statement-scoped configs, and all validation problems. When src contains no
// `bqlang:` marker, it returns immediately with zero cloning.
func (c *LoadedConfig) ResolveDirectives(src string) *DirectiveOverlay {
	if err := syntax.CheckSourceSize(len(src)); err != nil {
		return &DirectiveOverlay{File: c, Problems: []DirectiveProblem{{Message: err.Error()}}}
	}
	if src == "" || !syntax.ContainsDirectiveMarker(src) {
		return &DirectiveOverlay{File: c}
	}

	tokens, mask := syntax.ScanWithFlags(src)
	if !mask.Has(syntax.MaskHasDirective) {
		return &DirectiveOverlay{File: c}
	}

	li := syntax.NewLineIndex(src)
	stmts := syntax.SplitStatements(src, tokens)
	idx := directives.Parse(src, tokens, mask, li, stmts)

	return c.resolveDirectiveIndex(src, idx, stmts)
}

// ResolveDirectivesWithTokens is like ResolveDirectives using pre-scanned
// tokens, trigger mask, line index, and statement spans.
func (c *LoadedConfig) ResolveDirectivesWithTokens(
	src string,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	li *syntax.LineIndex,
	stmts []syntax.StatementSpan,
) *DirectiveOverlay {
	if err := syntax.CheckSourceSize(len(src)); err != nil {
		return &DirectiveOverlay{File: c, Problems: []DirectiveProblem{{Message: err.Error()}}}
	}
	if src == "" || !mask.Has(syntax.MaskHasDirective) {
		return &DirectiveOverlay{File: c}
	}

	if stmts == nil {
		if tokens == nil {
			tokens, _ = syntax.ScanWithFlags(src)
		}

		stmts = syntax.SplitStatements(src, tokens)
	}

	idx := directives.Parse(src, tokens, mask, li, stmts)

	return c.resolveDirectiveIndex(src, idx, stmts)
}

// ApplyDirectives returns a copy of c with file-level `-- bqlang:` directives
// applied, together with any directive problems across src.
func (c *LoadedConfig) ApplyDirectives(src string) (*LoadedConfig, []DirectiveProblem) {
	ov := c.ResolveDirectives(src)

	return ov.File, ov.Problems
}

func (c *LoadedConfig) resolveDirectiveIndex(src string, idx *directives.Index, stmts []syntax.StatementSpan) *DirectiveOverlay {
	ov := &DirectiveOverlay{File: c}
	if idx == nil || !idx.HasAny() {
		return ov
	}

	ov.skipFile = idx.FormatSkipFile
	ov.stmtSkip = idx.StmtFormatSkip
	ov.offRanges = idx.FormatOffRanges

	if len(stmts) > 0 && (len(idx.StmtSettings) > 0 || len(idx.StmtFormatSkip) > 0) {
		ov.stmts = make([]stmtByteRange, len(stmts))
		for i, sp := range stmts {
			ov.stmts[i] = stmtByteRange{
				lineStart: extendStmtLineStart(src, sp.Start),
				end:       sp.End,
				hasSemi:   sp.HasSemicolon,
			}
		}
	}

	for _, p := range idx.Problems {
		ov.Problems = append(ov.Problems, DirectiveProblem{
			Start:   p.Span.Start,
			End:     p.Span.End,
			Message: p.Message,
		})
	}

	base := c
	if base == nil {
		base = DefaultLoadedConfig()
	}

	fileCfg := base
	if len(idx.FileSettings) > 0 {
		cloned := base.Clone()
		probs := applySettingsToConfig(cloned, idx.FileSettings)
		ov.Problems = append(ov.Problems, probs...)
		fileCfg = cloned
	}

	ov.File = fileCfg

	if len(idx.StmtSettings) > 0 {
		ov.Statements = make(map[int]*LoadedConfig, len(idx.StmtSettings))
		for _, stmtIdx := range slices.Sorted(maps.Keys(idx.StmtSettings)) {
			settings := idx.StmtSettings[stmtIdx]
			cloned := fileCfg.Clone()
			probs := applySettingsToConfig(cloned, settings)
			ov.Problems = append(ov.Problems, probs...)
			ov.Statements[stmtIdx] = cloned
		}
	}

	return ov
}

func applySettingsToConfig(cfg *LoadedConfig, settings []directives.Setting) []DirectiveProblem {
	var probs []DirectiveProblem

	for _, s := range settings {
		if err := applyOneSetting(cfg, s); err != nil {
			probs = append(probs, DirectiveProblem{
				Start:   s.KeySpan.Start,
				End:     s.ValueSpan.End,
				Message: err.Error(),
			})
		}
	}

	return probs
}

func applyOneSetting(cfg *LoadedConfig, s directives.Setting) error {
	allowed, reason := IsDirectiveKeyAllowed(s.Key)
	if !allowed {
		if reason != "" {
			return fmt.Errorf("%s: %s", s.Key, reason)
		}

		return fmt.Errorf("unknown bqlang setting %q", s.Key)
	}

	switch {
	case strings.HasPrefix(s.Key, "format."):
		return applyFormatDirective(cfg, strings.TrimPrefix(s.Key, "format."), s)
	case strings.HasPrefix(s.Key, "lint."):
		return applyLintDirective(cfg, strings.TrimPrefix(s.Key, "lint."), s)
	case strings.HasPrefix(s.Key, "cost."):
		return applyCostDirective(cfg, strings.TrimPrefix(s.Key, "cost."), s)
	case strings.HasPrefix(s.Key, "labels."):
		return applyLabelDirective(cfg, strings.TrimPrefix(s.Key, "labels."), s)
	default:
		return fmt.Errorf("unknown bqlang setting %q", s.Key)
	}
}

func applyFormatDirective(cfg *LoadedConfig, field string, s directives.Setting) error {
	if cfg.PrintOptions == nil {
		cfg.PrintOptions = formatter.DefaultPrintOptions()
	}

	if err := cfg.PrintOptions.SetOption(field, s.Value); err != nil {
		return err
	}

	if field == "indentation" {
		cfg.FormatIndentationDefined = true
	}

	return nil
}

func applyCostDirective(cfg *LoadedConfig, field string, s directives.Setting) error {
	if cfg.LSP == nil {
		cfg.LSP = DefaultLSPOptions()
	}

	switch field {
	case "warn_above":
		return applyCostWarnAbove(cfg, s)
	case "severity":
		raw, ok := s.Value.(string)
		if !ok {
			return errors.New("cost.severity expects a string (error, warning, info, hint, or off)")
		}

		sev, err := ParseSeverity(raw)
		if err != nil {
			return fmt.Errorf("cost.severity %q: use error, warning, info, hint or off", raw)
		}

		cfg.LSP.CostDiagnosticSeverity = sev
		cfg.LSPDefined.CostDiagnosticSeverity = true
		cfg.src = nil

		return nil
	case "price_per_tib":
		v, err := asFloat64("cost.price_per_tib", s.Value)
		if err != nil {
			return err
		}

		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("cost.price_per_tib %v: must be a non-negative number", v)
		}

		cfg.LSP.CostPricePerTiBUSD = v
		cfg.LSPDefined.CostPricePerTiBUSD = true
		cfg.src = nil

		return nil
	case "currency_symbol":
		raw, ok := s.Value.(string)
		if !ok {
			return errors.New("cost.currency_symbol expects a string")
		}

		sym, err := NormalizeCurrencySymbol(raw)
		if err != nil {
			return fmt.Errorf("cost.currency_symbol: %w", err)
		}

		cfg.LSP.CostCurrencySymbol = sym
		cfg.LSPDefined.CostCurrencySymbol = true
		cfg.src = nil

		return nil
	case "max_bytes_billed":
		raw := stringFromScalar(s.Value, s.RawValue)
		n, err := ParseBytes(raw)
		if err != nil {
			return fmt.Errorf("cost.max_bytes_billed %q: %w", raw, err)
		}

		cfg.MaxBytesBilled = n

		return nil
	default:
		return fmt.Errorf("unknown cost setting %q", field)
	}
}

func applyCostWarnAbove(cfg *LoadedConfig, s directives.Setting) error {
	raw := strings.TrimSpace(stringFromScalar(s.Value, s.RawValue))
	if usd, ok := strings.CutPrefix(raw, "$"); ok {
		v, err := strconv.ParseFloat(strings.TrimSpace(usd), 64)
		if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("cost.warn_above %q: use a size such as \"1 TB\" or dollars such as \"$5\"", raw)
		}

		cfg.LSP.CostWarningThresholdUSD = v
		cfg.LSP.CostWarningThresholdBytes = 0
		cfg.LSPDefined.CostWarningThresholdUSD = true
		cfg.LSPDefined.CostWarningThresholdBytes = true
		cfg.src = nil

		return nil
	}

	n, err := ParseBytes(raw)
	if err != nil {
		return fmt.Errorf("cost.warn_above %q: %w", raw, err)
	}

	cfg.LSP.CostWarningThresholdBytes = n
	cfg.LSP.CostWarningThresholdUSD = 0
	cfg.LSPDefined.CostWarningThresholdBytes = true
	cfg.LSPDefined.CostWarningThresholdUSD = true
	cfg.src = nil

	return nil
}

func applyLabelDirective(cfg *LoadedConfig, key string, s directives.Setting) error {
	if err := validateLabelKey(key); err != nil {
		return err
	}

	val := stringFromScalar(s.Value, s.RawValue)
	if err := validateLabelValue(key, val); err != nil {
		return err
	}

	cfg.Labels = cfg.Labels.withDirectiveLabel(key, val)

	return nil
}

func applyLintDirective(cfg *LoadedConfig, field string, s directives.Setting) error {
	if cfg.Lint == nil {
		cfg.Lint = DefaultLintOptions()
	}

	if ruleSel, ok := strings.CutPrefix(field, "severity."); ok {
		return applyLintSeverityDirective(cfg, ruleSel, s)
	}

	if ruleRest, ok := strings.CutPrefix(field, "rules."); ok {
		return applyLintRuleOptionDirective(cfg, ruleRest, s)
	}

	if err := applyLintScalarOrList(cfg, field, s); err != nil {
		return err
	}

	cfg.src = nil

	return nil
}

func applyLintSeverityDirective(cfg *LoadedConfig, ruleSel string, s directives.Setting) error {
	raw, ok := s.Value.(string)
	if !ok {
		return fmt.Errorf("lint.severity.%s expects a severity string", ruleSel)
	}

	trimmedSel := strings.TrimSpace(ruleSel)
	if trimmedSel == "" {
		return errors.New("lint.severity: empty rule selector")
	}

	if isRulePresetSelector(trimmedSel) {
		return fmt.Errorf("lint.severity.%s: rule sets are not severity keys; use a rule code, prefix, or ALL", ruleSel)
	}

	sev, err := ParseSeverity(raw)
	if err != nil {
		return fmt.Errorf("lint.severity.%s=%q: use error, warning, info, hint or off", ruleSel, raw)
	}

	if cfg.Lint.Severity == nil {
		cfg.Lint.Severity = make(map[string]Severity)
	}

	cfg.Lint.Severity[CanonicalRuleCode(trimmedSel)] = sev
	cfg.LintDefined.Severity = true
	cfg.src = nil

	return nil
}

func applyLintRuleOptionDirective(cfg *LoadedConfig, rest string, s directives.Setting) error {
	ruleKey, optName, ok := strings.Cut(rest, ".")
	if !ok || ruleKey == "" || optName == "" {
		return fmt.Errorf("lint.rules.%s: expected lint.rules.<rule>.<option>", rest)
	}

	spec, found := lookupRuleSchema(ruleKey)
	if !found {
		return fmt.Errorf("lint.rules.%s: unknown rule %q", rest, ruleKey)
	}

	optSpec, optFound := findRuleOptionSpec(spec.options, optName)
	if !optFound {
		return fmt.Errorf("lint.rules.%s: unknown option %q", rest, optName)
	}

	coercedVal, err := coerceDirectiveRuleOptionValue(optSpec, s)
	if err != nil {
		return fmt.Errorf("lint.rules.%s: %w", rest, err)
	}

	cand := make(RuleOptions)
	if existing, exists := cfg.Lint.RuleConfig(spec.canonicalKey); exists {
		maps.Copy(cand, existing)
	}

	cand[optSpec.Name] = coercedVal
	if err := validateRuleSchemaMap(cand, spec); err != nil {
		return fmt.Errorf("lint.rules.%s: %w", rest, err)
	}

	if cfg.Lint.Rules == nil {
		cfg.Lint.Rules = make(map[string]RuleOptions)
	}

	for k := range cfg.Lint.Rules {
		if k != spec.canonicalKey && normalizeRuleConfigKey(k) == spec.canonicalKey {
			delete(cfg.Lint.Rules, k)
		}
	}

	cfg.Lint.Rules[spec.canonicalKey] = cand
	cfg.LintDefined.Rules = true
	cfg.src = nil

	return nil
}

func coerceDirectiveRuleOptionValue(optSpec RuleOptionSpec, s directives.Setting) (any, error) {
	switch optSpec.Type {
	case RuleOptionBool:
		b, ok := s.Value.(bool)
		if !ok {
			return nil, fmt.Errorf("%s expects a boolean", optSpec.Name)
		}

		return b, nil
	case RuleOptionInt:
		switch v := s.Value.(type) {
		case int:
			return v, nil
		case int64:
			if v < math.MinInt || v > math.MaxInt {
				return nil, fmt.Errorf("%s=%d overflows int", optSpec.Name, v)
			}

			return int(v), nil
		default:
			return nil, fmt.Errorf("%s expects an integer", optSpec.Name)
		}
	case RuleOptionString:
		v, ok := s.Value.(string)
		if !ok {
			return nil, fmt.Errorf("%s expects a string", optSpec.Name)
		}

		return v, nil
	case RuleOptionStringArray:
		vals, ok := s.Value.([]string)
		if !ok {
			return nil, fmt.Errorf("%s expects a list of strings", optSpec.Name)
		}

		return slices.Clone(vals), nil
	default:
		return s.Value, nil
	}
}

func applyLintScalarOrList(cfg *LoadedConfig, field string, s directives.Setting) error {
	switch field {
	case "enabled":
		return setLintBool(&cfg.Lint.Enabled, &cfg.LintDefined.Enabled, "lint.enabled", s.Value)
	case "unsafe_fixes":
		return setLintBool(&cfg.Lint.UnsafeFixes, &cfg.LintDefined.UnsafeFixes, "lint.unsafe_fixes", s.Value)
	case "preview":
		return setLintBool(&cfg.Lint.Preview, &cfg.LintDefined.Preview, "lint.preview", s.Value)
	case "resolve":
		var m ResolveMode
		if err := unmarshalBoolOrAutoTOML(&m, "lint.resolve", s.Value); err != nil {
			return err
		}

		cfg.Lint.Resolve = m
		cfg.LintDefined.Resolve = true

		return nil
	case "format_after_fix":
		var m FormatAfterFixMode
		if err := unmarshalBoolOrAutoTOML(&m, "lint.format_after_fix", s.Value); err != nil {
			return err
		}

		cfg.Lint.FormatAfterFix = m
		cfg.LintDefined.FormatAfterFix = true

		return nil
	case "fail_on":
		raw, ok := s.Value.(string)
		if !ok {
			return errors.New("lint.fail_on expects a severity string")
		}

		sev, err := ParseSeverity(raw)
		if err != nil {
			return fmt.Errorf("lint.fail_on=%q: use error, warning, info, hint or off", raw)
		}

		cfg.Lint.FailOn = sev
		cfg.LintDefined.FailOn = true

		return nil
	case "select":
		if err := setRuleSelectorList(&cfg.Lint.Select, &cfg.LintDefined.Select, "lint.select", s.Value, false); err != nil {
			return err
		}

		cfg.Lint.ExtendSelect = nil
		cfg.LintDefined.ExtendSelect = false

		return nil
	case "extend_select":
		return setRuleSelectorList(&cfg.Lint.ExtendSelect, &cfg.LintDefined.ExtendSelect, "lint.extend_select", s.Value, true)
	case "ignore":
		if err := setRuleSelectorList(&cfg.Lint.Ignore, &cfg.LintDefined.Ignore, "lint.ignore", s.Value, false); err != nil {
			return err
		}

		cfg.Lint.ExtendIgnore = nil
		cfg.LintDefined.ExtendIgnore = false

		return nil
	case "extend_ignore":
		return setRuleSelectorList(&cfg.Lint.ExtendIgnore, &cfg.LintDefined.ExtendIgnore, "lint.extend_ignore", s.Value, true)
	case "fixable":
		return setRuleSelectorList(&cfg.Lint.Fixable, &cfg.LintDefined.Fixable, "lint.fixable", s.Value, false)
	case "unfixable":
		return setRuleSelectorList(&cfg.Lint.Unfixable, &cfg.LintDefined.Unfixable, "lint.unfixable", s.Value, false)
	default:
		return fmt.Errorf("unknown lint setting %q", field)
	}
}

func setLintBool(dst, defined *bool, name string, val any) error {
	b, ok := val.(bool)
	if !ok {
		return fmt.Errorf("%s expects a boolean", name)
	}

	*dst = b
	*defined = true

	return nil
}

func setRuleSelectorList(dst *[]string, defined *bool, name string, val any, appendMode bool) error {
	var list []string
	switch v := val.(type) {
	case []string:
		list = v
	case string:
		if strings.TrimSpace(v) != "" {
			list = []string{v}
		}
	default:
		return fmt.Errorf("%s expects a list of rule selectors", name)
	}

	if err := ValidateRuleSelectors(name, list); err != nil {
		return err
	}

	if appendMode {
		*dst = append(slices.Clone(*dst), list...)
	} else {
		*dst = slices.Clone(list)
	}

	*defined = true

	return nil
}

func asFloat64(name string, val any) (float64, error) {
	switch v := val.(type) {
	case float64:
		return v, nil
	case int64:
		return float64(v), nil
	case int:
		return float64(v), nil
	default:
		return 0, fmt.Errorf("%s expects a number", name)
	}
}

func stringFromScalar(val any, raw string) string {
	switch v := val.(type) {
	case string:
		return v
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	default:
		return raw
	}
}

func extendStmtLineStart(src string, stmtStart int) int {
	if stmtStart <= 0 || stmtStart > len(src) {
		return stmtStart
	}

	lineStart := stmtStart
	for lineStart > 0 && src[lineStart-1] != '\n' {
		lineStart--
	}

	for i := lineStart; i < stmtStart; i++ {
		if src[i] != ' ' && src[i] != '\t' {
			return stmtStart
		}
	}

	return lineStart
}
