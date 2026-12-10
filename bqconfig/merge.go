package bqconfig

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// costKeys are the settable [cost] keys.
var costKeys = []string{"warn_above", "severity", "price_per_tib", "currency_symbol", "max_bytes_billed"}

// lintMapFields are [lint] tables whose own keys may be unset one by one.
var lintMapFields = []string{"severity", "per_file_ignores", "rules"}

// unsetValidators check unset entries by their first segment; settings that
// exist only at merge time (labels) are not looked up.
var unsetValidators = map[string]func(p []string) error{
	"format":         validateUnsetFormat,
	"lint":           validateUnsetLint,
	"cost":           validateUnsetCost,
	"labels":         validateUnsetLabels,
	"billing_labels": validateUnsetBilling,
	"ui": func([]string) error {
		return errors.New("ui settings cannot be unset; delete them from your user file")
	},
}

func validateUnsetPath(p []string) error {
	check, ok := unsetValidators[p[0]]
	if !ok {
		return fmt.Errorf("unknown setting %q", p[0])
	}

	return check(p)
}

func validateUnsetFormat(p []string) error {
	if len(p) != 2 {
		return errors.New("use format.<option> or format.styles")
	}

	if p[1] == "styles" {
		return nil
	}

	defaults, err := defaultKeys()
	if err != nil {
		return err
	}

	if _, ok := defaults[p[1]]; !ok {
		return fmt.Errorf("unknown format option %q", p[1])
	}

	return nil
}

func validateUnsetLint(p []string) error {
	if len(p) < 2 {
		return errors.New("use lint.<option>")
	}

	switch p[1] {
	case "severity":
		if len(p) == 2 || len(p) == 3 {
			return nil
		}

		return errors.New("use lint.severity or lint.severity.<rule>")
	case "per_file_ignores":
		if len(p) == 2 || len(p) == 3 {
			return nil
		}

		return errors.New("use lint.per_file_ignores or lint.per_file_ignores.<glob>")
	case "rules":
		if len(p) >= 2 && len(p) <= 4 {
			return nil
		}

		return errors.New("use lint.rules, lint.rules.<rule>, or lint.rules.<rule>.<option>")
	}

	if len(p) != 2 || !hasTOMLField(reflect.TypeFor[LintOptions](), p[1]) {
		return fmt.Errorf("unknown lint option %q", strings.Join(p[1:], "."))
	}

	return nil
}

func validateUnsetCost(p []string) error {
	if len(p) != 2 || !slices.Contains(costKeys, p[1]) {
		return fmt.Errorf("unknown cost option; use one of %s", strings.Join(costKeys, ", "))
	}

	return nil
}

func validateUnsetLabels(p []string) error {
	if len(p) != 2 {
		return errors.New("use labels.<key>")
	}

	return nil
}

func validateUnsetBilling(p []string) error {
	if len(p) < 2 || len(p) > 3 {
		return errors.New("use billing_labels.<project> or billing_labels.<project>.<key>")
	}

	return nil
}

