package bqconfig

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	"github.com/paulourio/bqlang/formatter"
)

// DirName is the folder that holds a folder's configuration
// (docs/config.md): dir/.bqlang/config.toml governs the SQL below dir.
const DirName = ".bqlang"

// FileName is the configuration file every bqlang tool reads, inside DirName
// for a folder and inside os.UserConfigDir()/bqlang for the user file.
const FileName = "config.toml"

// LegacyFileName is the configuration file name before .bqlang/config.toml.
// It is still read in its old layout, with a deprecation warning.
const LegacyFileName = ".bqfmt.toml"

// FolderConfigPath returns the configuration file that governs the SQL below
// dir: dir/.bqlang/config.toml. The file may not exist.
func FolderConfigPath(dir string) string {
	return filepath.Join(dir, DirName, FileName)
}

// IsFolderConfigPath reports whether path names a folder configuration file
// (a config.toml whose parent is a .bqlang folder).
func IsFolderConfigPath(path string) bool {
	return filepath.Base(path) == FileName && filepath.Base(filepath.Dir(path)) == DirName
}

// configBaseDir is the folder a configuration file's relative paths
// (extends, style globs, lint globs) resolve against: the folder that holds
// .bqlang for a folder file, the file's own folder otherwise.
func configBaseDir(cfgPath string) string {
	if IsFolderConfigPath(cfgPath) {
		return filepath.Dir(filepath.Dir(cfgPath))
	}

	return filepath.Dir(cfgPath)
}

// ConfigFileName is the legacy configuration file name.
//
// Deprecated: use FileName for new files and LegacyFileName to recognize old
// ones.
const ConfigFileName = LegacyFileName

// parsedConfig is one config file, or a file merged over its extends chain.
// The *Layer fields are the mergeable source; styles and fallback are compiled
// from them by compile.
type parsedConfig struct {
	configPath string
	baseDir    string
	legacy     bool

	format    map[string]any // [format] keys
	styleDefs []styleLayer
	stylesSet bool

	lsp         *LSPOptions
	lspDefined  LSPDefinedFields
	lint        *LintOptions
	lintDefined LintDefinedFields
	lintGlobs   anchoredLintGlobs
	maxBytes    int64 // [cost] max_bytes_billed; 0 = none

	labels  labelLayer
	billing map[string]labelLayer
	unset   labelUnset
	ui      map[string]any

	extends  string     // absolute path of the parent, "" = none
	unsetRaw [][]string // parsed unset paths of this file only
	warnings []string

	// sources maps the Schema path of each [format], [lint] and [cost] key
	// set in the chain to the file that set it; see Loader.Explain.
	sources map[string]string

	// compiled
	styles   []compiledStyle
	fallback *formatter.PrintOptions
}

type styleLayer struct {
	name    string
	re      *regexp.Regexp
	include string
	keys    map[string]any
	baseDir string
}

type compiledStyle struct {
	name    string
	re      *regexp.Regexp
	include string
	baseDir string
	options *formatter.PrintOptions
}

type rawStyleEntry struct {
	Name    string          `toml:"name"`
	Regex   string          `toml:"regex"`
	Include string          `toml:"include"`
	Options *toml.Primitive `toml:"options"`
}

// rawFile is the config.toml schema. Legacy-only keys are decoded so that a
// config.toml using them gets a pointed error instead of "unknown option".
type rawFile struct {
	Extends       string                       `toml:"extends"`
	Unset         []string                     `toml:"unset"`
	Format        *toml.Primitive              `toml:"format"`
	Lint          *toml.Primitive              `toml:"lint"`
	Cost          *toml.Primitive              `toml:"cost"`
	Labels        map[string]string            `toml:"labels"`
	BillingLabels map[string]map[string]string `toml:"billing_labels"`
	UI            *toml.Primitive              `toml:"ui"`

	LSP          *toml.Primitive `toml:"lsp"`
	Styles       *toml.Primitive `toml:"styles"`
	Options      *toml.Primitive `toml:"options"`
	PrintOptions *toml.Primitive `toml:"print_options"`
	DefaultStyle *toml.Primitive `toml:"default_style"`
}

type rawFormat struct {
	Styles []rawStyleEntry `toml:"styles"`
}

