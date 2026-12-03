package bqconfig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

func TestDefaultLintOptionsAndJSONRoundTrip(t *testing.T) {
	t.Parallel()

	opts := DefaultLintOptions()
	require.NotNil(t, opts)
	assert.True(t, opts.Enabled)
	assert.Equal(t, ResolveModeFalse, opts.Resolve)
	assert.Equal(t, []string{"DEFAULT"}, opts.Select)
	assert.Equal(t, []string{"ALL"}, opts.Fixable)
	assert.False(t, opts.UnsafeFixes)
	assert.Equal(t, FormatAfterFixAuto, opts.FormatAfterFix)
	assert.Equal(t, 32, opts.MaxFixIterations)
	assert.True(t, opts.RespectGitignore)
	assert.True(t, opts.Cache)
	assert.Equal(t, "bqpls", filepath.Base(opts.CacheDir))
	assert.True(t, filepath.IsAbs(opts.CacheDir))
	assert.Equal(t, 256, opts.CacheMaxMB)
	assert.Equal(t, SeverityWarning, opts.FailOn)
	assert.False(t, opts.Preview)
	require.NoError(t, opts.Validate())

	opts.Rules = map[string]RuleOptions{
		"al06": {"min_alias_length": 2, "max_alias_length": 20},
		"bqn":  {"exempt_columns": []string{"record_source"}},
	}

	raw, err := json.Marshal(opts)
	require.NoError(t, err)

	var decoded LintOptions
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, opts.Enabled, decoded.Enabled)
	assert.Equal(t, opts.Resolve, decoded.Resolve)
	assert.Equal(t, opts.FormatAfterFix, decoded.FormatAfterFix)
	assert.Equal(t, opts.Select, decoded.Select)
	assert.Equal(t, opts.FailOn, decoded.FailOn)

	al06, ok := decoded.RuleConfig("AL06")
	require.True(t, ok)
	minLen, ok := al06.Int("min_alias_length")
	require.True(t, ok)
	assert.Equal(t, 2, minLen)

	bqnCfg, ok := decoded.RuleConfig("BQN")
	require.True(t, ok)
	exemptCols, ok := bqnCfg.Strings("exempt_columns")
	require.True(t, ok)
	assert.Equal(t, []string{"record_source"}, exemptCols)

	unmerged := &LintOptions{
		Rules: map[string]RuleOptions{
			"AL06":                     {"min_alias_length": 3},
			"require_partition_filter": {"enabled": true},
		},
	}
	unmergedAL06, ok := unmerged.RuleConfig("table-alias-length")
	require.True(t, ok)
	minUnmerged, ok := unmergedAL06.Int("min_alias_length")
	require.True(t, ok)
	assert.Equal(t, 3, minUnmerged)

	unmergedBQP001, ok := unmerged.RuleConfig("BQP001")
	require.True(t, ok)
	assert.Equal(t, RuleOptions{"enabled": true}, unmergedBQP001)
}

func TestParseSeverityPreservesStrictIsValid(t *testing.T) {
	t.Parallel()

	cases := []struct {
		raw  string
		want Severity
	}{
		{raw: "error", want: SeverityError},
		{raw: "  ERROR ", want: SeverityError},
		{raw: "Warning", want: SeverityWarning},
		{raw: "INFO", want: SeverityInfo},
		{raw: "\thint\n", want: SeverityHint},
		{raw: "OfF", want: SeverityOff},
	}

	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			t.Parallel()

			got, err := ParseSeverity(tc.raw)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	for _, bad := range []string{"", "   ", "warn", "fatal", "critical"} {
		t.Run("invalid_"+bad, func(t *testing.T) {
			t.Parallel()

			_, err := ParseSeverity(bad)
			require.ErrorIs(t, err, ErrInvalidLintOption)
		})
	}

	assert.False(t, Severity("ERROR").IsValid())
	assert.False(t, Severity("").IsValid())
}

func TestResolveAndFormatAfterFixModesTOMLAndJSON(t *testing.T) {
	t.Parallel()

	t.Run("TOML bool and string forms", func(t *testing.T) {
		t.Parallel()

		type doc struct {
			Resolve        ResolveMode        `toml:"resolve"`
			FormatAfterFix FormatAfterFixMode `toml:"format_after_fix"`
		}

		valid := []struct {
			tomlStr    string
			wantRes    ResolveMode
			wantFormat FormatAfterFixMode
		}{
			{"resolve = false\nformat_after_fix = \"auto\"\n", ResolveModeFalse, FormatAfterFixAuto},
			{"resolve = true\nformat_after_fix = true\n", ResolveModeTrue, FormatAfterFixTrue},
			{"resolve = \"AUTO\"\nformat_after_fix = false\n", ResolveModeAuto, FormatAfterFixFalse},
			{"resolve = \"true\"\nformat_after_fix = \"false\"\n", ResolveModeTrue, FormatAfterFixFalse},
		}

		for _, tc := range valid {
			var d doc
			_, err := toml.Decode(tc.tomlStr, &d)
			require.NoError(t, err)
			assert.Equal(t, tc.wantRes, d.Resolve)
			assert.Equal(t, tc.wantFormat, d.FormatAfterFix)
		}

		invalid := []string{
			"resolve = \"sometimes\"\nformat_after_fix = \"auto\"\n",
			"resolve = 123\nformat_after_fix = \"auto\"\n",
			"resolve = false\nformat_after_fix = \"never\"\n",
			"resolve = false\nformat_after_fix = 42\n",
		}

		for _, tomlStr := range invalid {
			var d doc
			_, err := toml.Decode(tomlStr, &d)
			require.Error(t, err)
			assert.Contains(t, err.Error(), ErrInvalidLintOption.Error())

			dir := t.TempDir()
			cfgPath := filepath.Join(dir, FileName)
			require.NoError(t, os.WriteFile(cfgPath, []byte("[lint]\n"+tomlStr), 0o600))
			_, loaderErr := NewLoader(cfgPath)
			require.ErrorIs(t, loaderErr, ErrInvalidLintOption)
		}
	})

	t.Run("JSON bool and string forms", func(t *testing.T) {
		t.Parallel()

		var rm ResolveMode
		require.NoError(t, json.Unmarshal([]byte(`true`), &rm))
		assert.Equal(t, ResolveModeTrue, rm)
		require.NoError(t, json.Unmarshal([]byte(`false`), &rm))
		assert.Equal(t, ResolveModeFalse, rm)
		require.NoError(t, json.Unmarshal([]byte(`"auto"`), &rm))
		assert.Equal(t, ResolveModeAuto, rm)
		require.ErrorIs(t, json.Unmarshal([]byte(`"invalid"`), &rm), ErrInvalidLintOption)
		require.ErrorIs(t, json.Unmarshal([]byte(`123`), &rm), ErrInvalidLintOption)

		var fm FormatAfterFixMode
		require.NoError(t, json.Unmarshal([]byte(`true`), &fm))
		assert.Equal(t, FormatAfterFixTrue, fm)
		require.NoError(t, json.Unmarshal([]byte(`false`), &fm))
		assert.Equal(t, FormatAfterFixFalse, fm)
		require.NoError(t, json.Unmarshal([]byte(`"AUTO"`), &fm))
		assert.Equal(t, FormatAfterFixAuto, fm)
		require.ErrorIs(t, json.Unmarshal([]byte(`"always"`), &fm), ErrInvalidLintOption)
		require.ErrorIs(t, json.Unmarshal([]byte(`null`), &fm), ErrInvalidLintOption)
	})
}