// mergeChild lays child over parent (the result of child's extends chain, or
// nil). The child's unset entries apply to parent first, then the child's own
// keys win. Neither argument is modified. Merged [lint] options are
// validated again, since a valid parent and child can combine into an
// invalid pair (min_alias_length above max_alias_length).
func mergeChild(parent, child *parsedConfig) (*parsedConfig, error) {
	out := newParsedConfig(child.configPath)

	if parent != nil {
		out = parent.cloneLayers()
		// Rebase parent's originating-directory lint globs directly into
		// child.baseDir before applying child's unset entries so
		// per_file_ignores unsets match child-relative globs without losing
		// globs across intermediate extends directories.
		applyRebasedAnchoredGlobs(out.lint, out.lintGlobs, child.baseDir)
	}

	out.configPath, out.baseDir, out.legacy = child.configPath, child.baseDir, child.legacy
	out.extends, out.unsetRaw = child.extends, child.unsetRaw

	// Unset entries remove what less specific levels set; with no parent they
	// still record label removals for the user file's labels.
	for _, p := range child.unsetRaw {
		out.applyUnset(p)
		delete(out.sources, strings.Join(p, "."))
	}

	out.sources = mergeSources(out.sources, out.maxBytes, child)

	maps.Copy(out.format, child.format)

	if child.stylesSet {
		out.stylesSet, out.styleDefs = true, slices.Clone(child.styleDefs)
	}

	out.lsp = MergeLSPOptionsOver(out.lsp, child.lsp, child.lspDefined, nil, LSPDefinedFields{})
	out.lspDefined = orDefined(out.lspDefined, child.lspDefined)
	out.lint = MergeLintOptionsOver(out.lint, child.lint, child.lintDefined, nil, LintDefinedFields{})
	out.lintDefined = mergeLintDefinedFields(out.lintDefined, child.lintDefined)
	out.lintGlobs.mergeChild(child.lintGlobs, child.lintDefined)
	if child.lintDefined.Select && !child.lintDefined.ExtendSelect {
		out.lintDefined.ExtendSelect = false
		delete(out.sources, "lint.extend_select")
	}

	if child.lintDefined.Ignore && !child.lintDefined.ExtendIgnore {
		out.lintDefined.ExtendIgnore = false
		delete(out.sources, "lint.extend_ignore")
	}

	if child.lintDefined.Exclude && !child.lintDefined.ExtendExclude {
		out.lintDefined.ExtendExclude = false
		delete(out.sources, "lint.extend_exclude")
	}

	out.maxBytes = minLimit(out.maxBytes, child.maxBytes)

	for k, v := range child.labels.values {
		out.labels.values[k], out.labels.from[k] = v, child.labels.from[k]
	}

	for project, layer := range child.billing {
		dst, ok := out.billing[project]
		if !ok {
			dst = newLabelLayer()
		}

		for k, v := range layer.values {
			dst.values[k], dst.from[k] = v, layer.from[k]
		}

		out.billing[project] = dst
	}

	out.ui = deepMerge(out.ui, child.ui)
	out.warnings = append(slices.Clone(out.warnings), child.warnings...)

	if parent == nil {
		out.lsp, out.lspDefined = CloneOrDefaultLSPOptions(child.lsp), child.lspDefined
		out.lint, out.lintDefined = cloneLintOptions(child.lint), child.lintDefined
	} else if err := out.lint.Validate(); err != nil {
		if !errors.Is(err, ErrInvalidLintOption) {
			err = fmt.Errorf("%w: %w", err, ErrInvalidLintOption)
		}

		return nil, fmt.Errorf("config %s: %w", child.configPath, err)
	}

	return out.compileOrSelf(), nil
}

// mergeSources lays the keys child sets over the sources of its parent
// chain, after the child's unset entries. The strictest max_bytes_billed
// keeps its file; a child that repeats the parent's limit takes it over.
func mergeSources(parent map[string]string, parentMaxBytes int64, child *parsedConfig) map[string]string {
	out := maps.Clone(parent)
	if out == nil {
		out = map[string]string{}
	}

	for path, file := range child.ownSources() {
		if path == "cost.max_bytes_billed" && parentMaxBytes != 0 && child.maxBytes > parentMaxBytes {
			continue
		}

		out[path] = file
	}

	return out
}

// ownSources lists the Schema paths of the [format], [lint] and [cost] keys
// this file sets itself, before any merge.
func (c *parsedConfig) ownSources() map[string]string {
	out := map[string]string{}

	for k := range c.format {
		out["format."+k] = c.configPath
	}

	if c.stylesSet {
		out["format.styles"] = c.configPath
	}

	defined := reflect.ValueOf(c.lintDefined)
	for f := range reflect.TypeFor[LintOptions]().Fields() {
		if d := defined.FieldByName(f.Name); d.IsValid() && d.Bool() {
			out["lint."+tomlName(f)] = c.configPath
		}
	}

	cost := map[string]bool{
		"cost.warn_above":       c.lspDefined.CostWarningThresholdBytes || c.lspDefined.CostWarningThresholdUSD,
		"cost.severity":         c.lspDefined.CostDiagnosticSeverity,
		"cost.price_per_tib":    c.lspDefined.CostPricePerTiBUSD,
		"cost.currency_symbol":  c.lspDefined.CostCurrencySymbol,
		"cost.max_bytes_billed": c.maxBytes != 0,
	}

	for path, set := range cost {
		if set {
			out[path] = c.configPath
		}
	}

	return out
}

// cloneLayers copies the mergeable fields deeply enough for mergeChild.
func (c *parsedConfig) cloneLayers() *parsedConfig {
	return &parsedConfig{
		configPath:  c.configPath,
		baseDir:     c.baseDir,
		legacy:      c.legacy,
		format:      maps.Clone(c.format),
		styleDefs:   slices.Clone(c.styleDefs),
		stylesSet:   c.stylesSet,
		lsp:         CloneOrDefaultLSPOptions(c.lsp),
		lspDefined:  c.lspDefined,
		lint:        cloneLintOptions(c.lint),
		lintDefined: c.lintDefined,
		lintGlobs:   c.lintGlobs.clone(),
		maxBytes:    c.maxBytes,
		labels:      c.labels.clone(),
		billing:     cloneBilling(c.billing),
		unset:       c.unset.clone(),
		ui:          deepMerge(nil, c.ui),
		extends:     c.extends,
		unsetRaw:    c.unsetRaw,
		warnings:    slices.Clone(c.warnings),
		sources:     maps.Clone(c.sources),
	}
}

