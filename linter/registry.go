package linter

import (
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/foldkey"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter/rules"
)

// RuleCategory identifies the rule family for reporting, docs, and grouping.
type RuleCategory string

// Canonical rule categories across SQLFluff-compatible and BigQuery-native families.
const (
	CategoryAliasing      RuleCategory = "aliasing"
	CategoryAmbiguous     RuleCategory = "ambiguous"
	CategoryBigQuery      RuleCategory = "bigquery"
	CategoryConvention    RuleCategory = "convention"
	CategoryJinja         RuleCategory = "jinja"
	CategoryReferences    RuleCategory = "references"
	CategoryStructure     RuleCategory = "structure"
	CategoryBQPerformance RuleCategory = "bq-performance"
	CategoryBQCorrectness RuleCategory = "bq-correctness"
	CategoryBQML          RuleCategory = "bq-ml"
	CategoryBQGraph       RuleCategory = "bq-graph"
	CategoryBQIdioms      RuleCategory = "bq-idioms"
	CategoryBQNaming      RuleCategory = "bq-naming"
	CategoryBQMeta        RuleCategory = "bq-meta"
)

// ResolutionMode describes whether a rule uses lexical/AST IR only or requires
// catalog/semantic resolution.
type ResolutionMode uint8

const (
	// ResolutionNone indicates pure lexical or syntactic rules (zero catalog needed).
	ResolutionNone ResolutionMode = iota
	// ResolutionUpgradable indicates hybrid rules that run on AST and upgrade with FlatResolved.
	ResolutionUpgradable
	// ResolutionRequired indicates semantic rules that require FlatResolved.
	ResolutionRequired
)

// Applicability describes how safely a fix may be applied automatically.
type Applicability uint8

const (
	// ApplicabilityNone indicates a diagnostic-only rule without autofixes.
	ApplicabilityNone Applicability = iota
	// ApplicabilityDisplayOnly indicates manual IDE quick-fixes never batch-applied.
	ApplicabilityDisplayOnly
	// ApplicabilityUnsafe indicates autofixes requiring --unsafe-fixes.
	ApplicabilityUnsafe
	// ApplicabilitySafe indicates autofixes safe for batch --fix and source.fixAll.
	ApplicabilitySafe
)

// String returns the canonical snake_case applicability label.
func (a Applicability) String() string {
	switch a {
	case ApplicabilityNone:
		return "none"
	case ApplicabilityDisplayOnly:
		return "display_only"
	case ApplicabilityUnsafe:
		return "unsafe"
	case ApplicabilitySafe:
		return "safe"
	default:
		return "none"
	}
}

// IsolationLevel controls mutual exclusion among fixes applied in the same pass.
type IsolationLevel uint32

// IsolationNonOverlapping allows multiple non-overlapping fixes per pass.
const IsolationNonOverlapping IsolationLevel = 0

// DiagnosticTag classifies diagnostic metadata for LSP 3.17 consumers.
type DiagnosticTag uint8

const (
	// TagUnnecessary marks unused/redundant constructs (LSP DiagnosticTag.Unnecessary).
	TagUnnecessary DiagnosticTag = 1
	// TagDeprecated marks deprecated constructs (LSP DiagnosticTag.Deprecated).
	TagDeprecated DiagnosticTag = 2
)

// Position represents a 0-based line and 0-based UTF-16 character offset.
type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

// Range represents a half-open [Start, End) LSP-compatible source range.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// Edit represents a UTF-8 byte replacement [Start, End) -> NewText in the original source.
type Edit struct {
	Start   int    `json:"start"`
	End     int    `json:"end"`
	NewText string `json:"newText"`
}

// Fix describes a candidate autofix or manual IDE quick-fix for a Diagnostic.
type Fix struct {
	Description    string         `json:"description"`
	Applicability  Applicability  `json:"applicability"`
	IsolationLevel IsolationLevel `json:"isolationLevel,omitempty"`
	Cosmetic       bool           `json:"cosmetic,omitempty"`
	Edits          []Edit         `json:"edits"`
}

// Diagnostic represents a single compiler or lint finding in original source coordinates.
type Diagnostic struct {
	Code     string            `json:"code"`
	Slug     string            `json:"slug"`
	Category RuleCategory      `json:"category"`
	Severity bqconfig.Severity `json:"severity"`
	Start    int               `json:"start"`
	End      int               `json:"end"`
	Range    Range             `json:"range"`
	Message  string            `json:"message"`
	RuleTags []DiagnosticTag   `json:"ruleTags,omitempty"`
	DocURL   string            `json:"docUrl,omitempty"`
	Fixes    []Fix             `json:"fixes,omitempty"`
	NoqaEdit *Edit             `json:"noqaEdit,omitempty"`
}

// RuleMeta holds immutable metadata for a registered lint rule.
type RuleMeta struct {
	ID              RuleID
	Code            string
	Slug            string
	Aliases         []string
	Name            string
	Description     string
	Category        RuleCategory
	DefaultSeverity bqconfig.Severity
	DefaultEnabled  bool
	ResolutionMode  ResolutionMode
	Fixability      Applicability
	Tags            []DiagnosticTag
	DocURL          string
	RequiredTokens  uint64
	RequiredKinds   []googlesql.ASTNodeKind
	Implemented     bool
}