func TestLintOptionsValidation(t *testing.T) {
	t.Parallel()

	t.Run("nil LintOptions validates", func(t *testing.T) {
		t.Parallel()

		var nilOpts *LintOptions
		assert.NoError(t, nilOpts.Validate())
	})

	cases := []struct {
		name   string
		mutate func(*LintOptions)
	}{
		{
			name:   "invalid resolve mode",
			mutate: func(o *LintOptions) { o.Resolve = ResolveMode("maybe") },
		},
		{
			name:   "invalid format_after_fix mode",
			mutate: func(o *LintOptions) { o.FormatAfterFix = FormatAfterFixMode("never") },
		},
		{
			name:   "zero max_fix_iterations",
			mutate: func(o *LintOptions) { o.MaxFixIterations = 0 },
		},
		{
			name:   "negative cache_max_mb",
			mutate: func(o *LintOptions) { o.CacheMaxMB = -1 },
		},
		{
			name:   "invalid fail_on",
			mutate: func(o *LintOptions) { o.FailOn = Severity("fatal") },
		},
		{
			name:   "blank select element",
			mutate: func(o *LintOptions) { o.Select = []string{"DEFAULT", "  "} },
		},
		{
			name:   "bad glob in exclude",
			mutate: func(o *LintOptions) { o.Exclude = []string{"models/[unclosed/*.sql"} },
		},
		{
			name:   "empty severity key",
			mutate: func(o *LintOptions) { o.Severity = map[string]Severity{" ": SeverityError} },
		},
		{
			name:   "invalid severity value",
			mutate: func(o *LintOptions) { o.Severity = map[string]Severity{"BQP001": Severity("panic")} },
		},
		{
			name:   "empty per_file_ignores pattern",
			mutate: func(o *LintOptions) { o.PerFileIgnores = map[string][]string{"": {"BQP001"}} },
		},
		{
			name:   "bad glob in per_file_ignores",
			mutate: func(o *LintOptions) { o.PerFileIgnores = map[string][]string{"[bad": {"BQP001"}} },
		},
		{
			name:   "empty rule list in per_file_ignores",
			mutate: func(o *LintOptions) { o.PerFileIgnores = map[string][]string{"models/*.sql": {}} },
		},
		{
			name:   "unknown rule in rules map",
			mutate: func(o *LintOptions) { o.Rules = map[string]RuleOptions{"BOGUS999": {}} },
		},
		{
			name: "invalid al06 rule options",
			mutate: func(o *LintOptions) {
				o.Rules = map[string]RuleOptions{"al06": {"min_alias_length": 10, "max_alias_length": 5}}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := DefaultLintOptions()
			tc.mutate(opts)
			err := opts.Validate()
			require.ErrorIs(t, err, ErrInvalidLintOption)
		})
	}
}

func TestLintRulesSchemaAllRulesAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("all 109 rules plus bqn and legacy aliases decode cleanly", func(t *testing.T) {
		t.Parallel()

		entries := allRuleEntryDefs()
		seenCodes := make(map[string]struct{}, len(entries))
		for _, e := range entries {
			seenCodes[e.code] = struct{}{}

			// Verify both code and slug are accepted in [lint.rules.*].
			for _, key := range []string{e.code, e.slug} {
				if key == "" {
					continue
				}

				dir := t.TempDir()
				cfgPath := filepath.Join(dir, FileName)
				require.NoError(t, os.WriteFile(cfgPath, []byte("[lint.rules."+key+"]\n"), 0o600))

				loader, err := NewLoader(cfgPath)
				require.NoError(t, err, "rule key %q failed to decode", key)

				loaded, err := loader.ConfigFor(filepath.Join(dir, "q.sql"), false)
				require.NoError(t, err)
				_, exists := loaded.Lint.RuleConfig(e.code)
				assert.True(t, exists, "missing rule %q in loaded config", e.code)
			}
		}

		// 109 rules + "BQN" family = 110 entries.
		assert.Len(t, seenCodes, 110)
	})

	t.Run("configurable rule options decode and validate", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		cfgPath := filepath.Join(dir, FileName)
		content := `
[lint.rules.al06]
min_alias_length = 2
max_alias_length = 30

[lint.rules.bqn]
dataset_pattern = "^[a-z]+_[a-z]+_0[1-8]_[a-z]+$"
allowed_layers = ["01_lnd", "08_met"]
exempt_columns = ["record_source"]

[lint.rules.select-star-persistent]
allow_ctes = false
allow_select_star_except = true
exempt_tables = ["raw.events"]

[lint.rules.cv09]
blocked_words = ["SELECT", "DROP"]
blocked_regex = "(?i)legacy_tbl"
match_source = true
`
		require.NoError(t, os.WriteFile(cfgPath, []byte(content), 0o600))

		loader, err := NewLoader(cfgPath)
		require.NoError(t, err)

		loaded, err := loader.ConfigFor(filepath.Join(dir, "q.sql"), false)
		require.NoError(t, err)

		al06, ok := loaded.Lint.RuleConfig("table-alias-length")
		require.True(t, ok)
		minAlias, ok := al06.Int("min_alias_length")
		require.True(t, ok)
		assert.Equal(t, 2, minAlias)

		bqnCfg, ok := loaded.Lint.RuleConfig("bqn")
		require.True(t, ok)
		exemptCols, ok := bqnCfg.Strings("exempt_columns")
		require.True(t, ok)
		assert.Equal(t, []string{"record_source"}, exemptCols)

		bqp004, ok := loaded.Lint.RuleConfig("BQP004")
		require.True(t, ok)
		allowCTEs, ok := bqp004.Bool("allow_ctes")
		require.True(t, ok)
		assert.False(t, allowCTEs)

		cv09, ok := loaded.Lint.RuleConfig("CV09")
		require.True(t, ok)
		regex, ok := cv09.String("blocked_regex")
		require.True(t, ok)
		assert.Equal(t, "(?i)legacy_tbl", regex)
	})

	t.Run("rejects unknown rule, duplicate aliases, bad types, unknown subkeys, invalid values", func(t *testing.T) {
		t.Parallel()

		badConfigs := []struct {
			name       string
			toml       string
			wantSubstr string
			wantIs     error
		}{
			{
				name:       "unknown rule name",
				toml:       "[lint.rules.not_a_rule]\nfoo = 1\n",
				wantSubstr: "unknown rule",
				wantIs:     ErrInvalidLintOption,
			},
			{
				name:       "case-insensitive duplicate rule keys",
				toml:       "[lint.rules.al06]\nmin_alias_length = 2\n[lint.rules.AL06]\nmax_alias_length = 10\n",
				wantSubstr: "duplicate rule section",
				wantIs:     ErrInvalidLintOption,
			},
			{
				name:       "code and slug duplicate rule keys",
				toml:       "[lint.rules.al06]\nmin_alias_length = 2\n[lint.rules.table-alias-length]\nmax_alias_length = 10\n",
				wantSubstr: "duplicate rule section",
				wantIs:     ErrInvalidLintOption,
			},
			{
				name:       "wrong type for rule option",
				toml:       "[lint.rules.al06]\nmin_alias_length = \"two\"\n",
				wantSubstr: "incompatible types",
			},
			{
				name:       "non-table rule entry",
				toml:       "[lint.rules]\nal06 = 1\n",
				wantSubstr: "expected table",
			},
			{
				name:       "unknown key inside configurable rule",
				toml:       "[lint.rules.al06]\nmin_alias_length = 2\nbogus_key = true\n",
				wantSubstr: `unknown option "lint.rules.al06.bogus_key"`,
			},
			{
				name:       "unknown key inside optionless rule",
				toml:       "[lint.rules.st03]\nbogus_key = true\n",
				wantSubstr: `unknown option "lint.rules.st03.bogus_key"`,
			},
			{
				name:   "invalid regex in cv09",
				toml:   "[lint.rules.cv09]\nblocked_regex = \"[unclosed\"\n",
				wantIs: ErrInvalidLintOption,
			},
			{
				name:   "invalid enum in am05",
				toml:   "[lint.rules.am05]\nfully_qualify_join_types = \"left\"\n",
				wantIs: ErrInvalidLintOption,
			},
			{
				name:   "invalid min_consumers in bqp008",
				toml:   "[lint.rules.bqp008]\nmin_consumers = 0\n",
				wantIs: ErrInvalidLintOption,
			},
			{
				name:   "negative scale in bqc014",
				toml:   "[lint.rules.bqc014]\namount_scale = -1\n",
				wantIs: ErrInvalidLintOption,
			},
			{
				name:   "zero max_quantifier_bound in bqg001",
				toml:   "[lint.rules.bqg001]\nmax_quantifier_bound = 0\n",
				wantIs: ErrInvalidLintOption,
			},
			{
				name:   "zero min_chain_depth in bqi005",
				toml:   "[lint.rules.bqi005]\nmin_chain_depth = 0\n",
				wantIs: ErrInvalidLintOption,
			},
		}

		for _, tc := range badConfigs {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				dir := t.TempDir()
				cfgPath := filepath.Join(dir, FileName)
				require.NoError(t, os.WriteFile(cfgPath, []byte(tc.toml), 0o600))

				_, err := NewLoader(cfgPath)
				require.Error(t, err)

				if tc.wantSubstr != "" {
					assert.Contains(t, err.Error(), tc.wantSubstr)
				}

				if tc.wantIs != nil {
					assert.ErrorIs(t, err, tc.wantIs)
				}
			})
		}
	})
}