func (c *parsedConfig) applyUnset(p []string) {
	switch p[0] {
	case "format":
		if p[1] == "styles" {
			c.stylesSet, c.styleDefs = false, nil
		} else {
			delete(c.format, p[1])
		}
	case "lint":
		c.unsetLint(p[1:])
	case "cost":
		c.unsetCost(p[1])
	case "labels":
		delete(c.labels.values, p[1])
		delete(c.labels.from, p[1])

		if c.unset.labels == nil {
			c.unset.labels = map[string]bool{}
		}

		c.unset.labels[p[1]] = true
	case "billing_labels":
		c.unsetBilling(p[1:])
	}
}

func (c *parsedConfig) unsetBilling(p []string) {
	project := p[0]

	if c.unset.billing == nil {
		c.unset.billing = map[string]map[string]bool{}
	}

	if len(p) == 1 {
		delete(c.billing, project)
		c.unset.billing[project] = nil

		return
	}

	if layer, ok := c.billing[project]; ok {
		delete(layer.values, p[1])
		delete(layer.from, p[1])
	}

	keys, ok := c.unset.billing[project]
	if ok && keys == nil {
		return // already unset entirely
	}

	if keys == nil {
		keys = map[string]bool{}
	}

	keys[p[1]] = true
	c.unset.billing[project] = keys
}

func (c *parsedConfig) unsetCost(key string) {
	def := DefaultLSPOptions()

	switch key {
	case "warn_above":
		c.lsp.CostWarningThresholdBytes, c.lsp.CostWarningThresholdUSD = def.CostWarningThresholdBytes, def.CostWarningThresholdUSD
		c.lspDefined.CostWarningThresholdBytes, c.lspDefined.CostWarningThresholdUSD = false, false
	case "severity":
		c.lsp.CostDiagnosticSeverity, c.lspDefined.CostDiagnosticSeverity = def.CostDiagnosticSeverity, false
	case "price_per_tib":
		c.lsp.CostPricePerTiBUSD, c.lspDefined.CostPricePerTiBUSD = def.CostPricePerTiBUSD, false
	case "currency_symbol":
		c.lsp.CostCurrencySymbol, c.lspDefined.CostCurrencySymbol = def.CostCurrencySymbol, false
	case "max_bytes_billed":
		c.maxBytes = 0
	}
}

// unsetLint resets one [lint] option to its default, or removes one key of a
// [lint] table such as lint.severity.BQP001.
func (c *parsedConfig) unsetLint(p []string) {
	if slices.Contains(lintMapFields, p[0]) && len(p) > 1 {
		c.unsetLintMapEntry(p[0], p[1:])

		return
	}

	defaults := reflect.ValueOf(DefaultLintOptions()).Elem()
	opts := reflect.ValueOf(c.lint).Elem()
	defined := reflect.ValueOf(&c.lintDefined).Elem()
	t := opts.Type()

	for i := range t.NumField() {
		if tomlName(t.Field(i)) != p[0] {
			continue
		}

		opts.Field(i).Set(defaults.Field(i))

		if f := defined.FieldByName(t.Field(i).Name); f.IsValid() && f.Kind() == reflect.Bool {
			f.SetBool(false)
		}
	}

	switch p[0] {
	case "exclude":
		c.lintGlobs.exclude = nil
	case "extend_exclude":
		c.lintGlobs.extendExclude = nil
	case "per_file_ignores":
		c.lintGlobs.perFileIgnores = nil
	}
}

func (c *parsedConfig) unsetLintMapEntry(field string, args []string) {
	switch field {
	case "severity":
		delete(c.lint.Severity, args[0])
		delete(c.lint.Severity, CanonicalRuleCode(args[0]))
		if len(c.lint.Severity) == 0 {
			c.lint.Severity = nil
			c.lintDefined.Severity = false
			delete(c.sources, "lint.severity")
		}
	case "per_file_ignores":
		delete(c.lint.PerFileIgnores, args[0])
		delete(c.lint.PerFileIgnores, normalizeGlobPattern(args[0]))
		c.lintGlobs.unsetPerFileIgnore(c.baseDir, args[0])
		if len(c.lint.PerFileIgnores) == 0 {
			c.lint.PerFileIgnores = nil
			c.lintDefined.PerFileIgnores = false
			delete(c.sources, "lint.per_file_ignores")
		}
	case "rules":
		c.unsetLintRuleEntry(args)
	}
}