type rawCost struct {
	WarnAbove      *string   `toml:"warn_above"`
	Severity       *Severity `toml:"severity"`
	PricePerTiB    *float64  `toml:"price_per_tib"`
	CurrencySymbol *string   `toml:"currency_symbol"`
	MaxBytesBilled *string   `toml:"max_bytes_billed"`
}

// rawLegacyFile is the .bqfmt.toml schema.
type rawLegacyFile struct {
	DefaultStyle string          `toml:"default_style"`
	Styles       []rawStyleEntry `toml:"styles"`
	Options      *toml.Primitive `toml:"options"`
	PrintOptions *toml.Primitive `toml:"print_options"`
	LSP          *toml.Primitive `toml:"lsp"`
	Lint         *toml.Primitive `toml:"lint"`
}

// legacyOnlyKeys are top-level keys of .bqfmt.toml that config.toml lacks.
var legacyOnlyKeys = []string{"lsp", "styles", "options", "print_options", "default_style"}

// parseAnyFile parses a bqlang configuration file (.bqlang/config.toml, user
// config.toml, or an explicit -config / extends file). Legacy .bqfmt.toml
// files are not supported at runtime; use MigrateLegacy to convert them.
func parseAnyFile(cfgPath string, data []byte) (*parsedConfig, error) {
	abs, err := filepath.Abs(cfgPath)
	if err != nil {
		abs = cfgPath
	}

	return parseFile(abs, data)
}

func newParsedConfig(cfgPath string) *parsedConfig {
	return &parsedConfig{
		configPath: cfgPath,
		baseDir:    configBaseDir(cfgPath),
		format:     map[string]any{},
		lsp:        DefaultLSPOptions(),
		lint:       DefaultLintOptions(),
		labels:     newLabelLayer(),
		billing:    map[string]labelLayer{},
	}
}

func parseFile(cfgPath string, data []byte) (*parsedConfig, error) {
	var raw rawFile

	md, err := toml.Decode(string(data), &raw)
	if err != nil {
		return nil, fmt.Errorf("parse config %s: %w", cfgPath, err)
	}

	if err = rejectLegacyKeys(cfgPath, &raw); err != nil {
		return nil, err
	}

	cfg := newParsedConfig(cfgPath)

	if err = cfg.decodeExtendsAndUnset(raw.Extends, raw.Unset); err != nil {
		return nil, err
	}

	// Typed decodes first: they mark the valid keys for the Undecoded check.
	fmtRaw, styles, err := cfg.validateFormat(md, raw.Format)
	if err != nil {
		return nil, err
	}

	if cfg.lint, cfg.lintDefined, err = decodeLintOptions(cfgPath, cfg.baseDir, md, raw.Lint); err != nil {
		return nil, err
	}

	cfg.lintGlobs = newAnchoredLintGlobs(cfg.baseDir, cfg.lint, cfg.lintDefined)

	if err = cfg.decodeCost(md, raw.Cost); err != nil {
		return nil, err
	}

	for _, k := range md.Undecoded() {
		if len(k) > 0 && k[0] != "ui" { // [ui] belongs to the app, which validates it
			return nil, fmt.Errorf("config %s: unknown option %q", cfgPath, k.String())
		}
	}

	// Generic decodes last: they mark every key.
	if err = cfg.setFormat(md, raw.Format, fmtRaw, styles); err != nil {
		return nil, err
	}

	if err = cfg.setLabels(raw.Labels, raw.BillingLabels); err != nil {
		return nil, err
	}

	if raw.UI != nil {
		if cfg.ui, err = primitiveKeys(md, *raw.UI); err != nil {
			return nil, fmt.Errorf("parse config %s [ui]: %w", cfgPath, err)
		}
	}

	return cfg, nil
}

// validateFormat type-checks [format] and its styles.
func (c *parsedConfig) validateFormat(md toml.MetaData, prim *toml.Primitive) (rawFormat, []styleLayer, error) {
	var fmtRaw rawFormat

	if prim == nil {
		return fmtRaw, nil, nil
	}

	opts := formatter.DefaultPrintOptions()
	if err := md.PrimitiveDecode(*prim, opts); err != nil {
		return fmtRaw, nil, fmt.Errorf("parse config %s [format]: %w", c.configPath, err)
	}

	if err := md.PrimitiveDecode(*prim, &fmtRaw); err != nil {
		return fmtRaw, nil, fmt.Errorf("parse config %s [format]: %w", c.configPath, err)
	}

	if err := opts.Validate(); err != nil {
		return fmtRaw, nil, fmt.Errorf("config %s [format]: %w", c.configPath, err)
	}

	styles := make([]styleLayer, 0, len(fmtRaw.Styles))

	for _, entry := range fmtRaw.Styles {
		style, err := compileStyleLayer(c.configPath, md, entry)
		if err != nil {
			return fmtRaw, nil, err
		}

		style.baseDir = c.baseDir
		styles = append(styles, style)
	}

	return fmtRaw, styles, nil
}