// RuleSpec converts m into a bqconfig.RuleSpec for 5-level config precedence.
func (m RuleMeta) RuleSpec() bqconfig.RuleSpec {
	return bqconfig.RuleSpec{
		Code:            m.Code,
		Slug:            m.Slug,
		Aliases:         slices.Clone(m.Aliases),
		DefaultEnabled:  m.DefaultEnabled,
		DefaultSeverity: m.DefaultSeverity,
		Presets:         m.presets(),
	}
}

// presets returns the rule sets that m's metadata places it in. It is the
// only definition of their membership; bqconfig adds @default and @all.
func (m RuleMeta) presets() bqconfig.RulePresetSet {
	var s bqconfig.RulePresetSet

	switch m.ResolutionMode {
	case ResolutionNone:
		s = s.With(bqconfig.PresetASTOnly).With(bqconfig.PresetNoCatalog)
	case ResolutionRequired:
		s = s.With(bqconfig.PresetSemantic)
	case ResolutionUpgradable:
		s = s.With(bqconfig.PresetNoCatalog)
	}

	if m.Fixability != ApplicabilityNone {
		s = s.With(bqconfig.PresetFixable)
	}

	if m.Fixability == ApplicabilitySafe {
		s = s.With(bqconfig.PresetSafeFix)
	}

	return s
}

type noqaCodeStrings struct {
	sqlLine        string // " -- noqa: CODE"
	jinjaLine      string // " {# noqa: CODE #}"
	jinjaTrimLine  string // "{# noqa: CODE -#}"
	commaCode      string // ", CODE"
	spaceCode      string // " CODE"
	blockBefore    string // "/* noqa: CODE */ "
	blockBeforePad string // " /* noqa: CODE */ "
}

type ruleRegistry struct {
	rules              []RuleMeta
	byCode             map[string]RuleID
	byKey              map[string]RuleID
	byPrefix           map[string]RuleSet
	defaultSet         RuleSet
	allSet             RuleSet
	resolutionRequired RuleSet
	hasLexicalHandler  RuleSet
	hasStmtHandler     RuleSet
	hasScriptHandler   RuleSet
	// byPreset holds each rule set's members, indexed by bqconfig.RulePreset.
	byPreset   []RuleSet
	bindings   [MaxRules]rules.RuleBinding
	dispatcher ASTDispatcher
	// requiredKinds holds each binding's RequiredKinds as a KindPresent-style
	// mask for the statement and script passes; the AST pass reads its own
	// copy in dispatcher.
	requiredKinds [MaxRules][8]uint64
	// specs holds each rule's prepared bqconfig.RuleSpec, indexed like rules.
	specs []bqconfig.RuleSpec
	// noqaStrings holds pre-formatted noqa edit snippets per RuleID to avoid
	// per-diagnostic string concatenation allocations.
	noqaStrings [MaxRules]noqaCodeStrings
}

var globalRegistry = buildGlobalRegistry()

// Rules returns a copy of all 109 canonical rule metadata entries in registration order.
func Rules() []RuleMeta {
	out := make([]RuleMeta, len(globalRegistry.rules))
	for i, m := range globalRegistry.rules {
		out[i] = cloneRuleMeta(m)
	}

	return out
}

// LookupRule finds a single registered rule by canonical code, hyphenated slug,
// or legacy underscore alias (case-insensitive).
func LookupRule(codeOrSlug string) (RuleMeta, bool) {
	id, ok := lookupRuleID(codeOrSlug)
	if !ok {
		return RuleMeta{}, false
	}

	return cloneRuleMeta(globalRegistry.rules[id]), true
}

// LookupRules resolves a rule selector (code, slug, alias, domain prefix,
// rule set such as "@ast-only", "DEFAULT", or "ALL") to matching RuleMeta
// entries.
func LookupRules(selector string) ([]RuleMeta, bool) {
	set, ok := ResolveSelector(selector)
	if !ok {
		return nil, false
	}

	out := make([]RuleMeta, 0, set.Count())
	set.ForEach(func(id RuleID) bool {
		out = append(out, cloneRuleMeta(globalRegistry.rules[id]))

		return true
	})

	return out, true
}

// ResolveSelector resolves a rule selector (code, slug, alias, domain prefix,
// rule set such as "@ast-only", "DEFAULT", or "ALL") to its RuleSet bitmask.
func ResolveSelector(selector string) (RuleSet, bool) {
	trimmed := strings.TrimSpace(selector)
	if trimmed == "" {
		return RuleSet{}, false
	}

	if p, ok := bqconfig.LookupRulePreset(trimmed); ok {
		return globalRegistry.byPreset[p], true
	}

	upper := strings.ToUpper(trimmed)
	switch upper {
	case "ALL":
		return globalRegistry.allSet, true
	case "DEFAULT":
		return globalRegistry.defaultSet, true
	}

	if set, ok := globalRegistry.byPrefix[upper]; ok {
		return set, true
	}

	if id, ok := lookupRuleID(trimmed); ok {
		return RuleSet{}.With(id), true
	}

	return RuleSet{}, false
}

