package rules

import (
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/paulourio/bqlang/bqconfig"
)

// namingFamilyKey is the shared [lint.rules.bqn] table consulted by every
// BQN rule before its own [lint.rules.bqn00x] table.
const namingFamilyKey = "BQN"

// defaultNamingLayers lists the BQN001 dataset layer suffixes.
var defaultNamingLayers = []string{
	"01_lnd", "02_str", "03_int", "03_uni", "04_anl",
	"05_fea", "05_feat", "06_trn", "07_inf", "08_met",
}

// defaultTableSuffixes lists the BQN002 Kimball, Data Vault 2.0, ML, and view
// suffixes approved for persistent tables and views.
var defaultTableSuffixes = []string{
	// Kimball dimensional modeling.
	"_fact", "_dim", "_bridge", "_agg", "_snap", "_jnl",
	// Data Vault 2.0.
	"_hub", "_lnk", "_sat", "_pit", "_brg", "_ref",
	// ML feature store, training, inference, and metrics.
	"_feat", "_trn", "_pred", "_met",
	// Views.
	"_vw", "_mvw",
}

// classWordSpec pairs an ISO 11179 class word with the BigQuery type families
// a column carrying it may have. An empty types list means any type.
type classWordSpec struct {
	word  string
	types []string
}

// classWordCatalog is the canonical class-word table: BQN003 derives its
// default suffix list from it and BQN004 its type expectations.
var classWordCatalog = []classWordSpec{
	{word: "id", types: []string{"INT64", "STRING", "BYTES", "NUMERIC"}},
	{word: "sk", types: []string{"INT64", "STRING", "BYTES"}},
	{word: "bk"},
	{word: "hk", types: []string{"BYTES", "STRING"}},
	{word: "hd", types: []string{"BYTES", "STRING"}},
	{word: "nm", types: []string{"STRING"}},
	{word: "cd", types: []string{"STRING", "INT64"}},
	{word: "desc", types: []string{"STRING"}},
	{word: "txt", types: []string{"STRING"}},
	{word: "ind", types: []string{"BOOL"}},
	{word: "dt", types: []string{"DATE"}},
	{word: "ts", types: []string{"TIMESTAMP"}},
	{word: "dtm", types: []string{"DATETIME"}},
	{word: "tm", types: []string{"TIME"}},
	{word: "amt", types: []string{"NUMERIC", "BIGNUMERIC", "INT64"}},
	{word: "qty", types: []string{"INT64", "NUMERIC", "BIGNUMERIC"}},
	{word: "cnt", types: []string{"INT64"}},
	{word: "num", types: []string{"INT64", "NUMERIC", "BIGNUMERIC", "STRING"}},
	{word: "val"},
	{word: "pct", types: []string{"FLOAT64", "NUMERIC", "BIGNUMERIC"}},
	{word: "p", types: []string{"FLOAT64", "NUMERIC", "BIGNUMERIC"}},
	{word: "rt", types: []string{"FLOAT64", "NUMERIC", "BIGNUMERIC"}},
	{word: "json", types: []string{"JSON", "STRING"}},
	{word: "geo", types: []string{"GEOGRAPHY"}},
	{word: "emb", types: []string{"ARRAY"}},
}

// namingOptions is the effective configuration for one BQN rule after the
// [lint.rules.bqn] family table and the per-rule table are merged.
type namingOptions struct {
	datasetPattern *regexp.Regexp
	customPattern  bool
	layers         []string
	ignoreDatasets []string
	tableSuffixes  []string
	classWords     []string
	exemptColumns  []string
}

