package rulegen

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/paulourio/bqlang/bqconfig"
)

// lintKeyKind classifies a top-level [lint] key for schema rendering.
type lintKeyKind int

const (
	keyBool lintKeyKind = iota
	keyInt
	keyString
	keyBoolOrMode // bool or "true"/"false"/"auto" string (resolve, format_after_fix)
	keySeverity
	keySelectorList
	keyGlobList
	keySeverityMap
	keyPerFileIgnores
	keyRulesTable
)

// lintKey is one top-level key of the [lint] table, read from the toml tags of
// bqconfig.LintOptions with its default from bqconfig.DefaultLintOptions.
type lintKey struct {
	Name        string
	Kind        lintKeyKind
	Default     any // nil when the default is empty or machine-dependent
	Description string
	Minimum     *int
}

// lintKeyDocs returns the description and minimum of each [lint] key from
// bqconfig.Schema, the one source of the settings' prose. Names, types, and
// defaults come from bqconfig.LintOptions; lintKeys fails when the two
// disagree, so a new or removed key cannot go undocumented.
func lintKeyDocs() map[string]struct {
	desc    string
	minimum *int
} {
	out := map[string]struct {
		desc    string
		minimum *int
	}{}

	for _, s := range bqconfig.Schema() {
		name, ok := strings.CutPrefix(s.Path, "lint.")
		if !ok {
			continue
		}

		doc := out[name]
		doc.desc = s.Description

		if s.Min != nil {
			doc.minimum = new(int(*s.Min))
		}

		out[name] = doc
	}

	return out
}

// machineDependentDefaults lists keys whose bqconfig default depends on the
// host and therefore must not appear in generated artifacts.
var machineDependentDefaults = map[string]bool{"cache_dir": true}

var (
	typeResolveMode    = reflect.TypeFor[bqconfig.ResolveMode]()
	typeFormatAfterFix = reflect.TypeFor[bqconfig.FormatAfterFixMode]()
	typeSeverity       = reflect.TypeFor[bqconfig.Severity]()
	typeSeverityMap    = reflect.TypeFor[map[string]bqconfig.Severity]()
	typePerFileIgnores = reflect.TypeFor[map[string][]string]()
	typeRulesTable     = reflect.TypeFor[map[string]bqconfig.RuleOptions]()
	typeStrings        = reflect.TypeFor[[]string]()
)

// lintKeys reflects over bqconfig.LintOptions in field order.
func lintKeys() ([]lintKey, error) {
	typ := reflect.TypeFor[bqconfig.LintOptions]()
	defaults := reflect.ValueOf(bqconfig.DefaultLintOptions()).Elem()
	seen := make(map[string]bool, typ.NumField())
	out := make([]lintKey, 0, typ.NumField())
	docs := lintKeyDocs()

	for i := range typ.NumField() {
		f := typ.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
		if name == "" || name == "-" {
			continue
		}

		doc, ok := docs[name]
		if !ok {
			return nil, fmt.Errorf("rulegen: [lint] key %q has no entry in bqconfig.Schema", name)
		}

		kind, err := lintKindOf(name, f.Type)
		if err != nil {
			return nil, err
		}

		def := lintDefault(name, defaults.Field(i))
		if kind == keyBoolOrMode {
			// Spell "true"/"false" mode defaults as the TOML booleans users write.
			if b, err := strconv.ParseBool(fmt.Sprint(def)); err == nil {
				def = b
			}
		}

		seen[name] = true
		out = append(out, lintKey{
			Name:        name,
			Kind:        kind,
			Default:     def,
			Description: doc.desc,
			Minimum:     doc.minimum,
		})
	}

	for name := range docs {
		if !seen[name] {
			return nil, fmt.Errorf("rulegen: bqconfig.Schema documents lint.%s, which bqconfig.LintOptions does not define", name)
		}
	}

	return out, nil
}

func lintKindOf(name string, t reflect.Type) (lintKeyKind, error) {
	switch {
	case t == typeResolveMode || t == typeFormatAfterFix:
		return keyBoolOrMode, nil
	case t == typeSeverity:
		return keySeverity, nil
	case t == typeSeverityMap:
		return keySeverityMap, nil
	case t == typePerFileIgnores:
		return keyPerFileIgnores, nil
	case t == typeRulesTable:
		return keyRulesTable, nil
	case t == typeStrings && (name == "exclude" || name == "extend_exclude"):
		return keyGlobList, nil
	case t == typeStrings:
		return keySelectorList, nil
	case t.Kind() == reflect.Bool:
		return keyBool, nil
	case t.Kind() == reflect.Int:
		return keyInt, nil
	case t.Kind() == reflect.String:
		return keyString, nil
	default:
		return 0, fmt.Errorf("rulegen: [lint] key %q has unsupported Go type %s", name, t)
	}
}

func lintDefault(name string, v reflect.Value) any {
	if machineDependentDefaults[name] {
		return nil
	}

	switch v.Kind() {
	case reflect.Bool:
		return v.Bool()
	case reflect.Int:
		return v.Int()
	case reflect.String:
		if v.String() == "" {
			return nil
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
	default:
		return nil
	}
}

// modeValues returns the accepted string spellings for a bool-or-mode key.
func modeValues(name string) []string {
	if name == "resolve" {
		return []string{string(bqconfig.ResolveModeFalse), string(bqconfig.ResolveModeTrue), string(bqconfig.ResolveModeAuto)}
	}

	return []string{string(bqconfig.FormatAfterFixFalse), string(bqconfig.FormatAfterFixTrue), string(bqconfig.FormatAfterFixAuto)}
}

func severityValues() []string {
	return []string{
		string(bqconfig.SeverityError),
		string(bqconfig.SeverityWarning),
		string(bqconfig.SeverityInfo),
		string(bqconfig.SeverityHint),
		string(bqconfig.SeverityOff),
	}
}