func lookupRuleID(codeOrSlug string) (RuleID, bool) {
	if id, ok := globalRegistry.byCode[codeOrSlug]; ok {
		return id, true
	}

	trimmed := strings.TrimSpace(codeOrSlug)
	if trimmed == "" {
		return InvalidRuleID, false
	}

	if id, ok := foldkey.Lower(globalRegistry.byKey, trimmed); ok {
		return id, true
	}

	if strings.Contains(trimmed, "_") {
		hyphenated := strings.ReplaceAll(strings.ToLower(trimmed), "_", "-")
		if id, ok := globalRegistry.byKey[hyphenated]; ok {
			return id, true
		}
	}

	return InvalidRuleID, false
}

func cloneRuleMeta(m RuleMeta) RuleMeta {
	m.Aliases = slices.Clone(m.Aliases)
	m.Tags = slices.Clone(m.Tags)
	m.RequiredKinds = slices.Clone(m.RequiredKinds)

	return m
}

func buildGlobalRegistry() *ruleRegistry {
	defs := canonicalRuleCatalog()
	reg := &ruleRegistry{
		rules:    make([]RuleMeta, len(defs)),
		specs:    make([]bqconfig.RuleSpec, len(defs)),
		byCode:   make(map[string]RuleID, len(defs)),
		byKey:    make(map[string]RuleID, len(defs)*3),
		byPrefix: make(map[string]RuleSet, 16),
	}

	for i, m := range defs {
		id := RuleID(i)
		m.ID = id
		if m.DefaultSeverity == "" {
			m.DefaultSeverity = bqconfig.SeverityWarning
		}
		if m.DocURL == "" {
			m.DocURL = "https://bqlang.dev/rules/" + strings.ToLower(m.Code)
		}

		reg.rules[i] = m
		reg.specs[i] = m.RuleSpec().Prepared()
		reg.byCode[m.Code] = id
		reg.noqaStrings[id] = noqaCodeStrings{
			sqlLine:        " -- noqa: " + m.Code,
			jinjaLine:      " {# noqa: " + m.Code + " #}",
			jinjaTrimLine:  "{# noqa: " + m.Code + " -#}",
			commaCode:      ", " + m.Code,
			spaceCode:      " " + m.Code,
			blockBefore:    "/* noqa: " + m.Code + " */ ",
			blockBeforePad: " /* noqa: " + m.Code + " */ ",
		}
		reg.allSet = reg.allSet.With(id)
		if m.DefaultEnabled {
			reg.defaultSet = reg.defaultSet.With(id)
		}

		if m.ResolutionMode == ResolutionRequired {
			reg.resolutionRequired = reg.resolutionRequired.With(id)
		}

		prefix := bqconfig.RulePrefix(m.Code)
		if prefix != "" {
			reg.byPrefix[prefix] = reg.byPrefix[prefix].With(id)
		}

		reg.registerKey(m.Code, id)
		reg.registerKey(m.Slug, id)
		for _, alias := range m.Aliases {
			reg.registerKey(alias, id)
		}
	}

	reg.byPreset = presetSets(reg.specs)

	for _, b := range rules.BuiltinRules() {
		reg.registerBinding(b)
	}

	// BQL001, BQL002, and BQL004 depend on final suppression/directive state
	// across all lexical, statement, and script passes and are emitted in
	// linter.go after all rule phases complete.
	for _, entry := range []struct {
		code string
		mask syntax.TokenTriggerMask
	}{
		{"bql001", syntax.MaskHasNoqa | syntax.MaskHasDirective},
		{"bql002", syntax.MaskHasNoqa | syntax.MaskHasDirective},
		{"bql004", syntax.MaskHasDirective},
	} {
		if id, ok := reg.byKey[entry.code]; ok {
			reg.rules[id].Implemented = true
			reg.rules[id].RequiredTokens = uint64(entry.mask)
		}
	}

	return reg
}

// presetSets returns each rule set's members, indexed by
// bqconfig.RulePreset and decided by the same InPreset that selector
// matching calls.
func presetSets(specs []bqconfig.RuleSpec) []RuleSet {
	presets := bqconfig.RulePresets()
	out := make([]RuleSet, len(presets))

	for _, p := range presets {
		for i, spec := range specs {
			if spec.InPreset(p) {
				out[p] = out[p].With(RuleID(i))
			}
		}
	}

	return out
}

func (r *ruleRegistry) registerBinding(b rules.RuleBinding) {
	id, ok := r.byKey[strings.ToLower(b.Code)]
	if !ok {
		return
	}

	r.bindings[id] = b
	r.rules[id].Implemented = true
	r.rules[id].RequiredTokens = uint64(b.RequiredTokens)
	r.rules[id].RequiredKinds = slices.Clone(b.RequiredKinds)
	r.requiredKinds[id] = [8]uint64{}
	sqlir.SetKindMask(&r.requiredKinds[id], b.RequiredKinds...)

	if b.CheckLexical != nil {
		r.hasLexicalHandler = r.hasLexicalHandler.With(id)
	}

	if b.CheckStmt != nil {
		r.hasStmtHandler = r.hasStmtHandler.With(id)
	}

	if b.CheckScript != nil {
		r.hasScriptHandler = r.hasScriptHandler.With(id)
	}

	if b.CheckASTNode != nil {
		r.dispatcher.Register(id, r.rules[id].Code, b.RequiredTokens, b.ASTKinds, b.RequiredKinds, b.CheckASTNode)
	}
}

