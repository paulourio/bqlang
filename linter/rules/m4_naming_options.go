package rules

import (
	"crypto/sha256"
	"encoding/binary"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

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

// classWordSpec pairs an ISO 11179 class word suffix with the BigQuery type
// families a column carrying it may have. An empty types list means any type.
type classWordSpec struct {
	suffix string
	types  []string
}

// classWordCatalog is the canonical class-word table: BQN003 derives its
// default suffix list from it and BQN004 its type expectations.
var classWordCatalog = []classWordSpec{
	{suffix: "_id", types: []string{"INT64", "STRING", "BYTES", "NUMERIC"}},
	{suffix: "_sk", types: []string{"INT64", "STRING", "BYTES"}},
	{suffix: "_bk"},
	{suffix: "_hk", types: []string{"BYTES", "STRING"}},
	{suffix: "_hd", types: []string{"BYTES", "STRING"}},
	{suffix: "_nm", types: []string{"STRING"}},
	{suffix: "_cd", types: []string{"STRING", "INT64"}},
	{suffix: "_desc", types: []string{"STRING"}},
	{suffix: "_txt", types: []string{"STRING"}},
	{suffix: "_ind", types: []string{"BOOL"}},
	{suffix: "_dt", types: []string{"DATE"}},
	{suffix: "_ts", types: []string{"TIMESTAMP"}},
	{suffix: "_dtm", types: []string{"DATETIME"}},
	{suffix: "_tm", types: []string{"TIME"}},
	{suffix: "_amt", types: []string{"NUMERIC", "BIGNUMERIC", "INT64"}},
	{suffix: "_qty", types: []string{"INT64", "NUMERIC", "BIGNUMERIC"}},
	{suffix: "_cnt", types: []string{"INT64"}},
	{suffix: "_num", types: []string{"INT64", "NUMERIC", "BIGNUMERIC", "STRING"}},
	{suffix: "_val"},
	{suffix: "_pct", types: []string{"FLOAT64", "NUMERIC", "BIGNUMERIC"}},
	{suffix: "_p", types: []string{"FLOAT64", "NUMERIC", "BIGNUMERIC"}},
	{suffix: "_rt", types: []string{"FLOAT64", "NUMERIC", "BIGNUMERIC"}},
	{suffix: "_json", types: []string{"JSON", "STRING"}},
	{suffix: "_geo", types: []string{"GEOGRAPHY"}},
	{suffix: "_emb", types: []string{"ARRAY"}},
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

var defaultNamingOpts = sync.OnceValue(func() namingOptions {
	return namingOptions{
		datasetPattern: compileNamingPattern(defaultDatasetPattern(defaultNamingLayers)),
		customPattern:  false,
		layers:         defaultNamingLayers,
		tableSuffixes:  normalizeSuffixes(defaultTableSuffixes),
		classWords:     defaultClassWords(),
	}
})

const maxNamingOptionsCacheEntries = 512

type boundedNamingOptionsCache struct {
	mu      sync.RWMutex
	maxSize int
	entries map[[32]byte]namingOptions
}

func newBoundedNamingOptionsCache(maxSize int) *boundedNamingOptionsCache {
	return &boundedNamingOptionsCache{
		maxSize: maxSize,
		entries: make(map[[32]byte]namingOptions),
	}
}

func (c *boundedNamingOptionsCache) get(key [32]byte) (namingOptions, bool) {
	c.mu.RLock()
	v, ok := c.entries[key]
	c.mu.RUnlock()

	return v, ok
}

func (c *boundedNamingOptionsCache) put(key [32]byte, val namingOptions) {
	c.mu.Lock()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxSize {
		clear(c.entries)
	}

	c.entries[key] = val
	c.mu.Unlock()
}

func (c *boundedNamingOptionsCache) len() int {
	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()

	return n
}

func (c *boundedNamingOptionsCache) reset() {
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

var namingOptsCache = newBoundedNamingOptionsCache(maxNamingOptionsCacheEntries)

var namingOptionStringListKeys = [...]string{
	"allowed_layers",
	"table_suffixes",
	"column_class_words",
	"ignore_datasets",
	"exempt_columns",
}

func namingOptionsCacheKey(family, rule bqconfig.RuleOptions) [32]byte {
	var stackBuf [256]byte
	buf := stackBuf[:0]

	buf = appendNamingRuleOptions(buf, 'F', family)
	buf = appendNamingRuleOptions(buf, 'R', rule)

	return sha256.Sum256(buf)
}

func appendNamingRuleOptions(buf []byte, tag byte, opts bqconfig.RuleOptions) []byte {
	buf = append(buf, tag)
	if len(opts) == 0 {
		return append(buf, 0)
	}

	buf = append(buf, 1)
	if pat, ok := opts.String("dataset_pattern"); ok && pat != "" {
		buf = append(buf, 'P')
		buf = binary.LittleEndian.AppendUint64(buf, uint64(len(pat)))
		buf = append(buf, pat...)
	} else {
		buf = append(buf, '-')
	}

	for _, key := range namingOptionStringListKeys {
		buf = appendNamingStringSlice(buf, opts[key])
	}

	return buf
}

func appendNamingStringSlice(buf []byte, raw any) []byte {
	switch typed := raw.(type) {
	case []string:
		buf = append(buf, '[')
		buf = binary.LittleEndian.AppendUint64(buf, uint64(len(typed)))
		for _, s := range typed {
			buf = binary.LittleEndian.AppendUint64(buf, uint64(len(s)))
			buf = append(buf, s...)
		}

		return buf
	case []any:
		for _, elem := range typed {
			if _, ok := elem.(string); !ok {
				return append(buf, '-')
			}
		}

		buf = append(buf, '[')
		buf = binary.LittleEndian.AppendUint64(buf, uint64(len(typed)))
		for _, elem := range typed {
			s, _ := elem.(string)
			buf = binary.LittleEndian.AppendUint64(buf, uint64(len(s)))
			buf = append(buf, s...)
		}

		return buf
	default:
		return append(buf, '-')
	}
}

// loadNamingOptions merges defaults, the [lint.rules.bqn] family table, and
// the [lint.rules.<code>] table. Definition lists (layers, suffixes, class
// words, dataset_pattern) take the most specific value; exemption lists
// (ignore_datasets, exempt_columns) are the union of both tables.
func loadNamingOptions(get func(code string) bqconfig.RuleOptions, code string) namingOptions {
	var family, rule bqconfig.RuleOptions
	if get != nil {
		family = get(namingFamilyKey)
		rule = get(code)
	}

	if len(family) == 0 && len(rule) == 0 {
		return defaultNamingOpts()
	}

	cacheKey := namingOptionsCacheKey(family, rule)
	if cached, ok := namingOptsCache.get(cacheKey); ok {
		return cached
	}

	opts := computeNamingOptions(family, rule)
	namingOptsCache.put(cacheKey, opts)

	return opts
}

func computeNamingOptions(family, rule bqconfig.RuleOptions) namingOptions {
	defaults := defaultNamingOpts()
	layers := pickStrings(rule, family, "allowed_layers", defaults.layers)
	tableSuffixes := defaults.tableSuffixes
	if v, ok := pickCustomStrings(rule, family, "table_suffixes"); ok {
		tableSuffixes = normalizeSuffixes(v)
	}

	classWords := defaults.classWords
	if v, ok := pickCustomStrings(rule, family, "column_class_words"); ok {
		classWords = normalizeSuffixes(v)
	}

	opts := namingOptions{
		layers:         layers,
		tableSuffixes:  tableSuffixes,
		classWords:     classWords,
		ignoreDatasets: unionStrings(rule, family, "ignore_datasets"),
		exemptColumns:  unionStrings(rule, family, "exempt_columns"),
	}

	if pat, ok := rule.String("dataset_pattern"); ok && pat != "" {
		opts.datasetPattern, opts.customPattern = compileNamingPattern(pat), true
	} else if pat, ok = family.String("dataset_pattern"); ok && pat != "" {
		opts.datasetPattern, opts.customPattern = compileNamingPattern(pat), true
	} else if len(layers) == len(defaults.layers) && &layers[0] == &defaults.layers[0] {
		opts.datasetPattern, opts.customPattern = defaults.datasetPattern, false
	} else {
		opts.datasetPattern, opts.customPattern = compileNamingPattern(defaultDatasetPattern(opts.layers)), false
	}

	return opts
}

func pickCustomStrings(rule, family bqconfig.RuleOptions, key string) ([]string, bool) {
	if v, ok := rule.Strings(key); ok {
		return v, true
	}

	if v, ok := family.Strings(key); ok {
		return v, true
	}

	return nil, false
}

func defaultClassWords() []string {
	out := make([]string, len(classWordCatalog))
	for i, cw := range classWordCatalog {
		out[i] = cw.suffix
	}

	return out
}

// defaultDatasetPattern renders <domain>_<subdomain>_(layer|...) as an
// anchored regular expression.
func defaultDatasetPattern(layers []string) string {
	quoted := make([]string, 0, len(layers))
	for _, l := range layers {
		if l = strings.TrimPrefix(strings.TrimSpace(l), "_"); l != "" {
			quoted = append(quoted, regexp.QuoteMeta(l))
		}
	}

	if len(quoted) == 0 {
		return namingNeverMatchRe.String()
	}

	return `^[a-z][a-z0-9]*_[a-z][a-z0-9]*_(` + strings.Join(quoted, "|") + `)$`
}

var (
	namingPatternCache = newBoundedRegexCache(maxRegexCacheEntries)
	namingNeverMatchRe = regexp.MustCompile(`$.^`)
)

// compileNamingPattern compiles pat with a bounded process-wide cache.
// bqconfig validates dataset_pattern at load time, so a compile failure here
// only happens for programmatic options; such a pattern matches nothing rather
// than panicking.
func compileNamingPattern(pat string) *regexp.Regexp {
	return namingPatternCache.getOrCompile(pat, func() *regexp.Regexp {
		return namingNeverMatchRe
	})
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
	if len(patterns) == 0 {
		return false
	}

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

func isASCIIIdent(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}

	return true
}

func hasLowerSuffixFoldASCII(s, lowerSuffix string) bool {
	if len(s) < len(lowerSuffix) {
		return false
	}

	tail := s[len(s)-len(lowerSuffix):]
	for i := range len(lowerSuffix) {
		c := tail[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}

		if c != lowerSuffix[i] {
			return false
		}
	}

	return true
}

// longestSuffix returns the longest entry of suffixes that name ends with.
func longestSuffix(name string, suffixes []string) string {
	best := ""
	if isASCIIIdent(name) {
		for _, s := range suffixes {
			if len(s) > len(best) && hasLowerSuffixFoldASCII(name, s) {
				best = s
			}
		}

		return best
	}

	lower := strings.ToLower(name)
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
	if isASCIIIdent(column) {
		for _, cw := range classWordCatalog {
			if len(cw.suffix) > len(word) && hasLowerSuffixFoldASCII(column, cw.suffix) {
				word, types = cw.suffix, cw.types
			}
		}

		return word, types, len(types) > 0
	}

	lower := strings.ToLower(column)
	for _, cw := range classWordCatalog {
		if len(cw.suffix) > len(word) && strings.HasSuffix(lower, cw.suffix) {
			word, types = cw.suffix, cw.types
		}
	}

	return word, types, len(types) > 0
}
