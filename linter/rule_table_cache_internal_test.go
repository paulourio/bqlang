package linter

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

const ruleTableTestConfig = `[lint]
select = ["AL", "BQP", "structure.distinct", "CV02"]
ignore = ["AL05"]

[lint.severity]
AL01 = "error"
BQP004 = "info"

[lint.per_file_ignores]
"legacy/**/*.sql" = ["AL01", "CV02"]
"*/tests/*.sql" = ["BQP"]
`

// ruleTablePresetConfig has ruleTableTestConfig's shape, with rule sets in
// every selector list.
const ruleTablePresetConfig = `[lint]
select = ["@ast-only", "BQP001"]
extend_select = ["@safe-fix"]
ignore = ["@semantic"]
extend_ignore = ["AL05"]
fixable = ["@fixable"]
unfixable = ["@safe-fix"]

[lint.severity]
AL01 = "error"

[lint.per_file_ignores]
"legacy/**/*.sql" = ["@fixable", "CV02"]
"*/tests/*.sql" = ["@default"]
`

// ruleTableFiles share one configuration and differ in which
// per_file_ignores patterns match them.
var ruleTableFiles = []string{
	"models/a.sql", "models/b.sql", "legacy/old/c.sql", "legacy/old/d.sql",
	"pkg/tests/e.sql", "pkg/sub/f.sql", "top.sql",
}

// uncachedTable resolves opts the way resolveEffectiveConfig did before the
// cache: a fresh resolution of every rule.
func uncachedTable(t *testing.T, l *Linter, opts CheckOptions) *ruleTable {
	t.Helper()

	cfg, err := l.pickLoadedConfig(opts)
	require.NoError(t, err)

	prec := cfg.PrecedenceInput(opts.Filename)
	l.applyOverridesAndClient(&prec, opts)

	store := opts.Store
	if store == nil {
		store = l.store
	}

	mode := l.effectiveResolveMode(opts, cfg, prec)

	return l.resolveRuleTable(prec, (mode == bqconfig.ResolveModeTrue || mode == bqconfig.ResolveModeAuto) && store != nil)
}

func assertTableMatches(t *testing.T, l *Linter, opts CheckOptions) {
	t.Helper()

	want := uncachedTable(t, l, opts)
	for range 2 { // miss, then hit
		got, err := l.resolveEffectiveConfig(opts)
		require.NoError(t, err)
		assert.Equal(t, want.enabled, got.enabledRules, opts.Filename)
		assert.Equal(t, want.modeGated, got.modeGated, opts.Filename)
		assert.Equal(t, want.fixable, got.fixableRules, opts.Filename)
		assert.Equal(t, want.sevs, got.severities, opts.Filename)
	}
}

func writeRuleTableRepo(t *testing.T, config string) string {
	t.Helper()

	root := t.TempDir()
	cfgPath := bqconfig.FolderConfigPath(root)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o750))
	require.NoError(t, os.WriteFile(cfgPath, []byte(config), 0o600))
	for _, dir := range []string{"models", "legacy/old", "pkg/tests", "pkg/sub"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o750))
	}

	return root
}

// TestRuleTableCacheMatchesUncachedResolution checks every cached table
// against a fresh resolution, across files that share one configuration but
// differ in which per_file_ignores patterns match them.
//
// The second case writes every selector list with rule sets. They expand
// while each rule is matched, so the cache keys must stay valid for them.
func TestRuleTableCacheMatchesUncachedResolution(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		config    string
		overrides *bqconfig.LintOverrides
		perCall   *bqconfig.LintOverrides
	}{
		{
			name:      "codes",
			config:    ruleTableTestConfig,
			overrides: &bqconfig.LintOverrides{Ignore: []string{"AL06"}},
			perCall:   &bqconfig.LintOverrides{Select: []string{"ALL"}, SelectDefined: true},
		},
		{
			name:      "rule sets",
			config:    ruleTablePresetConfig,
			overrides: &bqconfig.LintOverrides{Ignore: []string{"AL06"}, ExtendSelect: []string{"@semantic"}},
			perCall:   &bqconfig.LintOverrides{Select: []string{"@all"}, SelectDefined: true, Unfixable: []string{"@fixable"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := writeRuleTableRepo(t, tc.config)
			loader, err := bqconfig.NewLoader("")
			require.NoError(t, err)

			l, err := New(WithConfigLoader(loader), WithOverrides(tc.overrides))
			require.NoError(t, err)

			for _, f := range ruleTableFiles {
				assertTableMatches(t, l, CheckOptions{Filename: filepath.Join(root, f)})
			}

			// Per-call overrides take precedence over the linter's own.
			assertTableMatches(t, l, CheckOptions{Filename: filepath.Join(root, "models/a.sql"), Overrides: tc.perCall})

			// Files sharing a configuration and per_file_ignores matches share
			// one entry; the three match sets plus the override give four.
			l.ruleTables.mu.Lock()
			entries := len(l.ruleTables.m)
			l.ruleTables.mu.Unlock()
			assert.Equal(t, 4, entries)
		})
	}
}