func (c *parsedConfig) unsetLintRuleEntry(args []string) {
	ruleKey := normalizeRuleConfigKey(args[0])
	if len(args) == 1 {
		delete(c.lint.Rules, args[0])
		delete(c.lint.Rules, ruleKey)
	} else {
		for _, k := range []string{args[0], ruleKey} {
			rule, ok := c.lint.Rules[k]
			if !ok {
				continue
			}

			rule = maps.Clone(rule)
			delete(rule, args[1])
			if len(rule) == 0 {
				delete(c.lint.Rules, k)
			} else {
				c.lint.Rules[k] = rule
			}
		}
	}

	if len(c.lint.Rules) == 0 {
		c.lint.Rules = nil
		c.lintDefined.Rules = false
		delete(c.sources, "lint.rules")
	}
}

// compileOrSelf compiles the format layers. A compile error can only come
// from values that already passed validation per file, so it is recorded as
// a warning and the defaults stay in place.
func (c *parsedConfig) compileOrSelf() *parsedConfig {
	if err := c.compile(); err != nil {
		c.warnings = append(c.warnings, fmt.Sprintf("config %s [format]: %v", c.configPath, err))
	}

	return c
}

func (c *parsedConfig) compile() error {
	base, err := printOptionsFrom(c.format)
	if err != nil {
		return err
	}

	c.fallback = base
	c.styles = c.styles[:0]

	for _, s := range c.styleDefs {
		keys := maps.Clone(c.format)
		maps.Copy(keys, s.keys)

		opts, err := printOptionsFrom(keys)
		if err != nil {
			return fmt.Errorf("style %q: %w", s.name, err)
		}

		c.styles = append(c.styles, compiledStyle{name: s.name, re: s.re, include: s.include, baseDir: s.baseDir, options: opts})
	}

	return nil
}

func minLimit(a, b int64) int64 {
	switch {
	case a == 0:
		return b
	case b == 0:
		return a
	default:
		return min(a, b)
	}
}

// orDefined ORs every boolean field of two "defined" flag structs.
func orDefined[T any](a, b T) T {
	out := a
	ov := reflect.ValueOf(&out).Elem()
	bv := reflect.ValueOf(b)

	for i := range ov.NumField() {
		if f := ov.Field(i); f.Kind() == reflect.Bool && bv.Field(i).Bool() {
			f.SetBool(true)
		}
	}

	return out
}

// deepMerge lays src over dst: tables merge key by key, everything else
// replaces. It returns a new map and never aliases its inputs' tables.
func deepMerge(dst, src map[string]any) map[string]any {
	if dst == nil && src == nil {
		return nil
	}

	out := make(map[string]any, len(dst)+len(src))

	for k, v := range dst {
		if m, ok := v.(map[string]any); ok {
			v = deepMerge(nil, m)
		}

		out[k] = v
	}

	for k, v := range src {
		sm, sok := v.(map[string]any)
		dm, dok := out[k].(map[string]any)

		switch {
		case sok && dok:
			out[k] = deepMerge(dm, sm)
		case sok:
			out[k] = deepMerge(nil, sm)
		default:
			out[k] = v
		}
	}

	return out
}

func hasTOMLField(t reflect.Type, name string) bool {
	for f := range t.Fields() {
		if tomlName(f) == name {
			return true
		}
	}

	return false
}

func tomlName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("toml"), ",")

	return name
}

var byteUnits = []struct {
	suffix string
	scale  float64
}{
	{"tib", 1 << 40},
	{"tb", 1e12},
	{"gib", 1 << 30},
	{"gb", 1e9},
	{"mib", 1 << 20},
	{"mb", 1e6},
	{"kib", 1 << 10},
	{"kb", 1e3},
	{"b", 1},
}

// ParseBytes parses sizes such as "10 GB", "1.5TiB", "500mb" or "1024".
// Decimal units are powers of 1000 and binary units powers of 1024; "" is 0.
func ParseBytes(s string) (int64, error) {
	s = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	if s == "" {
		return 0, nil
	}

	scale := 1.0

	for _, u := range byteUnits {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			s, scale = num, u.scale

			break
		}
	}

	if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
		if iv < 0 {
			return 0, errors.New("use a size such as \"10 GB\"")
		}

		intScale := int64(scale)
		if intScale > 0 && iv > math.MaxInt64/intScale {
			return 0, errors.New("size is too large")
		}

		return iv * intScale, nil
	}

	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 || math.IsInf(v, 0) || math.IsNaN(v) {
		return 0, errors.New("use a size such as \"10 GB\"")
	}

	const maxInt64Float = 0x1p63

	n := v * scale
	if n >= maxInt64Float {
		return 0, errors.New("size is too large")
	}

	return int64(n), nil
}