// setFormat records the [format] keys and style overlays.
func (c *parsedConfig) setFormat(md toml.MetaData, prim *toml.Primitive, fmtRaw rawFormat, styles []styleLayer) error {
	if prim == nil {
		return nil
	}

	keys, err := primitiveKeys(md, *prim)
	if err != nil {
		return fmt.Errorf("parse config %s [format]: %w", c.configPath, err)
	}

	delete(keys, "styles")
	c.format = keys

	if !md.IsDefined("format", "styles") {
		return nil
	}

	if err := fillStyleKeys(md, fmtRaw.Styles, styles, nil); err != nil {
		return fmt.Errorf("parse config %s [format]: %w", c.configPath, err)
	}

	c.stylesSet, c.styleDefs = true, styles

	return nil
}

func (c *parsedConfig) decodeCost(md toml.MetaData, prim *toml.Primitive) error {
	if prim == nil {
		return nil
	}

	var cost rawCost
	if err := md.PrimitiveDecode(*prim, &cost); err != nil {
		return fmt.Errorf("parse config %s [cost]: %w", c.configPath, err)
	}

	if err := c.applyCost(cost); err != nil {
		return fmt.Errorf("config %s [cost]: %w", c.configPath, err)
	}

	return nil
}

func rejectLegacyKeys(cfgPath string, raw *rawFile) error {
	switch {
	case raw.LSP != nil:
		return fmt.Errorf("config %s: [lsp] is not part of %s; see docs/config.md section 6 for where each setting moved", cfgPath, FileName)
	case raw.Styles != nil || raw.DefaultStyle != nil:
		return fmt.Errorf("config %s: styles live under [[format.styles]] in %s", cfgPath, FileName)
	case raw.Options != nil || raw.PrintOptions != nil:
		return fmt.Errorf("config %s: formatting options live under [format] in %s", cfgPath, FileName)
	}

	return nil
}

func (c *parsedConfig) decodeExtendsAndUnset(extends string, unset []string) error {
	if extends != "" {
		target := expandHome(extends)
		if !filepath.IsAbs(target) {
			target = filepath.Join(c.baseDir, target)
		}

		c.extends = filepath.Clean(target)
	}

	for _, entry := range unset {
		p, err := parseSettingPath(entry)
		if err != nil {
			return fmt.Errorf("config %s: unset %q: %w", c.configPath, entry, err)
		}

		if err := validateUnsetPath(p); err != nil {
			return fmt.Errorf("config %s: unset %q: %w", c.configPath, entry, err)
		}

		c.unsetRaw = append(c.unsetRaw, p)
	}

	return nil
}

func (c *parsedConfig) applyCost(cost rawCost) error {
	if cost.WarnAbove != nil {
		if err := c.setWarnAbove(*cost.WarnAbove); err != nil {
			return err
		}
	}

	if cost.Severity != nil {
		sev, err := ParseSeverity(string(*cost.Severity))
		if err != nil {
			return fmt.Errorf("severity %q: use error, warning, info, hint or off", *cost.Severity)
		}

		c.lsp.CostDiagnosticSeverity = sev
		c.lspDefined.CostDiagnosticSeverity = true
	}

	if cost.PricePerTiB != nil {
		if *cost.PricePerTiB < 0 || math.IsNaN(*cost.PricePerTiB) || math.IsInf(*cost.PricePerTiB, 0) {
			return fmt.Errorf("price_per_tib %v: must be a non-negative number", *cost.PricePerTiB)
		}

		c.lsp.CostPricePerTiBUSD = *cost.PricePerTiB
		c.lspDefined.CostPricePerTiBUSD = true
	}

	if cost.CurrencySymbol != nil {
		sym, symErr := NormalizeCurrencySymbol(*cost.CurrencySymbol)
		if symErr != nil {
			c.warnings = append(c.warnings, fmt.Sprintf("config %s [cost]: %v; using %q", c.configPath, symErr, DefaultCostCurrencySymbol))
		}

		c.lsp.CostCurrencySymbol = sym
		c.lspDefined.CostCurrencySymbol = true
	}

	if cost.MaxBytesBilled != nil {
		n, err := ParseBytes(*cost.MaxBytesBilled)
		if err != nil {
			return fmt.Errorf("max_bytes_billed %q: %w", *cost.MaxBytesBilled, err)
		}

		c.maxBytes = n
	}

	return nil
}

