package bqconfig

import (
	"bytes"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	"github.com/paulourio/bqlang/formatter"
)

// SettingKind is the kind of value a configuration key takes, which decides
// the control a settings form shows for it.
type SettingKind string

// Setting kinds.
const (
	KindBool        SettingKind = "bool"
	KindInt         SettingKind = "int"
	KindFloat       SettingKind = "float"
	KindSize        SettingKind = "size"          // "50 GB", "1.5 TiB", "1024"
	KindSizeOrMoney SettingKind = "size_or_money" // a size, or dollars such as "$5"
	KindString      SettingKind = "string"
	KindEnum        SettingKind = "enum"
	// KindBoolOrEnum takes true or false as TOML booleans, or one of Enum
	// as a string, such as resolve = "auto".
	KindBoolOrEnum    SettingKind = "bool_or_enum"
	KindStringList    SettingKind = "string_list"
	KindRuleSelectors SettingKind = "rule_selectors" // rule codes, slugs, prefixes, rule sets
	KindGlobs         SettingKind = "globs"
	KindStringMap     SettingKind = "string_map"
	// KindComplex is a table or an array of tables that has no single form
	// control, such as [[format.styles]] or [lint.rules.<rule>].
	KindComplex SettingKind = "complex"
)

// Combine says how a key's values at several levels combine (docs/config.md
// section 1).
type Combine string

// Combine rules.
const (
	// CombineNearest takes the value from the nearest folder file with its
	// extends chain, or from the user file when no folder file exists.
	CombineNearest Combine = "nearest"
	// CombineAdd adds the keys of every level; the more specific level wins
	// a key. Labels combine this way.
	CombineAdd Combine = "add"
	// CombineStrictest takes the lowest value across the user file and the
	// folder chain, as max_bytes_billed does.
	CombineStrictest Combine = "strictest"
	// CombineFile applies only to the file that sets it: extends and unset.
	CombineFile Combine = "file"
)

// Setting describes one configuration key for a settings form.
type Setting struct {
	// Path is the dotted key path, such as format.keyword_style.
	Path        string
	Title       string
	Description string
	Kind        SettingKind
	// Enum lists the accepted strings of KindEnum and KindBoolOrEnum keys.
	Enum []string
	// Min is the smallest accepted number, when there is one.
	Min *float64
	// Max is the largest accepted number, when there is one.
	Max *float64
	// Default is the built-in value as the file would spell it: bool, int64,
	// float64, string or []string. It is nil when the key has no default, or
	// when the default depends on the machine (lint.cache_dir).
	Default any
	Combine Combine
}

// Validate checks a value for the setting as the configuration decoder
// would, through the decoder's own code, and returns its message without
// the file name. value is what a TOML file holds for the key: bool, an
// integer, float64, string, []string or a table as map[string]any.
func (s Setting) Validate(value any) error {
	return validateSetting(settingCheckPath, s.Path, value)
}

// settingCheckPath is the file name Validate decodes its one-key documents
// as. It is never read.
var settingCheckPath = filepath.Join(string(filepath.Separator), "bqlang-setting", DirName, FileName)

// Schema returns every configuration key a settings form can show, in file
// order: extends and unset, [format], [lint], [cost], then [labels] and
// [billing_labels]. The [ui] table is reserved for the app and has no
// entries. The returned slice is a copy.
func Schema() []Setting {
	out := slices.Clone(schemaOnce())
	for i := range out {
		out[i].Enum = slices.Clone(out[i].Enum)
		if l, ok := out[i].Default.([]string); ok {
			out[i].Default = slices.Clone(l)
		}
	}

	return out
}

// SettingFor returns the setting at path.
func SettingFor(path string) (Setting, bool) {
	for _, s := range schemaOnce() {
		if s.Path == path {
			return s, true
		}
	}

	return Setting{}, false
}

var schemaOnce = sync.OnceValue(buildSchema)

// settingDoc is the hand-written part of a Setting; buildSchema adds the
// defaults from the decoder's default values.
type settingDoc struct {
	path, title, desc string
	kind              SettingKind
	enum              []string
	min               *float64
	max               *float64
}

