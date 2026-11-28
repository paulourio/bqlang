package linter

import (
	"os"
	"path/filepath"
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
func TestRuleTableCacheMatchesUncachedResolution(t *testing.T) {
	t.Parallel()

	root := writeRuleTableRepo(t, ruleTableTestConfig)
	loader, err := bqconfig.NewLoader("")
	require.NoError(t, err)

	ignoreAL06 := &bqconfig.LintOverrides{Ignore: []string{"AL06"}}
	l, err := New(WithConfigLoader(loader), WithOverrides(ignoreAL06))
	require.NoError(t, err)

	files := []string{
		"models/a.sql", "models/b.sql", "legacy/old/c.sql", "legacy/old/d.sql",
		"pkg/tests/e.sql", "pkg/sub/f.sql", "top.sql",
	}
	for _, f := range files {
		assertTableMatches(t, l, CheckOptions{Filename: filepath.Join(root, f)})
	}

	// Per-call overrides take precedence over the linter's own.
	selectAll := &bqconfig.LintOverrides{Select: []string{"ALL"}, SelectDefined: true}
	assertTableMatches(t, l, CheckOptions{Filename: filepath.Join(root, "models/a.sql"), Overrides: selectAll})

	// Files sharing a configuration and per_file_ignores matches share one
	// entry; the three match sets plus the override give four.
	l.ruleTables.mu.Lock()
	entries := len(l.ruleTables.m)
	l.ruleTables.mu.Unlock()
	assert.Equal(t, 4, entries)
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