// setWarnAbove accepts a size ("1 TB") or a dollar amount ("$5").
func (c *parsedConfig) setWarnAbove(raw string) error {
	s := strings.TrimSpace(raw)

	if usd, ok := strings.CutPrefix(s, "$"); ok {
		v, err := strconv.ParseFloat(strings.TrimSpace(usd), 64)
		if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("warn_above %q: use a size such as \"1 TB\" or dollars such as \"$5\"", s)
		}

		c.lsp.CostWarningThresholdUSD = v
		c.lsp.CostWarningThresholdBytes = 0
		c.lspDefined.CostWarningThresholdUSD = true
		c.lspDefined.CostWarningThresholdBytes = true

		return nil
	}

	n, err := ParseBytes(s)
	if err != nil {
		return fmt.Errorf("warn_above %q: %w", s, err)
	}

	c.lsp.CostWarningThresholdBytes = n
	c.lsp.CostWarningThresholdUSD = 0
	c.lspDefined.CostWarningThresholdBytes = true
	c.lspDefined.CostWarningThresholdUSD = true

	return nil
}

func (c *parsedConfig) setLabels(labels map[string]string, billing map[string]map[string]string) error {
	for k, v := range labels {
		if err := validateLabelKey(k); err != nil {
			return fmt.Errorf("config %s [labels]: %w", c.configPath, err)
		}

		if err := validateLabelValue(k, v); err != nil {
			return fmt.Errorf("config %s [labels]: %w", c.configPath, err)
		}

		c.labels.values[k] = v
		c.labels.from[k] = c.configPath
	}

	for project, values := range billing {
		layer := newLabelLayer()

		for k, v := range values {
			if err := validateLabelKey(k); err != nil {
				return fmt.Errorf("config %s [billing_labels.%s]: %w", c.configPath, project, err)
			}

			if err := validateLabelValue(k, v); err != nil {
				return fmt.Errorf("config %s [billing_labels.%s]: %w", c.configPath, project, err)
			}

			layer.values[k] = v
			layer.from[k] = c.configPath
		}

		c.billing[project] = layer
	}

	return nil
}

func parseLegacyFile(cfgPath string, data []byte) (*parsedConfig, error) {
	content := string(data)

	var raw rawLegacyFile

	md, err := toml.Decode(content, &raw)
	if err != nil {
		return nil, fmt.Errorf("parse config %s: %w", cfgPath, err)
	}

	hasStyles := md.IsDefined("styles")

	if n := btoi(hasStyles) + btoi(raw.Options != nil) + btoi(raw.PrintOptions != nil); n > 1 {
		return nil, fmt.Errorf(
			"config %s: conflicting configuration sections; specify at most one of styles, options, or print_options",
			cfgPath,
		)
	}

	cfg := newParsedConfig(cfgPath)
	cfg.legacy = true
	cfg.warnings = append(cfg.warnings, fmt.Sprintf(
		"config %s: %s is deprecated; run `bqfmt config migrate` to move it to %s", cfgPath, LegacyFileName, filepath.Join(DirName, FileName)))

	if cfg.lsp, cfg.lspDefined, err = decodeLSPOptions(cfgPath, cfg.baseDir, md, raw.LSP); err != nil {
		return nil, err
	}

	if cfg.lint, cfg.lintDefined, err = decodeLintOptions(cfgPath, cfg.baseDir, md, raw.Lint); err != nil {
		return nil, err
	}

	cfg.lintGlobs = newAnchoredLintGlobs(cfg.baseDir, cfg.lint, cfg.lintDefined)

	switch {
	case hasStyles:
		if err = cfg.legacyStyles(md, &raw); err != nil {
			return nil, err
		}
	case raw.DefaultStyle != "":
		return nil, fmt.Errorf("config %s: default_style requires a styles section", cfgPath)
	case raw.Options != nil || raw.PrintOptions != nil:
		prim := raw.Options
		if prim == nil {
			prim = raw.PrintOptions
		}

		opts := formatter.DefaultPrintOptions()
		if err = md.PrimitiveDecode(*prim, opts); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", cfgPath, err)
		}

		if undecoded := md.Undecoded(); len(undecoded) > 0 {
			return nil, fmt.Errorf("config %s: unknown option %q", cfgPath, undecoded[0].String())
		}

		if err = opts.Validate(); err != nil {
			return nil, fmt.Errorf("config %s: %w", cfgPath, err)
		}

		if cfg.format, err = primitiveKeys(md, *prim); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", cfgPath, err)
		}
	default:
		if err = cfg.legacyFlat(md, content); err != nil {
			return nil, err
		}
	}

	return cfg, nil
}

