package bqconfig

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Specs shaped like registry rules; package linter sets Presets from the
// registry metadata, so these tests set it by hand.
var (
	presetASTFix = RuleSpec{ // AST tier, safe fix, on by default
		Code: "CV04", Slug: "count-rows-style", DefaultEnabled: true, DefaultSeverity: SeverityWarning,
		Presets: RulePresetSet(0).With(PresetASTOnly).With(PresetNoCatalog).With(PresetFixable).With(PresetSafeFix),
	}
	presetSemantic = RuleSpec{ // Semantic tier, no fix, on by default
		Code: "BQP001", Slug: SlugRequirePartitionFilter, DefaultEnabled: true, DefaultSeverity: SeverityWarning,
		Presets: RulePresetSet(0).With(PresetSemantic),
	}
	presetHybridOff = RuleSpec{ // Hybrid tier, unsafe fix, off by default
		Code: "BQC006", Slug: "division-without-safe-divide", DefaultSeverity: SeverityWarning,
		Presets: RulePresetSet(0).With(PresetNoCatalog).With(PresetFixable),
	}
)

func TestLookupRulePreset(t *testing.T) {
	t.Parallel()

	for _, p := range RulePresets() {
		got, ok := LookupRulePreset(p.Name())
		require.True(t, ok, p.Name())
		assert.Equal(t, p, got)
		assert.NotEmpty(t, p.Summary(), p.Name())
	}

	got, ok := LookupRulePreset("  @AST-Only ")
	assert.True(t, ok)
	assert.Equal(t, PresetASTOnly, got)

	for _, sel := range []string{"ast-only", "@ast_only", "@", "@recommended", "ALL", ""} {
		_, ok := LookupRulePreset(sel)
		assert.False(t, ok, sel)
	}
}

func TestRulePresetMembership(t *testing.T) {
	t.Parallel()

	cases := []struct {
		preset RulePreset
		want   [3]bool // presetASTFix, presetSemantic, presetHybridOff
	}{
		{PresetDefault, [3]bool{true, true, false}},
		{PresetAll, [3]bool{true, true, true}},
		{PresetASTOnly, [3]bool{true, false, false}},
		{PresetSemantic, [3]bool{false, true, false}},
		{PresetNoCatalog, [3]bool{true, false, true}},
		{PresetFixable, [3]bool{true, false, true}},
		{PresetSafeFix, [3]bool{true, false, false}},
	}

	for _, tc := range cases {
		for i, spec := range []RuleSpec{presetASTFix, presetSemantic, presetHybridOff} {
			assert.Equal(t, tc.want[i], spec.InPreset(tc.preset), "%s in %s", spec.Code, tc.preset.Name())
			assert.Equal(t, tc.want[i], selectorListMatchesRule(spec.Prepared(), []string{tc.preset.Name()}),
				"select %s matches %s", tc.preset.Name(), spec.Code)
		}
	}

	// @all and @default match like ALL and DEFAULT even without Presets bits.
	bare := RuleSpec{Code: "AL01", DefaultEnabled: true}
	assert.True(t, selectorListMatchesRule(bare, []string{"@all"}))
	assert.True(t, selectorListMatchesRule(bare, []string{"@Default"}))
	assert.False(t, selectorListMatchesRule(bare, []string{"@ast-only"}))
	assert.False(t, selectorListMatchesRule(presetASTFix, []string{"@unknown"}))
}

// TestRulePresetsComposeWithPrecedence runs rule sets through every layer
// that takes a selector list and checks they resolve as the listed codes do.
func TestRulePresetsComposeWithPrecedence(t *testing.T) {
	t.Parallel()

	specs := []RuleSpec{presetASTFix.Prepared(), presetSemantic.Prepared(), presetHybridOff.Prepared()}
	enabled := func(in PrecedenceInput) []string {
		var out []string
		for _, s := range specs {
			if ResolveRule(s, in).Enabled {
				out = append(out, s.Code)
			}
		}

		return out
	}
	fixable := func(in PrecedenceInput) []string {
		var out []string
		for _, s := range specs {
			if ResolveRule(s, in).Fixable {
				out = append(out, s.Code)
			}
		}

		return out
	}

	fileLint := func(o *LintOptions, def LintDefinedFields) PrecedenceInput {
		return PrecedenceInput{FileLint: o, FileLintDefined: def}
	}

	t.Run("select", func(t *testing.T) {
		t.Parallel()

		o := DefaultLintOptions()
		o.Select = []string{"@fixable"}
		assert.Equal(t, []string{"CV04", "BQC006"}, enabled(fileLint(o, LintDefinedFields{Select: true})))
	})

	t.Run("extend_select and ignore", func(t *testing.T) {
		t.Parallel()

		o := DefaultLintOptions()
		o.ExtendSelect = []string{"@all"}
		o.Ignore = []string{"@semantic"}
		in := fileLint(o, LintDefinedFields{ExtendSelect: true, Ignore: true})
		assert.Equal(t, []string{"CV04", "BQC006"}, enabled(in))
	})

	t.Run("extend_ignore", func(t *testing.T) {
		t.Parallel()

		o := DefaultLintOptions()
		o.ExtendIgnore = []string{"@ast-only"}
		assert.Equal(t, []string{"BQP001"}, enabled(fileLint(o, LintDefinedFields{ExtendIgnore: true})))
	})

	t.Run("fixable and unfixable", func(t *testing.T) {
		t.Parallel()

		o := DefaultLintOptions()
		o.Fixable = []string{"@fixable"}
		o.Unfixable = []string{"@safe-fix"}
		assert.Equal(t, []string{"BQC006"}, fixable(fileLint(o, LintDefinedFields{Fixable: true, Unfixable: true})))
	})

	t.Run("per_file_ignores", func(t *testing.T) {
		t.Parallel()

		o := DefaultLintOptions()
		o.PerFileIgnores = map[string][]string{"legacy/*.sql": {"@semantic"}}
		in := PrecedenceInput{FileLint: o, FileLintDefined: LintDefinedFields{PerFileIgnores: true}, FilePath: "legacy/q.sql"}
		assert.Equal(t, []string{"CV04"}, enabled(in))
		assert.Equal(t, "per_file_ignores", ResolveRule(specs[1], in).Source)

		in.FilePath = "models/q.sql"
		assert.Equal(t, []string{"CV04", "BQP001"}, enabled(in))
	})

	t.Run("cli overrides file", func(t *testing.T) {
		t.Parallel()

		o := DefaultLintOptions()
		o.Select = []string{"@semantic"}
		in := fileLint(o, LintDefinedFields{Select: true})
		in.CLI = &LintOverrides{Select: []string{"@ast-only"}, SelectDefined: true, ExtendSelect: []string{"BQC006"}}
		assert.Equal(t, []string{"CV04", "BQC006"}, enabled(in))
		assert.Equal(t, "cli", ResolveRule(specs[0], in).Source)
	})

	t.Run("client layer", func(t *testing.T) {
		t.Parallel()

		client := DefaultLintOptions()
		client.Ignore = []string{"@default"}
		in := PrecedenceInput{ClientLint: client, ClientLintDefined: LintDefinedFields{Ignore: true}}
		assert.Empty(t, enabled(in))
	})
}