var (
	printCases    = []string{string(formatter.AsIs), string(formatter.LowerCase), string(formatter.UpperCase)}
	followCases   = []string{"", string(formatter.AsIs), string(formatter.LowerCase), string(formatter.UpperCase)}
	quoteStyles   = []string{string(formatter.AsIsStringStyle), string(formatter.PreferSingleQuote), string(formatter.PreferDoubleQuote)}
	whenValues    = []string{string(formatter.Always), string(formatter.Never), string(formatter.Auto)}
	catalogValues = []string{string(formatter.BigQueryCatalog), string(formatter.EmptyCatalog)}
	modeValues    = []string{"false", "true", "auto"}
	severities    = []string{string(SeverityError), string(SeverityWarning), string(SeverityInfo), string(SeverityHint), string(SeverityOff)}
)

func minimum(v float64) *float64 { return new(v) }
func maximum(v float64) *float64 { return new(v) }

// settingDocs is in Schema order. The [lint] descriptions are also the
// descriptions of docs/schemas/bqlang-lint.schema.json, which internal/rulegen
// renders from Schema.
var settingDocs = []settingDoc{
	{
		path: "extends", title: "Extends", kind: KindString,
		desc: "Folder or file whose settings this file builds on; a relative path resolves against the folder that holds .bqlang.",
	},
	{
		path: "unset", title: "Unset", kind: KindStringList,
		desc: "Dotted setting paths, such as labels.client, that this file removes from the levels it builds on.",
	},

	{
		path: "format.soft_max_cols", title: "Line Width", kind: KindInt, min: minimum(0),
		desc: "Line width the formatter tries to keep within; longer constructs wrap where they can.",
	},
	{
		path: "format.newline_before_clause", title: "Newline Before Clause", kind: KindBool,
		desc: "Start each clause, such as FROM and WHERE, on a new line.",
	},
	{
		path: "format.align_logical_with_clauses", title: "Align AND and OR with Clauses", kind: KindBool,
		desc: "Align AND and OR under the WHERE, ON, HAVING or QUALIFY keyword of their condition.",
	},
	{
		path: "format.align_trailing_comments", title: "Align Trailing Comments", kind: KindBool,
		desc: "Align the comments that end consecutive lines in one column.",
	},
	{
		path: "format.column_list_trailing_comma", title: "Trailing Comma in Select Lists", kind: KindEnum, enum: whenValues,
		desc: "Comma after the last item of a multiline select list: ALWAYS adds one, NEVER removes it, AUTO keeps the input's.",
	},
	{
		path: "format.create_as_parentheses", title: "Parentheses Around AS Queries", kind: KindEnum, enum: whenValues,
		desc: "Parentheses around AS queries in CREATE and EXPORT DATA statements: ALWAYS adds them, NEVER removes outer ones, AUTO keeps the input's.",
	},
	{
		path: "format.indentation", title: "Indentation", kind: KindInt, min: minimum(0),
		desc: "Spaces per indentation level.",
	},
	{
		path: "format.indent_case_when", title: "Indent CASE Branches", kind: KindBool,
		desc: "Indent the WHEN and ELSE branches of a CASE expression.",
	},
	{
		path: "format.indent_with_clause", title: "Indent WITH Entries", kind: KindBool,
		desc: "Indent the common table expressions listed under WITH.",
	},
	{
		path: "format.indent_with_entries", title: "Indent CTE Queries", kind: KindBool,
		desc: "Indent the query inside the parentheses of each common table expression.",
	},
	{
		path: "format.min_joins_to_separate_in_blocks", title: "Joins Before Blank Lines", kind: KindInt, min: minimum(0),
		desc: "Number of joins in a FROM clause from which each join, and the clauses after them, start after a blank line.",
	},
	{
		path: "format.max_cols_for_single_line_select", title: "Columns on One SELECT Line", kind: KindInt, min: minimum(0),
		desc: "Most columns a select list can have and still stay on the line of its SELECT.",
	},
	{
		path: "format.max_params_for_single_line_function", title: "Parameters on One Signature Line", kind: KindInt, min: minimum(0),
		desc: "Most parameters a function or procedure signature can have and still stay on one line.",
	},
	{
		path: "format.function_catalog", title: "Built-in Function Catalog", kind: KindEnum, enum: catalogValues,
		desc: "Catalog that tells built-in functions from user functions: BIGQUERY, or empty to treat every function as a user function.",
	},
	{
		path: "format.builtin_function_name_style", title: "Built-in Function Case", kind: KindEnum, enum: printCases,
		desc: "Letter case of built-in function names such as COUNT.",
	},
	{
		path: "format.function_name_style", title: "Function Case", kind: KindEnum, enum: printCases,
		desc: "Letter case of user function names.",
	},
	{
		path: "format.identifier_style", title: "Identifier Case", kind: KindEnum, enum: printCases,
		desc: "Letter case of unquoted column, alias and other names.",
	},
	{
		path: "format.keyword_style", title: "Keyword Case", kind: KindEnum, enum: printCases,
		desc: "Letter case of SQL keywords.",
	},
	{
		path: "format.type_style", title: "Type Case", kind: KindEnum, enum: printCases,
		desc: "Letter case of type names such as INT64.",
	},
	{
		path: "format.bool_style", title: "Boolean Case", kind: KindEnum, enum: printCases,
		desc: "Letter case of TRUE and FALSE.",
	},
	{
		path: "format.hex_style", title: "Hexadecimal Digit Case", kind: KindEnum, enum: printCases,
		desc: "Letter case of the digits of hexadecimal literals such as 0xFF.",
	},
	{
		path: "format.numeric_style", title: "Numeric Literal Case", kind: KindEnum, enum: printCases,
		desc: "Letter case of the exponent in numeric literals such as 1e10.",
	},
	{
		path: "format.null_style", title: "NULL Case", kind: KindEnum, enum: printCases,
		desc: "Letter case of NULL.",
	},
	{
		path: "format.pseudo_column_style", title: "Pseudo-Column Case", kind: KindEnum, enum: followCases,
		desc: "Letter case of pseudo-columns such as _PARTITIONTIME; empty follows identifier_style.",
	},
	{
		path: "format.table_name_style", title: "Table Name Case", kind: KindEnum, enum: followCases,
		desc: "Letter case of unquoted table paths; empty follows identifier_style.",
	},
	{
		path: "format.query_parameter_style", title: "Query Parameter Case", kind: KindEnum, enum: followCases,
		desc: "Letter case of named query parameters such as @start_date; empty follows identifier_style.",
	},
	{
		path: "format.system_variable_style", title: "System Variable Case", kind: KindEnum, enum: followCases,
		desc: "Letter case of system variables such as @@project_id; empty follows identifier_style.",
	},
	{
		path: "format.bytes_style", title: "Bytes Literal Quotes", kind: KindEnum, enum: quoteStyles,
		desc: "Quotes of bytes literals: a PREFER style uses its quote unless the literal contains it, and AS_IS keeps the input's.",
	},
	{
		path: "format.string_style", title: "String Literal Quotes", kind: KindEnum, enum: quoteStyles,
		desc: "Quotes of string literals: a PREFER style uses its quote unless the literal contains it, and AS_IS keeps the input's.",
	},
	{
		path: "format.styles", title: "Format Styles", kind: KindComplex,
		desc: "Overlays of [format] options for the files that match a glob or a regular expression; the first match wins.",
	},

	{
		path: "lint.enabled", title: "Lint", kind: KindBool,
		desc: "Master switch for bqlint in this configuration scope.",
	},
	{
		path: "lint.resolve", title: "Resolve Against the Catalog", kind: KindBoolOrEnum, enum: modeValues,
		desc: "Catalog resolution: false (AST only), true (resolve against schemas), or \"auto\" (resolve when a catalog is available).",
	},
	{
		path: "lint.select", title: "Select Rules", kind: KindRuleSelectors,
		desc: "Rule selectors to enable. Replaces the inherited selection.",
	},
	{
		path: "lint.extend_select", title: "Also Select", kind: KindRuleSelectors,
		desc: "Rule selectors enabled in addition to select.",
	},
	{
		path: "lint.ignore", title: "Ignore Rules", kind: KindRuleSelectors,
		desc: "Rule selectors to disable. Replaces the inherited ignore list.",
	},
	{
		path: "lint.extend_ignore", title: "Also Ignore", kind: KindRuleSelectors,
		desc: "Rule selectors disabled in addition to ignore.",
	},
	{
		path: "lint.fixable", title: "Fixable Rules", kind: KindRuleSelectors,
		desc: "Rule selectors whose fixes may be applied.",
	},
	{
		path: "lint.unfixable", title: "Unfixable Rules", kind: KindRuleSelectors,
		desc: "Rule selectors whose fixes are never applied.",
	},
	{
		path: "lint.unsafe_fixes", title: "Apply Unsafe Fixes", kind: KindBool,
		desc: "Apply fixes with unsafe applicability.",
	},
	{
		path: "lint.format_after_fix", title: "Format After Fix", kind: KindBoolOrEnum, enum: modeValues,
		desc: "Reformat with bqfmt after applying fixes: true, false, or \"auto\".",
	},
	{
		path: "lint.max_fix_iterations", title: "Fix Passes", kind: KindInt, min: minimum(1), max: maximum(maxAllowedFixIterations),
		desc: "Upper bound on fix passes per file.",
	},
	{
		path: "lint.respect_gitignore", title: "Respect .gitignore", kind: KindBool,
		desc: "Skip files ignored by .gitignore when walking directories.",
	},
	{
		path: "lint.exclude", title: "Exclude Files", kind: KindGlobs,
		desc: "Glob patterns of files to skip. Replaces the inherited list.",
	},
	{
		path: "lint.extend_exclude", title: "Also Exclude", kind: KindGlobs,
		desc: "Glob patterns of files to skip in addition to exclude.",
	},
	{
		path: "lint.cache", title: "Lint Cache", kind: KindBool,
		desc: "Enable the on-disk lint cache. Machine setting; see docs/config.md.",
	},
	{
		path: "lint.cache_dir", title: "Lint Cache Folder", kind: KindString,
		desc: "Directory of the on-disk lint cache. Defaults to the OS user cache directory. Machine setting.",
	},
	{
		path: "lint.cache_max_mb", title: "Lint Cache Size (MiB)", kind: KindInt, min: minimum(0),
		desc: "Size cap of the on-disk lint cache in MiB. Machine setting.",
	},
	{
		path: "lint.fail_on", title: "Fail On", kind: KindEnum, enum: severities,
		desc: "Lowest severity that makes bqlint exit non-zero.",
	},
	{
		path: "lint.preview", title: "Preview", kind: KindBool,
		desc: "Opt in to preview behavior (reserved).",
	},
	{
		path: "lint.severity", title: "Rule Severities", kind: KindComplex,
		desc: "Severity override per rule selector (code, slug, alias, prefix, or ALL).",
	},
	{
		path: "lint.per_file_ignores", title: "Per-File Ignores", kind: KindComplex,
		desc: "Glob pattern to rule selectors ignored for matching files.",
	},
	{
		path: "lint.rules", title: "Rule Options", kind: KindComplex,
		desc: "Per-rule option tables, keyed by rule code, slug, or alias.",
	},

	{
		path: "cost.warn_above", title: "Warn Above", kind: KindSizeOrMoney,
		desc: "Estimated query size, such as \"1 TB\", or cost, such as \"$5\", above which the editor warns.",
	},
	{
		path: "cost.severity", title: "Cost Warning Severity", kind: KindEnum, enum: severities,
		desc: "Severity of the diagnostic for a query estimated above warn_above.",
	},
	{
		path: "cost.price_per_tib", title: "Price per TiB", kind: KindFloat, min: minimum(0),
		desc: "On-demand price per TiB scanned in the configured currency, used to estimate query costs.",
	},
	{
		path: "cost.currency_symbol", title: "Currency Symbol", kind: KindString,
		desc: "Short symbol (such as \"$\" or \"€\") prefixed to formatted query cost estimates; label only, with price_per_tib read in the same currency.",
	},
	{
		path: "cost.max_bytes_billed", title: "Maximum Bytes Billed", kind: KindSize,
		desc: "Largest query bqui runs, such as \"50 GB\"; the lowest limit across your user file and the folder files applies.",
	},

	{
		path: "labels", title: "Labels", kind: KindStringMap,
		desc: "Job labels added to every query; {folder} and {file} expand to the query's folder and file name.",
	},
	{
		path: "billing_labels", title: "Billing Labels", kind: KindComplex,
		desc: "Job labels added when a query is billed to the project that names the table, as in [billing_labels.acme-prod].",
	},
}