func TestGlobMatchingAndPerFileIgnores(t *testing.T) {
	t.Parallel()

	cases := []struct {
		pattern string
		path    string
		want    bool
	}{
		{pattern: "models/staging/**/*.sql", path: "models/staging/orders.sql", want: true},
		{pattern: "models/staging/**/*.sql", path: "models/staging/a/b/orders.sql", want: true},
		{pattern: "models/staging/**/*.sql", path: "models/marts/orders.sql", want: false},
		{pattern: "**/*.sql", path: "orders.sql", want: true},
		{pattern: "**/*.sql", path: "a/b/orders.sql", want: true},
		{pattern: "*.sql", path: "orders.sql", want: true},
		{pattern: "*.sql", path: "a/orders.sql", want: false},
		{pattern: "target/**", path: "target/run/model.sql", want: true},
		{pattern: "models/??_[ab]/*.sql", path: "models/01_a/q.sql", want: true},
		{pattern: "models/??_[ab]/*.sql", path: "models/01_c/q.sql", want: false},
		{pattern: "**", path: "x/y/z.sql", want: true},
		{pattern: `models\staging\**\*.sql`, path: `models\staging\sub\q.sql`, want: true},
		{pattern: `models\staging\**\*.sql`, path: "models/staging/sub/q.sql", want: true},
		{pattern: "models/staging/**/*.sql", path: `models\staging\sub\q.sql`, want: true},
		{pattern: "a/*.sql", path: "a/./q.sql", want: true},
		{pattern: "a/*.sql", path: "a//q.sql", want: true},
		{pattern: "a/*.sql", path: "a/b/../q.sql", want: true},
		{pattern: "a/./*.sql", path: "a/q.sql", want: true},
		{pattern: "a//*.sql", path: "a/q.sql", want: true},
		{pattern: "tmp/**/*.sql", path: "/tmp/outside/q.sql", want: false},
		{pattern: "**/*.sql", path: "/tmp/outside/q.sql", want: false},
		{pattern: "**/*.sql", path: "../outside/q.sql", want: false},
		{pattern: "**", path: "../outside/q.sql", want: false},
		{pattern: "../outside/*.sql", path: "../outside/q.sql", want: true},
		{pattern: "/**/*.sql", path: "/tmp/outside/q.sql", want: true},
		{pattern: "/**/*.sql", path: "models/q.sql", want: false},
		{pattern: "/../outside/*.sql", path: "/outside/q.sql", want: true},
		{pattern: "/../outside/*.sql", path: "outside/q.sql", want: false},
		{pattern: "/tmp/a/../b/*.sql", path: "/tmp/b/q.sql", want: true},
		{pattern: "C:/../win/*.sql", path: "C:/win/q.sql", want: true},
		{pattern: `c:\outside\*.sql`, path: `C:\outside\q.sql`, want: true},
		{pattern: "", path: "x.sql", want: false},
		{pattern: "*.sql", path: "", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.pattern+"__"+tc.path, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.want, MatchGlob(tc.pattern, tc.path))
		})
	}

	assert.Equal(t, "models/q.sql", NormalizeMatchPath("", `models\q.sql`))
	extRel := NormalizeMatchPath("/tmp/repo", "/tmp/outside/q.sql")
	assert.Equal(t, "../outside/q.sql", extRel)
	assert.False(t, MatchGlob("tmp/**/*.sql", extRel))
	assert.False(t, MatchGlob("**/*.sql", extRel))
	assert.Equal(t, "/tmp/outside/q.sql", NormalizeMatchPath("", "/tmp/outside/q.sql"))
	assert.False(t, MatchGlob("tmp/**/*.sql", NormalizeMatchPath("", "/tmp/outside/q.sql")))
	winExt := NormalizeMatchPath("", `C:\outside\q.sql`)
	assert.Equal(t, "C:/outside/q.sql", winExt)
	assert.False(t, MatchGlob("outside/*.sql", winExt))
	assert.False(t, MatchGlob("**/*.sql", winExt))

	rebased := MergeLintHierarchy(
		&LintOptions{
			Exclude:        []string{`models\staging\**\*.sql`},
			PerFileIgnores: map[string][]string{`models\staging\**\*.sql`: {"BQP004"}},
		},
		DefaultLintOptions(),
		LintDefinedFields{},
		"/repo",
		"/repo/models",
	)
	assert.Equal(t, []string{"staging/**/*.sql"}, rebased.Exclude)
	assert.Equal(t, []string{"BQP004"}, rebased.PerFileIgnores["staging/**/*.sql"])

	ignores := map[string][]string{
		"models/staging/**/*.sql": {"BQP004", "BQN"},
		"tests/**/*.sql":          {"require_partition_filter"},
	}

	assert.True(t, MatchPerFileIgnore(ignores, "models/staging/sub/q.sql", "BQP004", "select-star-persistent"))
	assert.True(t, MatchPerFileIgnore(ignores, "models/staging/q.sql", "BQN001", "dataset-naming-layer"))
	assert.False(t, MatchPerFileIgnore(ignores, "models/staging/q.sql", "BQP001"))
	assert.True(t, MatchPerFileIgnore(ignores, "tests/unit/test_a.sql", "BQP001", "require-partition-filter", "require_partition_filter"))

	slugPrefixIgnores := map[string][]string{
		"models/*.sql": {"SELECT", "REQUIRE"},
	}
	assert.False(t, MatchPerFileIgnore(slugPrefixIgnores, "models/q.sql", "BQP004", "select-star-persistent"))
	assert.False(t, MatchPerFileIgnore(slugPrefixIgnores, "models/q.sql", "BQP001", "require-partition-filter", "require_partition_filter"))
	assert.True(t, MatchPerFileIgnore(map[string][]string{"models/*.sql": {"BQP"}}, "models/q.sql", "BQP004", "select-star-persistent"))
	assert.True(t, MatchPerFileIgnore(map[string][]string{"models/*.sql": {"select-star-persistent"}}, "models/q.sql", "BQP004", "select-star-persistent"))
}