// loadNamingOptions merges defaults, the [lint.rules.bqn] family table, and
// the [lint.rules.<code>] table. Definition lists (layers, suffixes, class
// words, dataset_pattern) take the most specific value; exemption lists
// (ignore_datasets, exempt_columns) are the union of both tables.
func loadNamingOptions(get func(code string) bqconfig.RuleOptions, code string) namingOptions {
	family := get(namingFamilyKey)
	rule := get(code)

	opts := namingOptions{
		layers:         pickStrings(rule, family, "allowed_layers", defaultNamingLayers),
		tableSuffixes:  normalizeSuffixes(pickStrings(rule, family, "table_suffixes", defaultTableSuffixes)),
		classWords:     normalizeSuffixes(pickStrings(rule, family, "column_class_words", defaultClassWords())),
		ignoreDatasets: unionStrings(rule, family, "ignore_datasets"),
		exemptColumns:  unionStrings(rule, family, "exempt_columns"),
	}

	if pat, ok := rule.String("dataset_pattern"); ok && pat != "" {
		opts.datasetPattern, opts.customPattern = compileNamingPattern(pat), true
	} else if pat, ok = family.String("dataset_pattern"); ok && pat != "" {
		opts.datasetPattern, opts.customPattern = compileNamingPattern(pat), true
	}

	if opts.datasetPattern == nil {
		opts.datasetPattern, opts.customPattern = compileNamingPattern(defaultDatasetPattern(opts.layers)), false
	}

	return opts
}

func defaultClassWords() []string {
	out := make([]string, len(classWordCatalog))
	for i, cw := range classWordCatalog {
		out[i] = "_" + cw.word
	}

	return out
}

// defaultDatasetPattern renders <domain>_<subdomain>_(layer|...) as an
// anchored regular expression.
func defaultDatasetPattern(layers []string) string {
	quoted := make([]string, 0, len(layers))
	for _, l := range layers {
		if l = strings.TrimSpace(l); l != "" {
			quoted = append(quoted, regexp.QuoteMeta(strings.TrimPrefix(l, "_")))
		}
	}

	return `^[a-z][a-z0-9]*_[a-z][a-z0-9]*_(` + strings.Join(quoted, "|") + `)$`
}

var namingPatternCache sync.Map // map[string]*regexp.Regexp

// compileNamingPattern compiles pat once per process. bqconfig validates
// dataset_pattern at load time, so a compile failure here only happens for
// programmatic options; such a pattern matches nothing rather than panicking.
func compileNamingPattern(pat string) *regexp.Regexp {
	if cached, ok := namingPatternCache.Load(pat); ok {
		if re, isRe := cached.(*regexp.Regexp); isRe {
			return re
		}
	}

	re, err := regexp.Compile(pat)
	if err != nil {
		re = regexp.MustCompile(`$.^`)
	}

	namingPatternCache.Store(pat, re)

	return re
}

func pickStrings(rule, family bqconfig.RuleOptions, key string, def []string) []string {
	if v, ok := rule.Strings(key); ok {
		return v
	}

	if v, ok := family.Strings(key); ok {
		return v
	}

	return def
}

func unionStrings(rule, family bqconfig.RuleOptions, key string) []string {
	a, _ := family.Strings(key)
	b, _ := rule.Strings(key)

	out := make([]string, 0, len(a)+len(b))
	for _, s := range slices.Concat(a, b) {
		if s = strings.ToLower(strings.TrimSpace(s)); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}

	return out
}

// normalizeSuffixes lower-cases entries and guarantees a leading underscore,
// so "fact" and "_fact" configure the same suffix.
func normalizeSuffixes(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" || s == "_" {
			continue
		}

		if !strings.HasPrefix(s, "_") {
			s = "_" + s
		}

		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}

	return out
}

// matchesNameList reports whether name equals (case-insensitively) or
// glob-matches (path.Match syntax) any entry of patterns.
func matchesNameList(name string, patterns []string) bool {
	lower := strings.ToLower(name)
	for _, p := range patterns {
		if p == lower {
			return true
		}

		if ok, err := path.Match(p, lower); err == nil && ok {
			return true
		}
	}

	return false
}

// longestSuffix returns the longest entry of suffixes that name ends with.
func longestSuffix(name string, suffixes []string) string {
	lower := strings.ToLower(name)
	best := ""
	for _, s := range suffixes {
		if len(s) > len(best) && strings.HasSuffix(lower, s) {
			best = s
		}
	}

	return best
}

// classWordTypes returns the type families expected for the longest class
// word suffix of column, or ok=false when that class word is untyped or the
// column carries none.
func classWordTypes(column string) (word string, types []string, ok bool) {
	lower := strings.ToLower(column)
	for _, cw := range classWordCatalog {
		suffix := "_" + cw.word
		if strings.HasSuffix(lower, suffix) && len(suffix) > len(word) {
			word, types = suffix, cw.types
		}
	}

	return word, types, len(types) > 0
}