func buildSchema() []Setting {
	defaults := settingDefaults()
	out := make([]Setting, 0, len(settingDocs))

	for _, d := range settingDocs {
		combine := CombineNearest

		switch d.path {
		case "extends", "unset":
			combine = CombineFile
		case "labels", "billing_labels":
			combine = CombineAdd
		case "cost.max_bytes_billed":
			combine = CombineStrictest
		}

		out = append(out, Setting{
			Path: d.path, Title: d.title, Description: d.desc, Kind: d.kind,
			Enum: d.enum, Min: d.min, Max: d.max, Default: defaults[d.path], Combine: combine,
		})
	}

	return out
}

// settingDefaults returns the built-in default of each key that has one,
// read from formatter.DefaultPrintOptions, DefaultLintOptions and
// DefaultLSPOptions, spelled as a file would write it.
func settingDefaults() map[string]any {
	out := map[string]any{}

	if keys, err := defaultKeys(); err == nil {
		for k, v := range keys {
			out["format."+k] = v
		}
	}

	def := reflect.ValueOf(DefaultLintOptions()).Elem()
	for i, f := range reflect.VisibleFields(def.Type()) {
		name := tomlName(f)
		if name == "" || name == "cache_dir" { // machine-dependent
			continue
		}

		if v := fileValue(def.Field(i)); v != nil {
			out["lint."+name] = v
		}
	}

	lsp := DefaultLSPOptions()
	out["cost.severity"] = string(lsp.CostDiagnosticSeverity)
	out["cost.price_per_tib"] = lsp.CostPricePerTiBUSD
	out["cost.currency_symbol"] = lsp.CostCurrencySymbol

	return out
}

