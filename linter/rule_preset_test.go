package linter_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/linter"
)

// TestRulePresetMembershipFollowsRegistry restates each rule set's meaning
// against the registry metadata, independently of RuleMeta.presets.
func TestRulePresetMembershipFollowsRegistry(t *testing.T) {
	t.Parallel()

	want := map[bqconfig.RulePreset]func(linter.RuleMeta) bool{
		bqconfig.PresetDefault:   func(m linter.RuleMeta) bool { return m.DefaultEnabled },
		bqconfig.PresetAll:       func(linter.RuleMeta) bool { return true },
		bqconfig.PresetASTOnly:   func(m linter.RuleMeta) bool { return m.ResolutionMode == linter.ResolutionNone },
		bqconfig.PresetSemantic:  func(m linter.RuleMeta) bool { return m.ResolutionMode == linter.ResolutionRequired },
		bqconfig.PresetNoCatalog: func(m linter.RuleMeta) bool { return m.ResolutionMode != linter.ResolutionRequired },
		bqconfig.PresetFixable:   func(m linter.RuleMeta) bool { return m.Fixability != linter.ApplicabilityNone },
		bqconfig.PresetSafeFix:   func(m linter.RuleMeta) bool { return m.Fixability == linter.ApplicabilitySafe },
	}
	require.Len(t, want, len(bqconfig.RulePresets()), "every rule set needs a stated meaning here")

	for _, p := range bqconfig.RulePresets() {
		set, ok := linter.ResolveSelector(p.Name())
		require.True(t, ok, p.Name())
		assert.False(t, set.IsEmpty(), p.Name())

		for _, m := range linter.Rules() {
			assert.Equal(t, want[p](m), set.Has(m.ID), "%s in %s", m.Code, p.Name())
			assert.Equal(t, want[p](m), m.RuleSpec().InPreset(p), "%s in %s via RuleSpec", m.Code, p.Name())
		}
	}

	def, _ := linter.ResolveSelector("DEFAULT")
	atDef, _ := linter.ResolveSelector("@default")
	assert.Equal(t, def, atDef)

	all, _ := linter.ResolveSelector("ALL")
	atAll, _ := linter.ResolveSelector(" @ALL ")
	assert.Equal(t, all, atAll)

	_, ok := linter.ResolveSelector("@recommended")
	assert.False(t, ok)

	semantic, ok := linter.LookupRules("@semantic")
	require.True(t, ok)
	for _, m := range semantic {
		assert.Equal(t, linter.ResolutionRequired, m.ResolutionMode, m.Code)
	}
}

// TestRulePresetsInNoqa covers rule sets in suppression comments: a known
// set suppresses its members, and an unknown one is BQL002's to report.
func TestRulePresetsInNoqa(t *testing.T) {
	t.Parallel()

	l, err := linter.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	check := func(t *testing.T, sql string) []linter.Diagnostic {
		t.Helper()

		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "noqa_preset.sql"})
		require.NoError(t, checkErr)

		return diags
	}

	// CV04 is an AST-tier rule with a safe fix.
	const query = "SELECT COUNT(1) AS cnt FROM users"
	require.Equal(t, 1, countDiagCode(check(t, query+"\n"), "CV04"))

	for _, set := range []string{"@safe-fix", "@AST-ONLY", "@all"} {
		diags := check(t, query+" -- noqa: "+set+"\n")
		assert.Zero(t, countDiagCode(diags, "CV04"), set)
		assert.Zero(t, countDiagCode(diags, "BQL001"), set)
		assert.Zero(t, countDiagCode(diags, "BQL002"), set)
	}

	diags := check(t, query+" -- noqa: @semantic\n")
	assert.Equal(t, 1, countDiagCode(diags, "CV04"), "CV04 is not in @semantic")

	// With resolution active every enabled rule could run, so an unused @all
	// entry is reported like an unused ALL entry, although rules that the
	// default selection leaves off could not have reported.
	resolving, err := linter.New(linter.WithStore(setupLinterTestStore(t)), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = resolving.Close() })

	for _, set := range []string{"ALL", "@all"} {
		sql := "SELECT order_id FROM req_orders WHERE order_ts > '2020-01-01' -- noqa: " + set + "\n"
		got, checkErr := resolving.Check(t.Context(), sql, linter.CheckOptions{Filename: "noqa_preset.sql"})
		require.NoError(t, checkErr)
		assert.Equal(t, 1, countDiagCode(got, "BQL001"), set)
	}

	diags = check(t, query+" -- noqa: @recommended\n")
	assert.Equal(t, 1, countDiagCode(diags, "CV04"))
	assert.Equal(t, 1, countDiagCode(diags, "BQL002"))
}