// TestRulePresetTablesMatchExpandedCodes resolves ruleTablePresetConfig and
// the same configuration with each rule set replaced by its member codes.
// Every file must get the same table from both.
func TestRulePresetTablesMatchExpandedCodes(t *testing.T) {
	t.Parallel()

	expanded := ruleTablePresetConfig
	for _, p := range bqconfig.RulePresets() {
		set, ok := ResolveSelector(p.Name())
		require.True(t, ok)

		var codes []string
		set.ForEach(func(id RuleID) bool {
			codes = append(codes, strconv.Quote(globalRegistry.rules[id].Code))

			return true
		})
		expanded = strings.ReplaceAll(expanded, strconv.Quote(p.Name()), strings.Join(codes, ", "))
	}

	require.NotContains(t, expanded, "@")

	tables := func(config string) []*ruleTable {
		root := writeRuleTableRepo(t, config)
		loader, err := bqconfig.NewLoader("")
		require.NoError(t, err)

		l, err := New(WithConfigLoader(loader))
		require.NoError(t, err)

		out := make([]*ruleTable, 0, len(ruleTableFiles))
		for _, f := range ruleTableFiles {
			out = append(out, uncachedTable(t, l, CheckOptions{Filename: filepath.Join(root, f)}))
		}

		return out
	}

	got, want := tables(ruleTablePresetConfig), tables(expanded)
	for i, f := range ruleTableFiles {
		assert.Equal(t, want[i].enabled, got[i].enabled, f)
		assert.Equal(t, want[i].fixable, got[i].fixable, f)
		assert.Equal(t, want[i].sevs, got[i].sevs, f)
	}

	// The per_file_ignores sets must take effect, or the comparison above
	// could pass on tables that ignore them.
	assert.NotEqual(t, got[0].enabled, got[2].enabled, "legacy/ ignores @fixable")
	assert.NotEqual(t, got[0].enabled, got[4].enabled, "pkg/tests/ ignores @default")
}

// TestRuleTableCacheSeesReplacedOptions covers LSP-style callers that swap
// the Lint field of a loaded configuration: the swapped value must win.
func TestRuleTableCacheSeesReplacedOptions(t *testing.T) {
	t.Parallel()

	root := writeRuleTableRepo(t, ruleTableTestConfig)
	loader, err := bqconfig.NewLoader("")
	require.NoError(t, err)

	l, err := New(WithConfigLoader(loader))
	require.NoError(t, err)

	file := filepath.Join(root, "models/a.sql")
	cfg, err := loader.ConfigFor(file, false)
	require.NoError(t, err)
	assertTableMatches(t, l, CheckOptions{Filename: file, Config: cfg})

	swapped := *cfg
	swapped.Lint = bqconfig.DefaultLintOptions()
	swapped.LintDefined = bqconfig.LintDefinedFields{}
	assert.Nil(t, swapped.RuleSourceKey())
	assertTableMatches(t, l, CheckOptions{Filename: file, Config: &swapped})

	before, err := l.resolveEffectiveConfig(CheckOptions{Filename: file, Config: cfg})
	require.NoError(t, err)
	after, err := l.resolveEffectiveConfig(CheckOptions{Filename: file, Config: &swapped})
	require.NoError(t, err)
	assert.NotEqual(t, before.enabledRules, after.enabledRules)
}

// TestRuleTableCacheFollowsConfigEdits rewrites the folder config and checks that
// the loader's fresh parse produces a fresh table.
func TestRuleTableCacheFollowsConfigEdits(t *testing.T) {
	t.Parallel()

	root := writeRuleTableRepo(t, ruleTableTestConfig)
	loader, err := bqconfig.NewLoader("")
	require.NoError(t, err)

	l, err := New(WithConfigLoader(loader))
	require.NoError(t, err)

	opts := CheckOptions{Filename: filepath.Join(root, "models/a.sql")}
	before, err := l.resolveEffectiveConfig(opts)
	require.NoError(t, err)

	cfgPath := bqconfig.FolderConfigPath(root)
	require.NoError(t, os.WriteFile(cfgPath, []byte("[lint]\nselect = [\"ST\"]\n"), 0o600))
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(cfgPath, later, later))

	assertTableMatches(t, l, opts)
	after, err := l.resolveEffectiveConfig(opts)
	require.NoError(t, err)
	assert.NotEqual(t, before.enabledRules, after.enabledRules)
}