// fileValue spells a decoded option the way a configuration file writes it:
// bool, int64, float64, string, []string, or a table as map[string]any. It
// returns nil for an empty list or table. A "true" or "false" mode, such as
// lint.resolve, is a TOML boolean.
func fileValue(v reflect.Value) any {
	switch v.Kind() {
	case reflect.Bool:
		return v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int()
	case reflect.Float32, reflect.Float64:
		return v.Float()
	case reflect.String:
		if b, err := strconv.ParseBool(v.String()); err == nil && v.Type() != reflect.TypeFor[string]() {
			return b
		}

		return v.String()
	case reflect.Slice:
		if v.Len() == 0 {
			return nil
		}

		out := make([]string, v.Len())
		for i := range v.Len() {
			out[i] = v.Index(i).String()
		}

		return out
	case reflect.Map:
		if v.Len() == 0 {
			return nil
		}

		out := make(map[string]any, v.Len())
		for it := v.MapRange(); it.Next(); {
			if e := fileValue(it.Value()); e != nil {
				out[it.Key().String()] = e
			}
		}

		return out
	case reflect.Interface:
		if v.IsNil() {
			return nil
		}

		return v.Elem().Interface()
	default:
		return nil
	}
}

// validateSetting decodes a document that holds only value at path, as the
// file cfgPath, and returns the decoder's error without the file name.
func validateSetting(cfgPath, path string, value any) error {
	if value == nil {
		return &settingError{msg: "value must not be nil"}
	}

	doc := value
	for _, seg := range slices.Backward(strings.Split(path, ".")) {
		doc = map[string]any{seg: doc}
	}

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
		return &settingError{msg: fmt.Sprintf("cannot be written to a file: %v", err), err: err}
	}

	if buf.Len() > MaxFileBytes {
		return &settingError{msg: fmt.Sprintf("encoded value exceeds the %d-byte config file limit", MaxFileBytes)}
	}

	parsed, err := parseFile(cfgPath, buf.Bytes())
	if err != nil {
		return newSettingError(err, cfgPath)
	}
	if path == "cost.currency_symbol" && len(parsed.warnings) > 0 {
		msg := strings.TrimPrefix(parsed.warnings[0], "config "+cfgPath+" [cost]: ")
		return &settingError{msg: msg}
	}

	return nil
}

