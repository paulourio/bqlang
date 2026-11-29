package bqconfig

import (
	"fmt"
	"strings"
)

// RulePreset names a rule set: a selector written with an "@" prefix, such
// as "@ast-only", that matches every rule whose registry metadata places it
// in the set. Rule sets are selectors, so they work wherever a rule code
// does in a rule list, and they expand while each rule is matched, so they
// follow the existing precedence order.
type RulePreset uint8

// The rule sets. Package linter decides membership of the sets that depend
// on registry metadata (see RuleSpec.Presets); @default and @all are decided
// here, from RuleSpec.DefaultEnabled.
const (
	// PresetDefault matches the rules enabled by default, like DEFAULT.
	PresetDefault RulePreset = iota
	// PresetAll matches every rule, like ALL.
	PresetAll
	// PresetASTOnly matches the rules that read only the parsed SQL and need
	// no table schemas (resolution tier AST).
	PresetASTOnly
	// PresetSemantic matches the rules that run only with catalog resolution
	// (resolution tier Semantic).
	PresetSemantic
	// PresetNoCatalog matches the rules that run without catalog
	// resolution: the AST tier and the Hybrid tier.
	PresetNoCatalog
	// PresetFixable matches the rules that offer a fix of any applicability.
	PresetFixable
	// PresetSafeFix matches the rules whose fix is safe to apply in batch.
	PresetSafeFix

	rulePresetCount
)

// RulePresetPrefix starts every rule set selector.
const RulePresetPrefix = "@"

var rulePresetInfo = [rulePresetCount]struct {
	name    string
	summary string
}{
	PresetDefault:   {"@default", "Rules enabled by default. Same as `DEFAULT`."},
	PresetAll:       {"@all", "Every rule. Same as `ALL`."},
	PresetASTOnly:   {"@ast-only", "Rules in the AST tier: they read only the parsed SQL and need no table schemas."},
	PresetSemantic:  {"@semantic", "Rules in the Semantic tier: they run only when catalog resolution is active."},
	PresetNoCatalog: {"@no-catalog", "Rules that run without table schemas: the AST and Hybrid tiers. Hybrid rules drop some findings when catalog resolution is active."},
	PresetFixable:   {"@fixable", "Rules that offer a fix: `safe`, `unsafe`, or `display_only`."},
	PresetSafeFix:   {"@safe-fix", "Rules whose fix is `safe`, which `--fix` and `source.fixAll` apply."},
}

// RulePresets lists every rule set in documentation order.
func RulePresets() []RulePreset {
	out := make([]RulePreset, rulePresetCount)
	for i := range out {
		out[i] = RulePreset(i)
	}

	return out
}

// Name returns the selector spelling of p, such as "@ast-only".
func (p RulePreset) Name() string {
	if p >= rulePresetCount {
		return ""
	}

	return rulePresetInfo[p].name
}

// Summary returns a one-sentence description of p's members in Markdown.
func (p RulePreset) Summary() string {
	if p >= rulePresetCount {
		return ""
	}

	return rulePresetInfo[p].summary
}

// LookupRulePreset returns the rule set that selector names, ignoring
// surrounding space and letter case. It reports false for selectors without
// the "@" prefix and for unknown names.
func LookupRulePreset(selector string) (RulePreset, bool) {
	norm := strings.TrimSpace(selector)
	if !strings.HasPrefix(norm, RulePresetPrefix) {
		return 0, false
	}

	for i := range rulePresetCount {
		if strings.EqualFold(norm, rulePresetInfo[i].name) {
			return i, true
		}
	}

	return 0, false
}

// isRulePresetSelector reports whether selector uses the rule set syntax,
// known name or not.
func isRulePresetSelector(selector string) bool {
	return strings.HasPrefix(strings.TrimSpace(selector), RulePresetPrefix)
}

// RulePresetSet is a set of rule sets, one bit per RulePreset.
type RulePresetSet uint16

// With returns s with p added.
func (s RulePresetSet) With(p RulePreset) RulePresetSet {
	return s | 1<<p
}

// Has reports whether p is in s.
func (s RulePresetSet) Has(p RulePreset) bool {
	return s&(1<<p) != 0
}

// InPreset reports whether the rule s describes belongs to rule set p.
func (s RuleSpec) InPreset(p RulePreset) bool {
	switch p {
	case PresetAll:
		return true
	case PresetDefault:
		return s.DefaultEnabled
	case PresetASTOnly, PresetSemantic, PresetNoCatalog, PresetFixable, PresetSafeFix:
		return s.Presets.Has(p)
	case rulePresetCount:
	}

	return false
}

// ValidateRuleSelectors checks the rule set selectors in sels: each selector
// that starts with "@" must name a known rule set. field names the list in
// the error. Other selectors are not checked; an unknown rule code matches
// no rule.
func ValidateRuleSelectors(field string, sels []string) error {
	for i, sel := range sels {
		if !isRulePresetSelector(sel) {
			continue
		}

		if _, ok := LookupRulePreset(sel); !ok {
			return fmt.Errorf("%s[%d]=%q: unknown rule set (known: %s): %w",
				field, i, sel, knownRulePresetNames(), ErrInvalidLintOption)
		}
	}

	return nil
}

func knownRulePresetNames() string {
	names := make([]string, 0, rulePresetCount)
	for _, p := range RulePresets() {
		names = append(names, p.Name())
	}

	return strings.Join(names, ", ")
}