func TestAbsoluteGlobPreservationAcrossDecodeMergeAndMatch(t *testing.T) {
	t.Parallel()

	t.Run("ValidateGlob rejects bare roots and accepts absolute globs", func(t *testing.T) {
		t.Parallel()

		for _, bad := range []string{"/", "///", "/./", "/..", "/../..", "/a/..", ".", "./", `C:\`, "c:/", "C:/..", `c:\..`} {
			require.ErrorIs(t, ValidateGlob(bad), ErrInvalidLintOption, "pattern %q should be rejected", bad)
		}

		for _, good := range []string{"/**/*.sql", "/tmp/outside/*.sql", "/../outside/*.sql", "/tmp/a/../b/*.sql", `c:\outside\*.sql`, "../outside/*.sql"} {
			require.NoError(t, ValidateGlob(good), "pattern %q should be valid", good)
		}
	})

	t.Run("NewLoader TOML round-trip preserves absolute globs and isolates repo-relative files", func(t *testing.T) {
		t.Parallel()

		repoDir := t.TempDir()
		cfgPath := filepath.Join(repoDir, FileName)
		cfg := `
[lint]
exclude = ["/tmp/outside/*.sql", "//var//./log/*.sql/", 'c:\outside\*.sql\']
extend_exclude = ["/**/*.sql"]

[lint.per_file_ignores]
"/**/*.sql" = ["BQP001"]
"/tmp/outside/*.sql" = ["BQP004"]
'c:\win\*.sql' = ["AL06"]
`
		require.NoError(t, os.WriteFile(cfgPath, []byte(cfg), 0o600))

		loader, err := NewLoader(cfgPath)
		require.NoError(t, err)

		loaded, err := loader.ConfigFor(filepath.Join(repoDir, "models", "q.sql"), false)
		require.NoError(t, err)

		assert.Equal(t, []string{"/tmp/outside/*.sql", "/var/log/*.sql", "C:/outside/*.sql"}, loaded.Lint.Exclude)
		assert.Equal(t, []string{"/**/*.sql"}, loaded.Lint.ExtendExclude)
		assert.Equal(t, []string{"BQP001"}, loaded.Lint.PerFileIgnores["/**/*.sql"])
		assert.Equal(t, []string{"BQP004"}, loaded.Lint.PerFileIgnores["/tmp/outside/*.sql"])
		assert.Equal(t, []string{"AL06"}, loaded.Lint.PerFileIgnores["C:/win/*.sql"])

		assert.False(t, MatchPerFileIgnore(loaded.Lint.PerFileIgnores, "models/q.sql", "BQP001"))
		assert.False(t, MatchPerFileIgnore(loaded.Lint.PerFileIgnores, "tmp/outside/q.sql", "BQP004"))
		assert.True(t, MatchPerFileIgnore(loaded.Lint.PerFileIgnores, "/tmp/outside/q.sql", "BQP004"))
		assert.True(t, MatchPerFileIgnore(loaded.Lint.PerFileIgnores, "/tmp/outside/q.sql", "BQP001"))
		assert.True(t, MatchPerFileIgnore(loaded.Lint.PerFileIgnores, "C:/win/q.sql", "AL06"))

		bqp001 := RuleSpec{Code: "BQP001", Slug: SlugRequirePartitionFilter, DefaultEnabled: true, DefaultSeverity: SeverityWarning}
		bqp004 := RuleSpec{Code: "BQP004", Slug: "select-star-persistent", DefaultEnabled: true, DefaultSeverity: SeverityWarning}

		inLocalModels := loaded.PrecedenceInput(filepath.Join(repoDir, "models", "q.sql"))
		eff1 := ResolveRule(bqp001, inLocalModels)
		assert.True(t, eff1.Enabled)
		assert.NotEqual(t, "per_file_ignores", eff1.Source)

		inLocalTmp := loaded.PrecedenceInput(filepath.Join(repoDir, "tmp", "outside", "q.sql"))
		eff4 := ResolveRule(bqp004, inLocalTmp)
		assert.True(t, eff4.Enabled)
		assert.NotEqual(t, "per_file_ignores", eff4.Source)

		inExternal := loaded.PrecedenceInput("/tmp/outside/q.sql")
		assert.Equal(t, loaded.BaseDir, inExternal.BaseDir)
		assert.Equal(t, "../outside/q.sql", NormalizeMatchPath("/tmp/repo", "/tmp/outside/q.sql"))
		assert.False(t, ResolveRule(bqp004, inExternal).Enabled)
		assert.Equal(t, "per_file_ignores", ResolveRule(bqp004, inExternal).Source)
		assert.False(t, ResolveRule(bqp001, inExternal).Enabled)
		assert.Equal(t, "per_file_ignores", ResolveRule(bqp001, inExternal).Source)

		// Relative escaping paths must NOT match POSIX absolute patterns.
		inRelOutside := loaded.PrecedenceInput("../outside/q.sql")
		assert.True(t, ResolveRule(bqp001, inRelOutside).Enabled)
		assert.True(t, ResolveRule(bqp004, inRelOutside).Enabled)
	})

	t.Run("TOML rejects duplicate normalized drive-case, dotdot, and root per_file_ignores", func(t *testing.T) {
		t.Parallel()

		for _, bad := range []string{
			"[lint.per_file_ignores]\n'c:\\outside\\*.sql' = ['BQP001']\n'C:/outside/*.sql' = ['BQP004']\n",
			"[lint.per_file_ignores]\n'/../outside/*.sql' = ['BQP001']\n'/outside/*.sql' = ['BQP004']\n",
			"[lint.per_file_ignores]\n'/' = ['BQP001']\n",
			"[lint.per_file_ignores]\n'///' = ['BQP001']\n",
			"[lint.per_file_ignores]\n'/..' = ['BQP001']\n",
			"[lint.per_file_ignores]\n'/../..' = ['BQP001']\n",
			"[lint.per_file_ignores]\n'C:/..' = ['BQP001']\n",
		} {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, FileName)
			require.NoError(t, os.WriteFile(cfgPath, []byte(bad), 0o600))
			_, err := NewLoader(cfgPath)
			require.ErrorIs(t, err, ErrInvalidLintOption)
		}
	})

	t.Run("MergeLintOptions and MergeLintHierarchy preserve absolute globs", func(t *testing.T) {
		t.Parallel()

		client := &LintOptions{
			Exclude: []string{"/tmp/outside/*.sql/"},
			PerFileIgnores: map[string][]string{
				"/tmp/outside/*.sql": {"BQP004"},
				"/**/*.sql":          {"BQP001"},
				`c:\win\*.sql`:       {"AL06"},
				"C:/win/*.sql":       {"AL04"},
			},
		}
		mergedClient := MergeLintOptions(
			nil,
			LintDefinedFields{},
			client,
			LintDefinedFields{Exclude: true, PerFileIgnores: true},
		)
		assert.Equal(t, []string{"/tmp/outside/*.sql"}, mergedClient.Exclude)
		assert.Equal(t, []string{"BQP004"}, mergedClient.PerFileIgnores["/tmp/outside/*.sql"])
		assert.Equal(t, []string{"BQP001"}, mergedClient.PerFileIgnores["/**/*.sql"])
		assert.ElementsMatch(t, []string{"AL06", "AL04"}, mergedClient.PerFileIgnores["C:/win/*.sql"])
		assert.False(t, MatchPerFileIgnore(mergedClient.PerFileIgnores, "tmp/outside/q.sql", "BQP004"))
		assert.True(t, MatchPerFileIgnore(mergedClient.PerFileIgnores, "/tmp/outside/q.sql", "BQP004"))

		rebased := MergeLintHierarchy(
			&LintOptions{
				Exclude:       []string{"/tmp/outside/*.sql/", `c:\outside\*.sql\`},
				ExtendExclude: []string{"/**/*.sql", "tmp/generated/*.sql"},
				PerFileIgnores: map[string][]string{
					"/**/*.sql":          {"BQP001"},
					"/tmp/outside/*.sql": {"BQP004"},
					`c:\win\*.sql\`:      {"AL06"},
					"tmp/models/*.sql":   {"BQP002"},
				},
			},
			DefaultLintOptions(),
			LintDefinedFields{},
			"/repo",
			"/repo/tmp",
		)
		assert.Equal(t, []string{"/tmp/outside/*.sql", "C:/outside/*.sql"}, rebased.Exclude)
		assert.Equal(t, []string{"/**/*.sql", "generated/*.sql"}, rebased.ExtendExclude)
		assert.Equal(t, []string{"BQP001"}, rebased.PerFileIgnores["/**/*.sql"])
		assert.Equal(t, []string{"BQP004"}, rebased.PerFileIgnores["/tmp/outside/*.sql"])
		assert.Equal(t, []string{"AL06"}, rebased.PerFileIgnores["C:/win/*.sql"])
		assert.Equal(t, []string{"BQP002"}, rebased.PerFileIgnores["models/*.sql"])
	})

	t.Run("Loader ConfigFor extends merge preserves parent absolute globs", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		childDir := filepath.Join(root, "tmp")
		require.NoError(t, os.MkdirAll(childDir, 0o750))

		require.NoError(t, writeFolderConfig(root, []byte(`
[lint]
exclude = ["/tmp/outside/*.sql"]

[lint.per_file_ignores]
"/**/*.sql" = ["BQP001"]
"/tmp/outside/*.sql" = ["BQP004"]
`)))
		require.NoError(t, writeFolderConfig(childDir, []byte(`
extends = "../.bqlang/config.toml"

[lint]
extend_ignore = ["ST01"]
`)))

		loader, err := NewLoader("")
		require.NoError(t, err)

		loaded, err := loader.ConfigFor(filepath.Join(childDir, "q.sql"), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"/tmp/outside/*.sql"}, loaded.Lint.Exclude)
		assert.Equal(t, []string{"BQP001"}, loaded.Lint.PerFileIgnores["/**/*.sql"])
		assert.Equal(t, []string{"BQP004"}, loaded.Lint.PerFileIgnores["/tmp/outside/*.sql"])

		bqp001 := RuleSpec{Code: "BQP001", Slug: SlugRequirePartitionFilter, DefaultEnabled: true, DefaultSeverity: SeverityWarning}
		eff := ResolveRule(bqp001, loaded.PrecedenceInput(filepath.Join(childDir, "q.sql")))
		assert.True(t, eff.Enabled)
	})
}

func TestHierarchicalMergeAndPrecedence(t *testing.T) {
	t.Parallel()

	t.Run("Loader merges an extends chain parent-to-child", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		modelsDir := filepath.Join(root, "models")
		stagingDir := filepath.Join(modelsDir, "staging")
		require.NoError(t, os.MkdirAll(stagingDir, 0o750))

		rootCfg := `
[format]
indentation = 4

[cost]
warn_above = "1 TB"

[lint]
select = ["DEFAULT", "AL06"]
extend_select = ["BQI001"]
ignore = ["ST01"]
cache_dir = ".root-cache"
exclude = ["target/**"]

[lint.severity]
BQP001 = "error"
BQC001 = "warning"

[lint.per_file_ignores]
"models/staging/**/*.sql" = ["BQP004"]
"tests/**/*.sql" = ["BQP002"]

[lint.rules.al06]
min_alias_length = 2
`
		childCfg := `
extends = "../.bqlang/config.toml"

[format]
keyword_style = "LOWER_CASE"

[lint]
extend_select = ["BQI002", "BQI001"]
extend_ignore = ["ST03"]
extend_exclude = ["tmp/**"]

[lint.severity]
BQC001 = "error"

[lint.per_file_ignores]
"marts/*.sql" = ["BQP001"]

[lint.rules.al06]
max_alias_length = 20
`
		require.NoError(t, writeFolderConfig(root, []byte(rootCfg)))
		require.NoError(t, writeFolderConfig(modelsDir, []byte(childCfg)))

		loader, err := NewLoader("")
		require.NoError(t, err)

		target := filepath.Join(stagingDir, "orders.sql")
		loaded, err := loader.ConfigFor(target, false)
		require.NoError(t, err)

		// extends merges [format] and [cost] key by key.
		assert.Equal(t, FolderConfigPath(modelsDir), loaded.ConfigPath)
		assert.Equal(t, modelsDir, loaded.BaseDir)
		assert.Equal(t, 4, loaded.PrintOptions.Indentation, "[format] inherits the parent's indentation through extends")
		assert.Equal(t, formatter.LowerCase, loaded.PrintOptions.KeywordStyle)
		assert.Equal(t, int64(1e12), loaded.LSP.CostWarningThresholdBytes)
		assert.True(t, loaded.LSPDefined.CostWarningThresholdBytes)

		// [lint] merged parent-to-child.
		assert.Equal(t, []string{"DEFAULT", "AL06"}, loaded.Lint.Select)
		assert.Equal(t, []string{"BQI001", "BQI002"}, loaded.Lint.ExtendSelect)
		assert.Equal(t, []string{"ST01"}, loaded.Lint.Ignore)
		assert.Equal(t, []string{"ST03"}, loaded.Lint.ExtendIgnore)
		assert.Equal(t, filepath.Join(root, ".root-cache"), loaded.Lint.CacheDir)
		assert.Equal(t, []string{"tmp/**"}, loaded.Lint.ExtendExclude)
		assert.Empty(t, loaded.Lint.Exclude, "root target/** cannot match inside models/")
		assert.Equal(t, SeverityError, loaded.Lint.Severity["BQP001"])
		assert.Equal(t, SeverityError, loaded.Lint.Severity["BQC001"])
		assert.Equal(t, []string{"BQP004"}, loaded.Lint.PerFileIgnores["staging/**/*.sql"])
		assert.Equal(t, []string{"BQP001"}, loaded.Lint.PerFileIgnores["marts/*.sql"])
		assert.NotContains(t, loaded.Lint.PerFileIgnores, "tests/**/*.sql")

		// Two-level rule option merge.
		al06, ok := loaded.Lint.RuleConfig("AL06")
		require.True(t, ok)
		minLen, ok := al06.Int("min_alias_length")
		require.True(t, ok)
		maxLen, ok := al06.Int("max_alias_length")
		require.True(t, ok)
		assert.Equal(t, 2, minLen)
		assert.Equal(t, 20, maxLen)

		// Deep-clone mutation isolation.
		loaded.Lint.Select[0] = "MUTATED"
		loaded.Lint.Severity["BQP001"] = SeverityOff
		loaded.Lint.PerFileIgnores["staging/**/*.sql"][0] = "MUTATED"
		loaded.Lint.Rules["al06"]["min_alias_length"] = 999

		loaded2, err := loader.ConfigFor(target, false)
		require.NoError(t, err)
		assert.Equal(t, "DEFAULT", loaded2.Lint.Select[0])
		assert.Equal(t, SeverityError, loaded2.Lint.Severity["BQP001"])
		assert.Equal(t, "BQP004", loaded2.Lint.PerFileIgnores["staging/**/*.sql"][0])
		minLen2, _ := loaded2.Lint.Rules["al06"].Int("min_alias_length")
		assert.Equal(t, 2, minLen2)
	})

	t.Run("child select resets inherited extend_select", func(t *testing.T) {
		t.Parallel()

		parent := DefaultLintOptions()
		parent.Select = []string{"DEFAULT"}
		parent.ExtendSelect = []string{"BQI001", "AL06"}

		child := DefaultLintOptions()
		child.Select = []string{"BQP001"}
		childDef := LintDefinedFields{Select: true}

		merged := MergeLintHierarchy(parent, child, childDef, "", "")
		assert.Equal(t, []string{"BQP001"}, merged.Select)
		assert.Empty(t, merged.ExtendSelect)
	})

	t.Run("extends merge runs post-merge Validate", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		childDir := filepath.Join(root, "sub")
		require.NoError(t, os.MkdirAll(childDir, 0o750))

		require.NoError(t, writeFolderConfig(
			root,
			[]byte("[lint.rules.al06]\nmin_alias_length = 10\n")))
		require.NoError(t, writeFolderConfig(
			childDir,
			[]byte("extends = \"..\"\n[lint.rules.al06]\nmax_alias_length = 5\n")))

		loader, err := NewLoader("")
		require.NoError(t, err)

		// Parent alone is valid.
		parentCfg, err := loader.ConfigFor(filepath.Join(root, "q.sql"), false)
		require.NoError(t, err)
		al06, ok := parentCfg.Lint.RuleConfig("AL06")
		require.True(t, ok)
		minLen, ok := al06.Int("min_alias_length")
		require.True(t, ok)
		assert.Equal(t, 10, minLen)

		// Merged parent+child violates min_alias_length <= max_alias_length.
		_, err = loader.ConfigFor(filepath.Join(childDir, "q.sql"), false)
		require.ErrorIs(t, err, ErrInvalidLintOption)

		// Subsequent calls on childDir continue to return the error (not cached as nil).
		_, err2 := loader.ConfigFor(filepath.Join(childDir, "q.sql"), false)
		require.ErrorIs(t, err2, ErrInvalidLintOption)
	})
}

func TestLegacyLSPBridgeAndFiveLevelPrecedence(t *testing.T) {
	t.Parallel()

	bqp001 := RuleSpec{
		Code:            "BQP001",
		Slug:            SlugRequirePartitionFilter,
		Aliases:         []string{LegacySlugRequirePartitionFilter},
		DefaultEnabled:  true,
		DefaultSeverity: SeverityWarning,
	}
	bqp002 := RuleSpec{
		Code:            "BQP002",
		Slug:            SlugMissingPartitionFilter,
		Aliases:         []string{LegacySlugMissingPartitionFilter},
		DefaultEnabled:  true,
		DefaultSeverity: SeverityWarning,
	}
	bq01 := RuleSpec{
		Code:            "BQ01",
		Slug:            "forbid-with-expression",
		DefaultEnabled:  false,
		DefaultSeverity: SeverityInfo,
	}

	t.Run("RulePrefix isolates BQ from BQP", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, "BQ", RulePrefix("BQ01"))
		assert.Equal(t, "BQP", RulePrefix("BQP001"))
		assert.Equal(t, "AL", RulePrefix("AL06"))
		assert.Equal(t, "BQP001", CanonicalRuleCode("require_partition_filter"))
		assert.Equal(t, "BQP002", CanonicalRuleCode("missing-partition-filter"))
		assert.Equal(t, "BQP003", CanonicalRuleCode("clustering_filter"))
		assert.Equal(t, "AL06", CanonicalRuleCode("table-alias-length"))

		in := PrecedenceInput{
			FileLint: &LintOptions{
				Select:   []string{"BQ"},
				Severity: map[string]Severity{"BQ": SeverityError},
			},
			FileLintDefined: LintDefinedFields{Select: true, Severity: true},
		}

		effBQ01 := ResolveRule(bq01, in)
		assert.True(t, effBQ01.Enabled)
		assert.Equal(t, SeverityError, effBQ01.Severity)

		effBQP001 := ResolveRule(bqp001, in)
		assert.False(t, effBQP001.Enabled, "select=[BQ] must NOT select BQP001")
		assert.Equal(t, SeverityWarning, effBQP001.Severity, "severity.BQ must NOT affect BQP001")
	})

	t.Run("LegacyLSPSeverities is gated by LSPDefinedFields and Bridge respects lint.severity", func(t *testing.T) {
		t.Parallel()

		lspOpts := DefaultLSPOptions()
		lspOpts.RequirePartitionFilterSeverity = SeverityError
		lspOpts.MissingPartitionFilterSeverity = SeverityHint

		// Only RequirePartitionFilterSeverity is marked defined.
		def := LSPDefinedFields{RequirePartitionFilterSeverity: true}
		assert.Equal(t, map[string]Severity{
			"BQP001": SeverityError,
		}, LegacyLSPSeverities(lspOpts, def))

		// Bridge fills BQP001, skips BQP002 (not defined), and does not overwrite BQP003 if set in [lint.severity].
		lintOpts := DefaultLintOptions()
		lintOpts.Severity = map[string]Severity{
			"require_partition_filter": SeverityInfo,
		}
		defAll := LSPDefinedFields{
			RequirePartitionFilterSeverity: true,
			MissingPartitionFilterSeverity: true,
			ClusteringFilterSeverity:       true,
		}
		BridgeLegacyLSPSeverities(lintOpts, lspOpts, defAll)
		assert.Equal(t, SeverityInfo, lintOpts.Severity["require_partition_filter"])
		assert.NotContains(t, lintOpts.Severity, "BQP001")
		assert.Equal(t, SeverityHint, lintOpts.Severity["BQP002"])
		assert.Equal(t, SeverityWarning, lintOpts.Severity["BQP003"])
	})

	t.Run("all 5 precedence levels resolve in strict order", func(t *testing.T) {
		t.Parallel()

		clientLSP := DefaultLSPOptions()
		clientLSP.RequirePartitionFilterSeverity = SeverityHint
		clientLSP.MissingPartitionFilterSeverity = SeverityError
		clientLSPDef := LSPDefinedFields{
			RequirePartitionFilterSeverity: true,
			MissingPartitionFilterSeverity: true,
		}

		clientLint := DefaultLintOptions()
		clientLint.Severity = map[string]Severity{"BQP001": SeverityInfo}
		clientLintDef := LintDefinedFields{Severity: true}

		fileLSP := DefaultLSPOptions()
		fileLSP.RequirePartitionFilterSeverity = SeverityOff
		fileLSP.MissingPartitionFilterSeverity = SeverityInfo
		fileLSPDef := LSPDefinedFields{
			RequirePartitionFilterSeverity: true,
			MissingPartitionFilterSeverity: true,
		}

		fileLint := DefaultLintOptions()
		fileLint.Severity = map[string]Severity{"BQP001": SeverityError}
		fileLint.PerFileIgnores = map[string][]string{"models/ignored/*.sql": {"BQP001"}}
		fileLintDef := LintDefinedFields{Severity: true, PerFileIgnores: true}

		baseIn := PrecedenceInput{
			FilePath:          "/repo/models/normal/q.sql",
			BaseDir:           "/repo",
			FileLint:          fileLint,
			FileLintDefined:   fileLintDef,
			FileLSP:           fileLSP,
			FileLSPDefined:    fileLSPDef,
			ClientLint:        clientLint,
			ClientLintDefined: clientLintDef,
			ClientLSP:         clientLSP,
			ClientLSPDefined:  clientLSPDef,
		}

		// Level 3 ([lint.severity] BQP001="error") beats Level 4 ([lsp] BQP001="off") & Level 5 (client).
		eff1 := ResolveRule(bqp001, baseIn)
		assert.True(t, eff1.Enabled)
		assert.Equal(t, SeverityError, eff1.Severity)
		assert.Equal(t, "lint", eff1.Source)

		// Level 4 ([lsp] BQP002="info") beats Level 5 (client BQP002="error").
		eff2 := ResolveRule(bqp002, baseIn)
		assert.True(t, eff2.Enabled)
		assert.Equal(t, SeverityInfo, eff2.Severity)
		assert.Equal(t, "lsp", eff2.Source)

		// Level 2 ([lint.per_file_ignores]) disables BQP001 on matching file.
		ignoredIn := baseIn
		ignoredIn.FilePath = "/repo/models/ignored/q.sql"
		effIgnored := ResolveRule(bqp001, ignoredIn)
		assert.False(t, effIgnored.Enabled)
		assert.Equal(t, "per_file_ignores", effIgnored.Source)

		// Level 1 (CLI) overrides Level 2 ([lint.per_file_ignores]) and Level 3 ([lint.severity]).
		cliIn := ignoredIn
		cliIn.CLI = &LintOverrides{
			Select:        []string{"BQP001"},
			SelectDefined: true,
			Severity:      map[string]Severity{"BQP001": SeverityHint},
		}
		effCLI := ResolveRule(bqp001, cliIn)
		assert.True(t, effCLI.Enabled)
		assert.Equal(t, SeverityHint, effCLI.Severity)
		assert.Equal(t, "cli", effCLI.Source)
	})

	t.Run("CLI severity does not re-enable default-on rules excluded by CLI select", func(t *testing.T) {
		t.Parallel()

		effAll := ResolveRule(bqp001, PrecedenceInput{
			CLI: &LintOverrides{
				Select:        []string{"AL04"},
				SelectDefined: true,
				Severity:      map[string]Severity{"ALL": SeverityError},
			},
		})
		assert.False(t, effAll.Enabled)

		effExact := ResolveRule(bqp001, PrecedenceInput{
			CLI: &LintOverrides{
				Select:        []string{"AL04"},
				SelectDefined: true,
				Severity:      map[string]Severity{"BQP001": SeverityError},
			},
		})
		assert.False(t, effExact.Enabled)

		effExtended := ResolveRule(bqp001, PrecedenceInput{
			CLI: &LintOverrides{
				Select:        []string{"AL04"},
				SelectDefined: true,
				ExtendSelect:  []string{"BQP001"},
				Severity:      map[string]Severity{"BQP001": SeverityError},
			},
		})
		assert.True(t, effExtended.Enabled)
		assert.Equal(t, SeverityError, effExtended.Severity)

		// Without CLI SelectDefined, CLI severity can still re-enable a default-on rule disabled by [lsp].
		effNoSelect := ResolveRule(bqp001, PrecedenceInput{
			FileLSP:        &LSPOptions{RequirePartitionFilterSeverity: SeverityOff},
			FileLSPDefined: LSPDefinedFields{RequirePartitionFilterSeverity: true},
			CLI: &LintOverrides{
				Severity: map[string]Severity{"BQP001": SeverityError},
			},
		})
		assert.True(t, effNoSelect.Enabled)
		assert.Equal(t, SeverityError, effNoSelect.Severity)

		// Without CLI SelectDefined, CLI severity also re-enables a rule disabled by [lint.severity] = "off".
		effLintOff := ResolveRule(bqp001, PrecedenceInput{
			FileLint:        &LintOptions{Severity: map[string]Severity{"BQP001": SeverityOff}},
			FileLintDefined: LintDefinedFields{Severity: true},
			CLI: &LintOverrides{
				Severity: map[string]Severity{"ALL": SeverityError},
			},
		})
		assert.True(t, effLintOff.Enabled)
		assert.Equal(t, SeverityError, effLintOff.Severity)
	})

	t.Run("CLI and lint severity without select do not re-enable rules disabled by enabled/select/ignore/per_file_ignores", func(t *testing.T) {
		t.Parallel()

		cliSeverityAll := &LintOverrides{
			Severity: map[string]Severity{"ALL": SeverityError},
		}

		cases := []struct {
			name string
			in   PrecedenceInput
		}{
			{
				name: "disabled by lint.per_file_ignores",
				in: PrecedenceInput{
					FilePath:        "models/ignored.sql",
					FileLint:        &LintOptions{PerFileIgnores: map[string][]string{"models/*.sql": {"BQP001"}}},
					FileLintDefined: LintDefinedFields{PerFileIgnores: true},
					CLI:             cliSeverityAll,
				},
			},
			{
				name: "disabled by lint.enabled=false",
				in: PrecedenceInput{
					FileLint:        &LintOptions{Enabled: false},
					FileLintDefined: LintDefinedFields{Enabled: true},
					CLI:             cliSeverityAll,
				},
			},
			{
				name: "disabled by lint.select",
				in: PrecedenceInput{
					FileLint:        &LintOptions{Select: []string{"AL04"}},
					FileLintDefined: LintDefinedFields{Select: true},
					CLI:             cliSeverityAll,
				},
			},
			{
				name: "disabled by lint.ignore",
				in: PrecedenceInput{
					FileLint:        &LintOptions{Ignore: []string{"BQP001"}},
					FileLintDefined: LintDefinedFields{Ignore: true},
					CLI:             cliSeverityAll,
				},
			},
			{
				name: "disabled by lint.extend_ignore",
				in: PrecedenceInput{
					FileLint:        &LintOptions{ExtendIgnore: []string{"BQP001"}},
					FileLintDefined: LintDefinedFields{ExtendIgnore: true},
					CLI:             cliSeverityAll,
				},
			},
			{
				name: "lsp off combined with lint.ignore",
				in: PrecedenceInput{
					FileLSP:         &LSPOptions{RequirePartitionFilterSeverity: SeverityOff},
					FileLSPDefined:  LSPDefinedFields{RequirePartitionFilterSeverity: true},
					FileLint:        &LintOptions{Ignore: []string{"BQP001"}},
					FileLintDefined: LintDefinedFields{Ignore: true},
					CLI:             cliSeverityAll,
				},
			},
			{
				name: "lsp off combined with lint.select excluding BQP001 and lint.severity ALL=error",
				in: PrecedenceInput{
					FileLSP:        &LSPOptions{RequirePartitionFilterSeverity: SeverityOff},
					FileLSPDefined: LSPDefinedFields{RequirePartitionFilterSeverity: true},
					FileLint: &LintOptions{
						Select:   []string{"AL04"},
						Severity: map[string]Severity{"ALL": SeverityError},
					},
					FileLintDefined: LintDefinedFields{Select: true, Severity: true},
				},
			},
			{
				name: "client disabled via enabled=false with lint.severity ALL=error",
				in: PrecedenceInput{
					ClientLint:        &LintOptions{Enabled: false},
					ClientLintDefined: LintDefinedFields{Enabled: true},
					FileLint:          &LintOptions{Severity: map[string]Severity{"ALL": SeverityError}},
					FileLintDefined:   LintDefinedFields{Severity: true},
				},
			},
			{
				name: "client disabled via select with lint.severity ALL=error",
				in: PrecedenceInput{
					ClientLint:        &LintOptions{Select: []string{"AL04"}},
					ClientLintDefined: LintDefinedFields{Select: true},
					FileLint:          &LintOptions{Severity: map[string]Severity{"ALL": SeverityError}},
					FileLintDefined:   LintDefinedFields{Severity: true},
				},
			},
			{
				name: "client disabled via ignore with lint.severity ALL=error",
				in: PrecedenceInput{
					ClientLint:        &LintOptions{Ignore: []string{"BQP001"}},
					ClientLintDefined: LintDefinedFields{Ignore: true},
					FileLint:          &LintOptions{Severity: map[string]Severity{"ALL": SeverityError}},
					FileLintDefined:   LintDefinedFields{Severity: true},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				eff := ResolveRule(bqp001, tc.in)
				assert.False(t, eff.Enabled, "BQP001 must remain disabled")
			})
		}

		// Symmetry: client [lsp] "off" IS re-enabled by [lint.severity] ALL="error" when no select excludes it.
		effClientLSPOff := ResolveRule(bqp001, PrecedenceInput{
			ClientLSP:        &LSPOptions{RequirePartitionFilterSeverity: SeverityOff},
			ClientLSPDefined: LSPDefinedFields{RequirePartitionFilterSeverity: true},
			FileLint:         &LintOptions{Severity: map[string]Severity{"ALL": SeverityError}},
			FileLintDefined:  LintDefinedFields{Severity: true},
		})
		assert.True(t, effClientLSPOff.Enabled)
		assert.Equal(t, SeverityError, effClientLSPOff.Severity)
		assert.Equal(t, "lint", effClientLSPOff.Source)
	})

	t.Run("zero-value LoadedConfig is nil-safe in PrecedenceInput", func(t *testing.T) {
		t.Parallel()

		var nilCfg *LoadedConfig
		assert.Equal(t, PrecedenceInput{FilePath: "q.sql"}, nilCfg.PrecedenceInput("q.sql"))

		legacyCfg := &LoadedConfig{}
		eff := ResolveRule(bqp001, legacyCfg.PrecedenceInput("q.sql"))
		assert.True(t, eff.Enabled)
		assert.Equal(t, SeverityWarning, eff.Severity)
		assert.Equal(t, "default", eff.Source)
	})

	t.Run("opt-in rules re-enable via higher severity only when previously selected and silenced by severity off", func(t *testing.T) {
		t.Parallel()

		bqn001 := RuleSpec{
			Code:            "BQN001",
			Slug:            "dataset-naming-layer",
			DefaultEnabled:  false,
			DefaultSeverity: SeverityWarning,
		}
		al06 := RuleSpec{
			Code:            "AL06",
			Slug:            "table-alias-length",
			DefaultEnabled:  false,
			DefaultSeverity: SeverityWarning,
		}

		// (a) Unselected opt-in rule + severity "off" + CLI.Severity ALL=error / exact=error stays disabled.
		for _, cliSev := range []map[string]Severity{
			{"ALL": SeverityError},
			{"BQN001": SeverityError},
		} {
			eff := ResolveRule(bqn001, PrecedenceInput{
				FileLint:        &LintOptions{Severity: map[string]Severity{"BQN001": SeverityOff}},
				FileLintDefined: LintDefinedFields{Severity: true},
				CLI:             &LintOverrides{Severity: cliSev},
			})
			assert.False(t, eff.Enabled, "unselected opt-in rule must stay disabled under CLI severity %v", cliSev)
		}

		// (b1) Selected via [lint] select=["ALL"] + [lint.severity]="off" + CLI.Severity ALL=error re-enables with Source="cli".
		effSelectALL := ResolveRule(bqn001, PrecedenceInput{
			FileLint: &LintOptions{
				Select:   []string{"ALL"},
				Severity: map[string]Severity{"BQN001": SeverityOff},
			},
			FileLintDefined: LintDefinedFields{Select: true, Severity: true},
			CLI: &LintOverrides{
				Severity: map[string]Severity{"ALL": SeverityError},
			},
		})
		assert.True(t, effSelectALL.Enabled)
		assert.Equal(t, SeverityError, effSelectALL.Severity)
		assert.Equal(t, "cli", effSelectALL.Source)

		// (b2) Selected via [lint] extend_select=["AL06"] + [lint.severity]="off" + CLI.Severity exact/ALL re-enables with Source="cli".
		for _, cliSev := range []map[string]Severity{
			{"ALL": SeverityError},
			{"AL06": SeverityError},
		} {
			effExtend := ResolveRule(al06, PrecedenceInput{
				FileLint: &LintOptions{
					ExtendSelect: []string{"AL06"},
					Severity:     map[string]Severity{"AL06": SeverityOff},
				},
				FileLintDefined: LintDefinedFields{ExtendSelect: true, Severity: true},
				CLI:             &LintOverrides{Severity: cliSev},
			})
			assert.True(t, effExtend.Enabled, "extend_select AL06 should re-enable under CLI severity %v", cliSev)
			assert.Equal(t, SeverityError, effExtend.Severity)
			assert.Equal(t, "cli", effExtend.Source)
		}

		// (c) ClientLint select=["ALL"] + severity={"BQN001": "off"} + file [lint.severity] BQN001="error" re-enables with Source="lint".
		effClientToLint := ResolveRule(bqn001, PrecedenceInput{
			ClientLint: &LintOptions{
				Select:   []string{"ALL"},
				Severity: map[string]Severity{"BQN001": SeverityOff},
			},
			ClientLintDefined: LintDefinedFields{Select: true, Severity: true},
			FileLint: &LintOptions{
				Severity: map[string]Severity{"BQN001": SeverityError},
			},
			FileLintDefined: LintDefinedFields{Severity: true},
		})
		assert.True(t, effClientToLint.Enabled)
		assert.Equal(t, SeverityError, effClientToLint.Severity)
		assert.Equal(t, "lint", effClientToLint.Source)

		// (d) Structural disable after severity "off" (per_file_ignores / CLI select) still blocks CLI severity re-enablement.
		effPerFileIgnored := ResolveRule(bqn001, PrecedenceInput{
			FilePath: "models/q.sql",
			FileLint: &LintOptions{
				Select:         []string{"ALL"},
				Severity:       map[string]Severity{"BQN001": SeverityOff},
				PerFileIgnores: map[string][]string{"models/*.sql": {"BQN001"}},
			},
			FileLintDefined: LintDefinedFields{Select: true, Severity: true, PerFileIgnores: true},
			CLI: &LintOverrides{
				Severity: map[string]Severity{"ALL": SeverityError},
			},
		})
		assert.False(t, effPerFileIgnored.Enabled)
	})
}

func TestParseFormatAfterFixMode(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		raw  string
		want FormatAfterFixMode
	}{
		{"auto", FormatAfterFixAuto},
		{" AUTO ", FormatAfterFixAuto},
		{"true", FormatAfterFixTrue},
		{" TRUE ", FormatAfterFixTrue},
		{"false", FormatAfterFixFalse},
		{" False ", FormatAfterFixFalse},
	} {
		got, err := ParseFormatAfterFixMode(tc.raw)
		require.NoError(t, err, "raw=%q", tc.raw)
		assert.Equal(t, tc.want, got)
	}

	for _, bad := range []string{"", "   ", "yes", "no", "1", "0", "never"} {
		_, err := ParseFormatAfterFixMode(bad)
		require.ErrorIs(t, err, ErrInvalidLintOption, "bad=%q", bad)
	}
}

func TestRuleOptionCatalogReturnsIsolatedCopy(t *testing.T) {
	t.Parallel()

	catA := RuleOptionCatalog()
	require.NotEmpty(t, catA["AL01"])
	require.NotEmpty(t, catA["AL06"])

	catA["AL01"][0].Enum[0] = "mutated"
	*catA["AL06"][0].Minimum = 999
	delete(catA, "BQN")

	catB := RuleOptionCatalog()
	assert.Equal(t, []string{"explicit", "implicit"}, catB["AL01"][0].Enum)
	require.NotNil(t, catB["AL06"][0].Minimum)
	assert.Equal(t, 1, *catB["AL06"][0].Minimum)
	assert.Len(t, catB["BQN"], 6)
}