// settingError is a decoder error whose message leaves out the file name,
// for display next to the setting.
type settingError struct {
	msg string
	err error
}

func (e *settingError) Error() string { return e.msg }
func (e *settingError) Unwrap() error { return e.err }

func newSettingError(err error, cfgPath string) *settingError {
	msg, _ := problemText(err, cfgPath)

	return &settingError{msg: msg, err: err}
}

// tomlLineRe matches the prefix BurntSushi/toml puts on a decode error.
var tomlLineRe = regexp.MustCompile(`^toml: line \d+ \(last key "([^"]*)"\): `)

// problemText strips the file name and section from a decoder error. It
// returns the decoder's key when the message carries one.
func problemText(err error, cfgPath string) (msg, key string) {
	msg = err.Error()

	for _, prefix := range []string{"parse config " + cfgPath, "config " + cfgPath} {
		if rest, ok := strings.CutPrefix(msg, prefix); ok {
			msg = rest

			break
		}
	}

	msg = strings.TrimLeft(msg, ": ")

	if strings.HasPrefix(msg, "[") {
		if i := strings.Index(msg, "]: "); i > 0 {
			msg = msg[i+3:]
		}
	}

	if m := tomlLineRe.FindStringSubmatch(msg); m != nil {
		key = m[1]
		msg = msg[len(m[0]):]
	}

	msg = strings.TrimPrefix(msg, "Validate ")

	// "x: invalid lint option: invalid lint option" -> one of each.
	parts := strings.Split(msg, ": ")

	return strings.Join(slices.Compact(parts), ": "), key
}