func (c *parsedConfig) legacyFlat(md toml.MetaData, content string) error {
	opts := formatter.DefaultPrintOptions()

	mdFlat, err := toml.Decode(content, opts)
	if err != nil {
		return fmt.Errorf("parse config %s: %w", c.configPath, err)
	}

	for _, k := range mdFlat.Undecoded() {
		if len(k) == 0 || (k[0] != "lsp" && k[0] != "lint") {
			return fmt.Errorf("config %s: unknown option %q", c.configPath, k.String())
		}
	}

	for _, k := range md.Undecoded() {
		if len(k) > 0 && (k[0] == "lsp" || k[0] == "lint") {
			return fmt.Errorf("config %s: unknown option %q", c.configPath, k.String())
		}
	}

	if err := opts.Validate(); err != nil {
		return fmt.Errorf("config %s: %w", c.configPath, err)
	}

	var all map[string]any
	if _, err := toml.Decode(content, &all); err != nil {
		return fmt.Errorf("parse config %s: %w", c.configPath, err)
	}

	delete(all, "lsp")
	delete(all, "lint")
	c.format = all

	return nil
}

// legacyStyles converts [[styles]] + default_style. In the legacy layout every
// style is a complete option set over the defaults, so each converted overlay
// carries the defaults for keys it does not set; overlaying it on the base
// then yields exactly the legacy options.
func (c *parsedConfig) legacyStyles(md toml.MetaData, raw *rawLegacyFile) error {
	if len(raw.Styles) == 0 {
		return fmt.Errorf("config %s: styles section must define at least one style", c.configPath)
	}

	defaults, err := defaultFormatKeys()
	if err != nil {
		return err
	}

	seen := map[string]bool{}
	baseIdx := 0

	for i, entry := range raw.Styles {
		if entry.Name != "" {
			if seen[entry.Name] {
				return fmt.Errorf("config %s: duplicate style name %q", c.configPath, entry.Name)
			}

			seen[entry.Name] = true
		}

		if raw.DefaultStyle != "" && entry.Name == raw.DefaultStyle {
			baseIdx = i
		}

		style, err := compileStyleLayer(c.configPath, md, entry)
		if err != nil {
			return err
		}

		style.baseDir = c.baseDir
		c.styleDefs = append(c.styleDefs, style)
	}

	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return fmt.Errorf("config %s: unknown option %q", c.configPath, undecoded[0].String())
	}

	if raw.DefaultStyle != "" && !seen[raw.DefaultStyle] {
		return fmt.Errorf("config %s: default_style %q not found in styles", c.configPath, raw.DefaultStyle)
	}

	if err := fillStyleKeys(md, raw.Styles, c.styleDefs, defaults); err != nil {
		return fmt.Errorf("parse config %s: %w", c.configPath, err)
	}

	c.stylesSet = true
	c.format = maps.Clone(c.styleDefs[baseIdx].keys)

	return nil
}