// admits reports whether a statement, or a script, whose lexical triggers
// are mask and whose node kinds are kindPresent carries every token and node
// kind that rule id's binding requires.
func (r *ruleRegistry) admits(id RuleID, mask syntax.TokenTriggerMask, kindPresent *[8]uint64) bool {
	return mask.Has(r.bindings[id].RequiredTokens) && hasAllKinds(kindPresent, &r.requiredKinds[id])
}

func (r *ruleRegistry) registerKey(key string, id RuleID) {
	lk := strings.ToLower(strings.TrimSpace(key))
	if lk != "" {
		r.byKey[lk] = id
	}
}

func metaEntry(
	code, slug, name, desc string,
	cat RuleCategory,
	defEnabled bool,
	sev bqconfig.Severity,
	res ResolutionMode,
	fix Applicability,
	aliases []string,
	tags ...DiagnosticTag,
) RuleMeta {
	return RuleMeta{
		Code:            code,
		Slug:            slug,
		Aliases:         aliases,
		Name:            name,
		Description:     desc,
		Category:        cat,
		DefaultSeverity: sev,
		DefaultEnabled:  defEnabled,
		ResolutionMode:  res,
		Fixability:      fix,
		Tags:            tags,
	}
}

func canonicalRuleCatalog() []RuleMeta {
	warn := bqconfig.SeverityWarning
	errSev := bqconfig.SeverityError

	return []RuleMeta{
		// 46 SQLFluff-compatible rules
		metaEntry("AL01", "explicit-table-alias", "Explicit table alias", "Enforces explicit AS on table aliases.", CategoryAliasing, false, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("AL02", "explicit-column-alias", "Explicit column alias", "Enforces explicit AS on select column aliases.", CategoryAliasing, false, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("AL03", "unaliased-expression", "Unaliased expression", "Flags anonymous non-column SELECT expressions.", CategoryAliasing, true, bqconfig.SeverityInfo, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("AL04", "duplicate-table-alias", "Duplicate table alias", "Requires unique exposed table names and aliases per FROM clause.", CategoryAliasing, true, errSev, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("AL05", "unused-table-alias", "Unused table alias", "Flags table aliases never referenced in the query scope.", CategoryAliasing, true, warn, ResolutionUpgradable, ApplicabilitySafe, nil, TagUnnecessary),
		metaEntry("AL06", "table-alias-length", "Table alias length", "Enforces configured minimum and maximum table alias lengths.", CategoryAliasing, false, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("AL08", "duplicate-column-alias", "Duplicate column alias", "Flags case-insensitive duplicate output column names in SELECT.", CategoryAliasing, true, warn, ResolutionUpgradable, ApplicabilityNone, nil),
		metaEntry("AL09", "self-alias-column", "Self-alias column", "Flags redundant exact-case col AS col aliases.", CategoryAliasing, true, warn, ResolutionNone, ApplicabilitySafe, nil, TagUnnecessary),

		metaEntry("AM01", "distinct-with-group-by", "DISTINCT with GROUP BY", "Flags redundant SELECT DISTINCT paired with GROUP BY.", CategoryAmbiguous, true, warn, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("AM03", "ambiguous-order-by", "Ambiguous ORDER BY", "Requires explicit ASC when mixed sort directions appear in ORDER BY.", CategoryAmbiguous, false, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("AM04", "unknown-column-count", "Unknown column count", "Flags wildcard projections whose output column count cannot be determined.", CategoryAmbiguous, false, warn, ResolutionUpgradable, ApplicabilityDisplayOnly, nil),
		metaEntry("AM05", "unqualified-join", "Unqualified JOIN", "Requires explicit join type such as INNER JOIN instead of bare JOIN.", CategoryAmbiguous, false, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("AM06", "inconsistent-group-order-refs", "Inconsistent GROUP/ORDER references", "Flags mixing ordinal positions and named references in GROUP BY or ORDER BY.", CategoryAmbiguous, true, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("AM07", "mismatched-set-columns", "Mismatched set-op columns", "Flags set operations with mismatched projection column counts.", CategoryAmbiguous, true, errSev, ResolutionUpgradable, ApplicabilityNone, nil),
		metaEntry("AM08", "implicit-cross-join", "Implicit cross join", "Flags non-UNNEST comma joins and conditionless JOIN clauses.", CategoryAmbiguous, true, warn, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("AM09", "limit-offset-without-order-by", "LIMIT/OFFSET without ORDER BY", "Flags LIMIT/OFFSET queries lacking a deterministic ORDER BY.", CategoryAmbiguous, true, warn, ResolutionNone, ApplicabilityNone, nil),

		metaEntry("BQ01", "forbid-with-expression", "Forbid WITH expression", "Optional ban on GoogleSQL inline WITH() expressions.", CategoryBigQuery, false, warn, ResolutionNone, ApplicabilityNone, nil),

		metaEntry("CV01", "not-equal-style", "Not-equal operator style", "Normalizes != and <> inequality operator style.", CategoryConvention, false, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("CV02", "prefer-coalesce", "Prefer COALESCE", "Prefers COALESCE(a, b) over standalone IFNULL(a, b).", CategoryConvention, false, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("CV04", "count-rows-style", "COUNT rows style", "Normalizes COUNT(1) and COUNT(0) to COUNT(*).", CategoryConvention, true, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("CV05", "null-comparison", "NULL comparison", "Flags = NULL, != NULL, and <> NULL instead of IS [NOT] NULL.", CategoryConvention, true, errSev, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("CV07", "top-level-statement-brackets", "Top-level statement brackets", "Flags redundant outer parentheses around standalone queries.", CategoryConvention, true, warn, ResolutionNone, ApplicabilitySafe, nil, TagUnnecessary),
		metaEntry("CV08", "prefer-left-join", "Prefer LEFT JOIN", "Flags RIGHT [OUTER] JOIN in favor of LEFT JOIN.", CategoryConvention, false, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("CV09", "blocked-words", "Blocked words", "Flags configured blocked keywords, identifiers, or regex patterns.", CategoryConvention, false, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("CV12", "where-join-condition", "WHERE join condition", "Flags equijoin predicates placed in WHERE over comma or CROSS joins.", CategoryConvention, true, warn, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("CV13", "final-cte-select-star", "Final CTE wildcard selection", "Enforces final-CTE wildcard selection from the final CTE.", CategoryConvention, false, warn, ResolutionNone, ApplicabilityNone, nil),

		metaEntry("JJ01", "jinja-tag-padding", "Jinja tag padding", "Enforces single-space padding inside Jinja tags, expressions, and comments.", CategoryJinja, true, warn, ResolutionNone, ApplicabilitySafe, nil),

		metaEntry("RF01", "undefined-table-qualifier", "Undefined table qualifier", "Flags column qualifiers that do not match an in-scope table or alias.", CategoryReferences, true, errSev, ResolutionRequired, ApplicabilityNone, nil),
		metaEntry("RF02", "unqualified-column-multi-table", "Unqualified column in multi-table query", "Requires table qualifiers on columns in multi-table queries.", CategoryReferences, true, warn, ResolutionUpgradable, ApplicabilitySafe, nil),
		metaEntry("RF03", "inconsistent-single-table-qual", "Inconsistent single-table qualifier", "Enforces consistent column qualification in single-table queries.", CategoryReferences, false, warn, ResolutionUpgradable, ApplicabilitySafe, nil),
		metaEntry("RF04", "keyword-as-identifier", "Keyword as identifier", "Flags unquoted non-reserved SQL keywords used as identifiers.", CategoryReferences, false, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("RF05", "special-chars-in-identifier", "Special characters in identifier", "Flags special characters in backticked identifiers outside allowed contexts.", CategoryReferences, true, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("RF06", "unnecessary-backticks", "Unnecessary backticks", "Flags redundant backtick quoting on simple identifiers.", CategoryReferences, false, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("RF07", "window-references-own-alias", "Window references own alias", "Flags window clauses referencing an alias defined in the same SELECT list.", CategoryReferences, true, errSev, ResolutionUpgradable, ApplicabilityNone, nil),

		metaEntry("ST01", "redundant-else-null", "Redundant ELSE NULL", "Removes redundant ELSE NULL branches in CASE expressions.", CategoryStructure, true, warn, ResolutionNone, ApplicabilitySafe, nil, TagUnnecessary),
		metaEntry("ST02", "unnecessary-case", "Unnecessary CASE", "Simplifies trivial boolean or null-check CASE expressions.", CategoryStructure, true, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("ST03", "unused-cte", "Unused CTE", "Flags CTEs declared in WITH clauses that are never referenced.", CategoryStructure, true, warn, ResolutionNone, ApplicabilityUnsafe, nil, TagUnnecessary),
		metaEntry("ST04", "nested-case-in-else", "Nested CASE in ELSE", "Flattens nested ELSE CASE ... END into the parent CASE expression.", CategoryStructure, true, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("ST05", "derived-table-subquery", "Derived table subquery", "Suggests extracting FROM/JOIN subqueries into named CTEs.", CategoryStructure, false, warn, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("ST06", "select-column-order", "SELECT column order", "Orders SELECT expressions: wildcards, simple columns, then calculations.", CategoryStructure, false, warn, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("ST07", "forbid-using-join", "Forbid USING join", "Rewrites JOIN ... USING (...) to explicit ON predicates.", CategoryStructure, false, warn, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("ST08", "distinct-parentheses", "DISTINCT parentheses", "Flags redundant parentheses immediately after SELECT DISTINCT.", CategoryStructure, true, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("ST09", "join-condition-table-order", "JOIN condition table order", "Orders JOIN ON predicates to match table appearance order.", CategoryStructure, false, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("ST10", "constant-predicate", "Constant predicate", "Flags tautological predicates such as 1 = 1 or col = col.", CategoryStructure, true, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("ST11", "unused-join", "Unused JOIN", "Flags outer joins whose columns are never referenced.", CategoryStructure, true, warn, ResolutionRequired, ApplicabilityNone, nil, TagUnnecessary),
		metaEntry("ST12", "consecutive-semicolons", "Consecutive semicolons", "Flags redundant consecutive semicolons creating empty statements.", CategoryStructure, true, warn, ResolutionNone, ApplicabilitySafe, nil, TagUnnecessary),

		// 63 BigQuery-native and meta rules
		metaEntry("BQP001", bqconfig.SlugRequirePartitionFilter, "Require partition filter", "Scanned table requires a sargable filter on its partition column.", CategoryBQPerformance, true, warn, ResolutionRequired, ApplicabilityNone, []string{bqconfig.LegacySlugRequirePartitionFilter}),
		metaEntry("BQP002", bqconfig.SlugMissingPartitionFilter, "Missing partition filter", "Partitioned table scanned without a sargable partition filter.", CategoryBQPerformance, true, warn, ResolutionRequired, ApplicabilityNone, []string{bqconfig.LegacySlugMissingPartitionFilter}),
		metaEntry("BQP003", bqconfig.SlugClusteringFilter, "Clustering filter", "Clustered table scanned without a sargable filter on its leading cluster key.", CategoryBQPerformance, true, warn, ResolutionRequired, ApplicabilityNone, []string{bqconfig.LegacySlugClusteringFilter}),
		metaEntry("BQP004", "select-star-persistent", "SELECT * on persistent table", "Flags SELECT * against persistent base tables when columns are discarded downstream or written to a persistent output.", CategoryBQPerformance, true, warn, ResolutionUpgradable, ApplicabilityDisplayOnly, nil),
		metaEntry("BQP005", "select-star-external", "SELECT * on external table", "Flags SELECT * against external, BigLake, or Sheets tables.", CategoryBQPerformance, true, errSev, ResolutionRequired, ApplicabilityDisplayOnly, nil),
		metaEntry("BQP006", "non-sargable-partition-predicate", "Non-sargable partition predicate", "Flags non-prunable expressions wrapping partition pseudo-columns or time columns.", CategoryBQPerformance, true, warn, ResolutionUpgradable, ApplicabilityNone, nil),
		metaEntry("BQP007", "unbounded-information-schema", "Unbounded INFORMATION_SCHEMA scan", "Flags INFORMATION_SCHEMA.JOBS* scans missing creation_time or period_start filters.", CategoryBQPerformance, true, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQP008", "multi-consumer-heavy-cte", "Multi-consumer heavy CTE", "Flags heavy CTEs referenced multiple times outside view definitions.", CategoryBQPerformance, true, bqconfig.SeverityInfo, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQP009", "self-join-dedup", "Self-join deduplication", "Flags self-joins against MAX/MIN subqueries replaceable with QUALIFY ROW_NUMBER().", CategoryBQPerformance, true, warn, ResolutionNone, ApplicabilityDisplayOnly, nil),
		metaEntry("BQP010", "unfiltered-cross-join", "Unfiltered CROSS JOIN", "Flags CROSS JOIN between persistent tables.", CategoryBQPerformance, true, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQP011", "numeric-before-shuffle", "NUMERIC cast after shuffle", "Flags narrowing CAST(SUM/AVG(numeric_col) AS FLOAT64) after aggregation shuffle.", CategoryBQPerformance, false, warn, ResolutionUpgradable, ApplicabilityUnsafe, nil),
		metaEntry("BQP012", "bignumeric-overuse", "BIGNUMERIC overuse", "Flags 32-byte BIGNUMERIC usage where 16-byte NUMERIC suffices.", CategoryBQPerformance, false, bqconfig.SeverityInfo, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQP013", "count-distinct-approx", "Prefer APPROX_COUNT_DISTINCT", "Advisory suggesting APPROX_COUNT_DISTINCT for high-cardinality counts.", CategoryBQPerformance, false, bqconfig.SeverityHint, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("BQP014", "order-by-without-limit-in-write", "ORDER BY without LIMIT in nested query", "Flags ineffective ORDER BY without LIMIT inside CTEs, subqueries, views, or writes.", CategoryBQPerformance, true, warn, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("BQP015", "dml-in-procedural-loop", "DML inside procedural loop", "Flags DML statements executed inside FOR/WHILE/LOOP/REPEAT blocks.", CategoryBQPerformance, true, errSev, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQP016", "ddl-missing-require-partition-filter", "DDL missing require_partition_filter", "Flags partitioned CREATE TABLE DDL missing OPTIONS(require_partition_filter = TRUE).", CategoryBQPerformance, false, warn, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("BQP017", "cluster-low-cardinality-lead", "Low-cardinality leading cluster key", "Flags BOOL/indicator leading cluster keys or >4 cluster columns.", CategoryBQPerformance, false, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQP018", "unused-unnest", "Unused UNNEST alias", "Flags UNNEST aliases that are never referenced.", CategoryBQPerformance, true, warn, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("BQP019", "function-wrapped-join-key", "Function-wrapped join key", "Flags scalar functions or casts wrapping persistent-table join columns in ON predicates.", CategoryBQPerformance, true, bqconfig.SeverityInfo, ResolutionUpgradable, ApplicabilityNone, nil),
		metaEntry("BQP020", "delete-all-use-truncate", "Use TRUNCATE TABLE", "Suggests TRUNCATE TABLE instead of DELETE FROM tbl WHERE TRUE.", CategoryBQPerformance, true, bqconfig.SeverityInfo, ResolutionNone, ApplicabilityDisplayOnly, nil),
		metaEntry("BQP021", "wildcard-table-unbounded", "Unbounded wildcard table", "Flags wildcard table scans missing a _TABLE_SUFFIX filter.", CategoryBQPerformance, true, warn, ResolutionNone, ApplicabilityNone, nil),

		metaEntry("BQC001", "not-in-nullable-subquery", "NOT IN with nullable subquery", "Flags x NOT IN (SELECT ...) 3-valued logic null trap.", CategoryBQCorrectness, true, warn, ResolutionUpgradable, ApplicabilityUnsafe, nil),
		metaEntry("BQC002", "comma-unnest-drops-rows", "Comma UNNEST drops rows", "Flags implicit CROSS JOIN UNNEST which silently drops empty/NULL array parents.", CategoryBQCorrectness, true, warn, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("BQC003", "merge-partition-purge-trap", "MERGE partition purge trap", "Flags MERGE target partition filter in ON paired with unguarded DELETE.", CategoryBQCorrectness, true, errSev, ResolutionUpgradable, ApplicabilityDisplayOnly, nil),
		metaEntry("BQC004", "unshielded-rollback-in-exception", "Unshielded ROLLBACK in EXCEPTION", "Flags ROLLBACK TRANSACTION in an exception handler that can run with no active transaction.", CategoryBQCorrectness, true, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQC005", "prohibited-stmt-in-transaction", "Prohibited statement in transaction", "Flags DDL or EXPORT DATA statements inside multi-statement transactions.", CategoryBQCorrectness, true, errSev, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQC006", "division-without-safe-divide", "Division without SAFE_DIVIDE", "Flags non-constant division without NULLIF or SAFE_DIVIDE.", CategoryBQCorrectness, false, warn, ResolutionUpgradable, ApplicabilityUnsafe, nil),
		metaEntry("BQC007", "window-default-range-frame", "Implicit window frame with ORDER BY", "Flags aggregate/LAST_VALUE windows with ORDER BY lacking explicit ROWS/RANGE.", CategoryBQCorrectness, true, bqconfig.SeverityInfo, ResolutionNone, ApplicabilityDisplayOnly, nil),
		metaEntry("BQC008", "float64-equality", "FLOAT64 equality comparison", "Flags exact equality or GROUP BY on approximate FLOAT64 values.", CategoryBQCorrectness, true, warn, ResolutionUpgradable, ApplicabilityNone, nil),
		metaEntry("BQC009", "recursive-cte-union-distinct", "WITH RECURSIVE with UNION DISTINCT", "Flags WITH RECURSIVE CTEs using UNION DISTINCT instead of UNION ALL.", CategoryBQCorrectness, true, errSev, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("BQC010", "not-in-list-with-null", "NOT IN list containing NULL", "Flags NOT IN lists containing a literal NULL.", CategoryBQCorrectness, true, errSev, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQC011", "implicit-timezone-temporal", "Implicit timezone in temporal call", "Flags CURRENT_DATE(), DATE(ts), or EXTRACT(... FROM ts) without explicit timezone.", CategoryBQCorrectness, false, bqconfig.SeverityInfo, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("BQC012", "concat-nullable-arg", "CONCAT with nullable argument", "Flags CONCAT or || over nullable columns without IFNULL.", CategoryBQCorrectness, false, warn, ResolutionRequired, ApplicabilityUnsafe, nil),
		metaEntry("BQC013", "insert-without-column-list", "INSERT without column list", "Flags INSERT INTO tbl SELECT ... lacking an explicit target column list.", CategoryBQCorrectness, true, warn, ResolutionUpgradable, ApplicabilitySafe, nil),
		metaEntry("BQC014", "unrounded-float64-output", "Unrounded FLOAT64 output", "Flags transformed FLOAT64 outputs in CTAS/CREATE VIEW lacking ROUND.", CategoryBQCorrectness, false, warn, ResolutionUpgradable, ApplicabilityDisplayOnly, nil),
		metaEntry("BQC015", "float64-column-equality", "FLOAT64 column equality", "Flags exact equality between FLOAT64 values whose type only the catalog reveals.", CategoryBQCorrectness, false, warn, ResolutionRequired, ApplicabilityNone, nil),

		metaEntry("BQM001", "ml-scaler-missing-over", "BQML scaler missing OVER ()", "Flags BQML TRANSFORM scalers or encoders missing mandatory OVER ().", CategoryBQML, true, errSev, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("BQM002", "unbounded-ai-inference", "Unbounded AI/ML inference", "Flags AI.GENERATE*/AI.EMBED/ML.GENERATE_* over unbounded tables.", CategoryBQML, true, errSev, ResolutionUpgradable, ApplicabilityNone, nil),
		metaEntry("BQM003", "cte-inlined-ai-inference", "Multi-consumer AI/ML CTE", "Flags CTEs invoking AI.* or ML.* inference referenced multiple times.", CategoryBQML, true, errSev, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQM004", "ml-external-feature-transform", "External ML feature transform", "Flags manual feature scaling in CREATE MODEL AS query without TRANSFORM.", CategoryBQML, false, bqconfig.SeverityInfo, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQM005", "materialized-view-unsupported", "Unsupported materialized view construct", "Flags constructs unsupported in BigQuery materialized views.", CategoryBQML, true, errSev, ResolutionNone, ApplicabilityNone, nil),

		metaEntry("BQG001", "gql-unbounded-path-quantifier", "Unbounded GQL path quantifier", "Flags unbounded or excessive GQL path quantifiers inside GRAPH_TABLE.", CategoryBQGraph, true, errSev, ResolutionNone, ApplicabilityDisplayOnly, nil),
		metaEntry("BQG002", "gql-missing-acyclic-guard", "GQL missing acyclic guard", "Flags multi-hop GQL quantified paths missing ACYCLIC/TRAIL or IS_ACYCLIC.", CategoryBQGraph, true, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQG003", "gql-raw-element-return", "GQL raw element return", "Flags returning raw node or edge variables inside GRAPH_TABLE.", CategoryBQGraph, true, errSev, ResolutionNone, ApplicabilityDisplayOnly, nil),
		metaEntry("BQG004", "gql-unused-declare-or-let", "Unused DECLARE or LET variable", "Flags unreferenced script DECLARE or GQL LET variables.", CategoryBQGraph, true, warn, ResolutionNone, ApplicabilityUnsafe, nil, TagUnnecessary),

		metaEntry("BQI001", "prefer-qualify", "Prefer QUALIFY", "Suggests QUALIFY instead of filtering window functions in an outer WHERE.", CategoryBQIdioms, true, bqconfig.SeverityInfo, ResolutionNone, ApplicabilityDisplayOnly, nil),
		metaEntry("BQI002", "prefer-countif", "Prefer COUNTIF", "Suggests COUNTIF(cond) over COUNT(CASE WHEN cond ...) or SUM(CASE ...).", CategoryBQIdioms, true, bqconfig.SeverityInfo, ResolutionUpgradable, ApplicabilitySafe, nil),
		metaEntry("BQI003", "prefer-logical-agg", "Prefer LOGICAL_OR/LOGICAL_AND", "Suggests LOGICAL_OR/LOGICAL_AND over MAX/MIN(CASE WHEN p THEN 1 ELSE 0 END).", CategoryBQIdioms, true, bqconfig.SeverityInfo, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("BQI004", "prefer-group-by-all", "Prefer GROUP BY ALL", "Suggests GROUP BY ALL when grouping by all non-aggregated select items.", CategoryBQIdioms, false, warn, ResolutionUpgradable, ApplicabilitySafe, nil),
		metaEntry("BQI005", "prefer-chained-calls", "Prefer chained function calls", "Suggests .FN() method chaining for deeply nested function calls.", CategoryBQIdioms, false, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("BQI006", "prefer-with-expression", "Prefer WITH() expression", "Suggests inline WITH() factoring for duplicated composite subexpressions.", CategoryBQIdioms, false, warn, ResolutionNone, ApplicabilityDisplayOnly, nil),
		metaEntry("BQI007", "prefer-named-window", "Prefer named WINDOW clause", "Suggests named WINDOW w AS (...) for repeated identical OVER specs.", CategoryBQIdioms, false, warn, ResolutionNone, ApplicabilityUnsafe, nil),
		metaEntry("BQI008", "prefer-if-over-case", "Prefer IF over single-branch CASE", "Suggests IF(cond, a, b) over single-branch CASE WHEN cond THEN a ELSE b END.", CategoryBQIdioms, false, bqconfig.SeverityHint, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("BQI009", "pipe-prefer-extend", "Prefer pipe |> EXTEND", "Suggests |> EXTEND expr AS alias over |> SELECT *, expr AS alias.", CategoryBQIdioms, true, bqconfig.SeverityInfo, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("BQI010", "prefer-typed-literal", "Prefer typed literal", "Suggests typed literals such as DATE '2026-01-01' over CAST(...).", CategoryBQIdioms, false, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("BQI011", "legacy-sql-syntax", "Legacy SQL syntax", "Flags #legacySQL pragmas, [proj:ds.tbl] references, and TABLE_DATE_RANGE.", CategoryBQIdioms, true, errSev, ResolutionNone, ApplicabilityNone, nil),

		metaEntry("BQN001", "dataset-naming-layer", "Dataset naming convention", "Enforces dataset naming layer conventions.", CategoryBQNaming, false, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQN002", "table-naming-suffix", "Table naming suffix", "Enforces approved table/view naming suffixes.", CategoryBQNaming, false, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQN003", "column-iso11179-class-word", "Column ISO 11179 class word", "Enforces ISO 11179 class word suffixes on persistent DDL columns.", CategoryBQNaming, false, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQN004", "class-word-type-mismatch", "Column class word type mismatch", "Flags column class word suffixes contradicting BigQuery data types.", CategoryBQNaming, false, warn, ResolutionUpgradable, ApplicabilityNone, nil),

		metaEntry("BQL001", "unused-noqa", "Unused noqa suppression", "Flags stale noqa or bqlint suppression directives matching zero diagnostics.", CategoryBQMeta, true, warn, ResolutionNone, ApplicabilitySafe, nil, TagUnnecessary),
		metaEntry("BQL002", "unknown-noqa-code", "Unknown noqa rule code", "Flags unrecognized rule codes or slugs in suppression comments.", CategoryBQMeta, true, warn, ResolutionNone, ApplicabilityNone, nil),
		metaEntry("BQL003", "format-drift", "Formatting drift", "Optional bridge flagging bqfmt formatting differences.", CategoryBQMeta, false, warn, ResolutionNone, ApplicabilitySafe, nil),
		metaEntry("BQL004", "invalid-directive", "Invalid bqlang directive", "Flags malformed, misplaced, unknown, or disallowed bqlang directives.", CategoryBQMeta, true, warn, ResolutionNone, ApplicabilityNone, nil),
	}
}