func TestValidateRuleSelectors(t *testing.T) {
	t.Parallel()

	require.NoError(t, ValidateRuleSelectors("select", []string{"AL01", "@AST-ONLY", "@safe-fix", "BOGUS999"}))

	err := ValidateRuleSelectors("select", []string{"AL01", "@recommended"})
	require.ErrorIs(t, err, ErrInvalidLintOption)
	require.ErrorContains(t, err, `select[1]="@recommended": unknown rule set`)
	require.ErrorContains(t, err, "@ast-only")

	cases := map[string]func(*LintOptions){
		"select":           func(o *LintOptions) { o.Select = []string{"@nope"} },
		"extend_select":    func(o *LintOptions) { o.ExtendSelect = []string{"@nope"} },
		"ignore":           func(o *LintOptions) { o.Ignore = []string{"@nope"} },
		"extend_ignore":    func(o *LintOptions) { o.ExtendIgnore = []string{"@nope"} },
		"fixable":          func(o *LintOptions) { o.Fixable = []string{"@nope"} },
		"unfixable":        func(o *LintOptions) { o.Unfixable = []string{"@nope"} },
		"per_file_ignores": func(o *LintOptions) { o.PerFileIgnores = map[string][]string{"*.sql": {"AL01", "@nope"}} },
		"severity":         func(o *LintOptions) { o.Severity = map[string]Severity{"@semantic": SeverityError} },
	}
	for field, mutate := range cases {
		opts := DefaultLintOptions()
		mutate(opts)
		err := opts.Validate()
		require.ErrorIs(t, err, ErrInvalidLintOption, field)
		require.ErrorContains(t, err, field, field)
	}

	known := DefaultLintOptions()
	known.Select = []string{"@default"}
	known.PerFileIgnores = map[string][]string{"*.sql": {"@fixable"}}
	require.NoError(t, known.Validate())
}

// TestRulePresetsInConfigFile loads rule sets from bqlang.toml, so the TOML
// decoding path keeps the "@" names intact and rejects unknown ones.
func TestRulePresetsInConfigFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, FileName)
	require.NoError(t, os.WriteFile(cfgPath, []byte(`[lint]
select = ["@ast-only"]
[lint.per_file_ignores]
"legacy/*.sql" = ["@safe-fix"]
`), 0o600))

	loader, err := NewLoader(cfgPath)
	require.NoError(t, err)

	loaded, err := loader.ConfigFor(filepath.Join(dir, "legacy", "q.sql"), false)
	require.NoError(t, err)

	in := loaded.PrecedenceInput(filepath.Join(dir, "legacy", "q.sql"))
	assert.False(t, ResolveRule(presetASTFix.Prepared(), in).Enabled, "ignored in legacy/ by @safe-fix")
	assert.False(t, ResolveRule(presetSemantic.Prepared(), in).Enabled, "not selected by @ast-only")

	in = loaded.PrecedenceInput(filepath.Join(dir, "q.sql"))
	assert.True(t, ResolveRule(presetASTFix.Prepared(), in).Enabled)

	bad := filepath.Join(t.TempDir(), FileName)
	require.NoError(t, os.WriteFile(bad, []byte("[lint]\nextend_ignore = [\"@recomended\"]\n"), 0o600))

	_, err = NewLoader(bad) // an explicit path is parsed at once
	require.ErrorIs(t, err, ErrInvalidLintOption)
	assert.ErrorContains(t, err, "@recomended")
}