// compileStyleLayer validates one style entry with a typed decode, which
// also marks its valid keys for the caller's Undecoded check. The generic key
// map is filled afterwards by fillStyleKeys.
func compileStyleLayer(cfgPath string, md toml.MetaData, entry rawStyleEntry) (styleLayer, error) {
	opts := formatter.DefaultPrintOptions()

	if entry.Options != nil {
		if err := md.PrimitiveDecode(*entry.Options, opts); err != nil {
			return styleLayer{}, fmt.Errorf("config %s style %q: %w", cfgPath, entry.Name, err)
		}
	}

	if err := opts.Validate(); err != nil {
		return styleLayer{}, fmt.Errorf("config %s style %q: %w", cfgPath, entry.Name, err)
	}

	style := styleLayer{name: entry.Name, include: entry.Include}

	if entry.Regex != "" {
		re, err := regexp.Compile(entry.Regex)
		if err != nil {
			return styleLayer{}, fmt.Errorf("config %s style %q regex: %w", cfgPath, entry.Name, err)
		}

		style.re = re
	}

	if entry.Include != "" {
		if err := ValidateGlob(entry.Include); err != nil {
			return styleLayer{}, fmt.Errorf("config %s style %q include: %w", cfgPath, entry.Name, err)
		}
	}

	return style, nil
}

// fillStyleKeys sets each style's key map. When complete is non-nil the
// style's keys are laid over it, because legacy styles are complete option
// sets.
func fillStyleKeys(md toml.MetaData, entries []rawStyleEntry, styles []styleLayer, complete map[string]any) error {
	for i, entry := range entries {
		keys := map[string]any{}

		if entry.Options != nil {
			var err error
			if keys, err = primitiveKeys(md, *entry.Options); err != nil {
				return fmt.Errorf("style %q: %w", entry.Name, err)
			}
		}

		if complete != nil {
			full := maps.Clone(complete)
			maps.Copy(full, keys)
			keys = full
		}

		styles[i].keys = keys
	}

	return nil
}

// primitiveKeys decodes a table into a generic map. It marks every key as
// decoded, so callers run it after their Undecoded check.
func primitiveKeys(md toml.MetaData, prim toml.Primitive) (map[string]any, error) {
	keys := map[string]any{}
	if err := md.PrimitiveDecode(prim, &keys); err != nil {
		return nil, err
	}

	return keys, nil
}

var defaultKeys = sync.OnceValues(func() (map[string]any, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(formatter.DefaultPrintOptions()); err != nil {
		return nil, fmt.Errorf("encode default print options: %w", err)
	}

	keys := map[string]any{}
	if _, err := toml.Decode(buf.String(), &keys); err != nil {
		return nil, fmt.Errorf("decode default print options: %w", err)
	}

	return keys, nil
})

func defaultFormatKeys() (map[string]any, error) {
	keys, err := defaultKeys()
	if err != nil {
		return nil, err
	}

	return maps.Clone(keys), nil
}

// printOptionsFrom lays keys over the default options.
func printOptionsFrom(keys map[string]any) (*formatter.PrintOptions, error) {
	opts := formatter.DefaultPrintOptions()
	if len(keys) == 0 {
		return opts, nil
	}

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(keys); err != nil {
		return nil, err
	}

	md, err := toml.Decode(buf.String(), opts)
	if err != nil {
		return nil, err
	}

	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("unknown option %q", undecoded[0].String())
	}

	if err := opts.Validate(); err != nil {
		return nil, err
	}

	return opts, nil
}

func expandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}

	return p
}

func btoi(b bool) int {
	if b {
		return 1
	}

	return 0
}

// parseSettingPath splits a dotted setting path. Segments may be quoted with
// "..." or '...' to contain dots, as in TOML keys.
func parseSettingPath(s string) ([]string, error) {
	var (
		out []string
		cur strings.Builder
	)

	quoted := false
	var quote byte

	for i := range len(s) {
		ch := s[i]

		switch {
		case quoted && ch == quote:
			quoted = false
		case quoted:
			cur.WriteByte(ch)
		case ch == '"' || ch == '\'':
			quoted, quote = true, ch
		case ch == '.':
			if cur.Len() == 0 {
				return nil, errors.New("empty path segment")
			}

			out = append(out, cur.String())
			cur.Reset()
		case ch == ' ' || ch == '\t':
			return nil, errors.New("spaces must be quoted")
		default:
			cur.WriteByte(ch)
		}
	}

	if quoted {
		return nil, errors.New("unterminated quote")
	}

	if cur.Len() == 0 {
		return nil, errors.New("empty path segment")
	}

	return append(out, cur.String()), nil
}
