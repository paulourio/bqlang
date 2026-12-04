package bqconfig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

func TestIsBQLFilename(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		want bool
	}{
		// Supported suffixes
		{name: "query.bql", want: true},
		{name: "query.sql", want: true},
		{name: "query.bql.j2", want: true},
		{name: "query.sql.j2", want: true},
		{name: "query.bql.tpl", want: true},
		{name: "query.sql.tpl", want: true},
		{name: "models/mart/orders.sql", want: true},
		{name: "/abs/path/model.sql.tpl", want: true},
		{name: "dir.txt/query.bql.tpl", want: true},
		{name: ".hidden.sql", want: true},
		{name: ".hidden.sql.tpl", want: true},

		// Unsupported / edge cases
		{name: "", want: false},
		{name: "/", want: false},
		{name: string(filepath.Separator), want: false},
		{name: ".", want: false},
		{name: "..", want: false},
		{name: "dir.sql/", want: false},
		{name: "dir.sql" + string(filepath.Separator), want: false},
		{name: "dir.sql/notes.txt", want: false},
		{name: "QUERY.SQL", want: false},
		{name: "query.SQL", want: false},
		{name: "query.sql.J2", want: false},
		{name: "query.sql.TPL", want: false},
		{name: "query.sql.bak", want: false},
		{name: "model.tpl", want: false},
		{name: "model.j2", want: false},
		{name: "model.bql.jinja2", want: false},
		{name: "sql", want: false},
		{name: "bql", want: false},
		{name: "notes.txt", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, IsBQLFilename(tc.name))
		})
	}
}

func TestDefaultLSPOptions(t *testing.T) {
	// Subtest uses t.Setenv, so parent runs sequentially.
	t.Run("defaults match specification", func(t *testing.T) {
		opts := DefaultLSPOptions()
		require.NotNil(t, opts)
		assert.Empty(t, opts.DefaultProject)
		assert.Empty(t, opts.DefaultDataset)
		assert.Empty(t, opts.SchemaDirs)
		assert.False(t, opts.BigQueryAPIEnabled)
		assert.True(t, opts.DiagnosticsEnabled)
		assert.Equal(t, 86400, opts.CacheTTLSeconds)
		assert.Equal(t, 60, opts.SemanticRecheckAfterSeconds)
		assert.Equal(t, SeverityWarning, opts.RequirePartitionFilterSeverity)
		assert.Equal(t, "bqpls", filepath.Base(opts.CacheDir))
		assert.True(t, filepath.IsAbs(opts.CacheDir))
		require.NoError(t, opts.Validate())

		data, err := json.Marshal(opts)
		require.NoError(t, err)

		var decoded LSPOptions
		require.NoError(t, json.Unmarshal(data, &decoded))
		assert.Equal(t, *opts, decoded)
	})

	t.Run("falls back to temp dir when UserCacheDir fails", func(t *testing.T) {
		t.Setenv("XDG_CACHE_HOME", "")
		t.Setenv("HOME", "")

		opts := DefaultLSPOptions()
		assert.Equal(t, filepath.Join(os.TempDir(), "bqpls"), opts.CacheDir)
	})
}

func TestLSPOptionsValidation(t *testing.T) {
	t.Parallel()

	t.Run("severity IsValid exhaustive", func(t *testing.T) {
		t.Parallel()

		for _, s := range []Severity{SeverityError, SeverityWarning, SeverityInfo, SeverityHint, SeverityOff} {
			assert.True(t, s.IsValid(), "expected %q to be valid", s)
		}

		for _, s := range []Severity{"", "warn", "ERROR", "fatal"} {
			assert.False(t, s.IsValid(), "expected %q to be invalid", s)
		}
	})

	t.Run("nil LSPOptions validates", func(t *testing.T) {
		t.Parallel()

		var nilOpts *LSPOptions
		assert.NoError(t, nilOpts.Validate())
	})

	t.Run("rejects invalid values wrapping ErrInvalidLSPOption", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name   string
			mutate func(*LSPOptions)
		}{
			{
				name: "negative cache_ttl_seconds",
				mutate: func(o *LSPOptions) {
					o.CacheTTLSeconds = -1
				},
			},
			{
				name: "negative semantic_recheck_after_seconds",
				mutate: func(o *LSPOptions) {
					o.SemanticRecheckAfterSeconds = -1
				},
			},
			{
				name: "invalid require_partition_filter_severity",
				mutate: func(o *LSPOptions) {
					o.RequirePartitionFilterSeverity = Severity("invalid")
				},
			},
			{
				name: "empty require_partition_filter_severity",
				mutate: func(o *LSPOptions) {
					o.RequirePartitionFilterSeverity = ""
				},
			},
			{
				name: "empty schema_dirs entry",
				mutate: func(o *LSPOptions) {
					o.SchemaDirs = []string{"./schemas", ""}
				},
			},
			{
				name: "whitespace schema_dirs entry",
				mutate: func(o *LSPOptions) {
					o.SchemaDirs = []string{" \t\n "}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				opts := DefaultLSPOptions()
				tc.mutate(opts)

				err := opts.Validate()
				require.Error(t, err)
				assert.ErrorIs(t, err, ErrInvalidLSPOption)
			})
		}
	})

	t.Run("accepts zero cache_ttl_seconds and valid schema_dirs", func(t *testing.T) {
		t.Parallel()

		opts := DefaultLSPOptions()
		opts.CacheTTLSeconds = 0
		opts.SemanticRecheckAfterSeconds = 0
		opts.SchemaDirs = []string{"schemas", "/abs/schemas"}
		opts.RequirePartitionFilterSeverity = SeverityOff
		assert.NoError(t, opts.Validate())
	})
}

func TestLSPCoexistenceAcrossAllLayouts(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		toml        string
		wantKeyword formatter.PrintCase
		wantWarnUSD float64
		wantSev     Severity
	}{
		{
			name:        "cost and lint severity only",
			toml:        "[cost]\nwarn_above = \"$5\"\n\n[lint.severity]\nBQP001 = \"error\"\n",
			wantKeyword: formatter.UpperCase,
			wantWarnUSD: 5,
			wantSev:     SeverityError,
		},
		{
			name:        "format with cost and lint severity",
			toml:        "[format]\nkeyword_style = \"LOWER_CASE\"\n\n[cost]\nwarn_above = \"$2.5\"\n\n[lint.severity]\nBQP001 = \"info\"\n",
			wantKeyword: formatter.LowerCase,
			wantWarnUSD: 2.5,
			wantSev:     SeverityInfo,
		},
		{
			name: "format styles with cost and lint severity",
			toml: `
[format]
keyword_style = "UPPER_CASE"

[[format.styles]]
name = "mart"
include = "mart/*.sql"
[format.styles.options]
keyword_style = "LOWER_CASE"

[cost]
warn_above = "$10"

[lint.severity]
BQP001 = "error"
`,
			wantKeyword: formatter.LowerCase,
			wantWarnUSD: 10,
			wantSev:     SeverityError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			cfgPath := FolderConfigPath(dir)
			require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
			require.NoError(t, os.WriteFile(cfgPath, []byte(tc.toml), 0o600))

			target := filepath.Join(dir, "mart", "orders.sql")

			// Test upward discovery.
			loader, err := NewLoader("", WithUserConfig(""))
			require.NoError(t, err)

			cfg, err := loader.ConfigFor(target, false)
			require.NoError(t, err)
			assert.Equal(t, tc.wantKeyword, cfg.PrintOptions.KeywordStyle)
			assert.InDelta(t, tc.wantWarnUSD, cfg.LSP.CostWarningThresholdUSD, 1e-9)
			assert.Equal(t, tc.wantSev, cfg.Lint.Severity["BQP001"])
			assert.Equal(t, dir, cfg.BaseDir)
			assert.Equal(t, cfgPath, cfg.ConfigPath)

			// Test explicit config path.
			explicitLoader, err := NewLoader(cfgPath, WithUserConfig(""))
			require.NoError(t, err)

			explicitCfg, err := explicitLoader.ConfigFor(target, false)
			require.NoError(t, err)
			assert.Equal(t, tc.wantKeyword, explicitCfg.PrintOptions.KeywordStyle)
			assert.InDelta(t, tc.wantWarnUSD, explicitCfg.LSP.CostWarningThresholdUSD, 1e-9)
			assert.Equal(t, tc.wantSev, explicitCfg.Lint.Severity["BQP001"])
			assert.Equal(t, dir, explicitCfg.BaseDir)
			assert.Equal(t, cfgPath, explicitCfg.ConfigPath)
		})
	}
}

func TestLSPFieldOverridesAndPathResolution(t *testing.T) {
	t.Parallel()

	t.Run("ResolveLSPPaths resolves relative paths against baseDir and Clone isolates mutations", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		workspace := filepath.Join(root, "repo")
		require.NoError(t, os.MkdirAll(workspace, 0o750))

		absSchemas := filepath.Join(root, "shared_schemas")
		opts := DefaultLSPOptions()
		opts.DefaultProject = "analytics-prod"
		opts.DefaultDataset = "core_mart"
		opts.SchemaDirs = []string{"./schemas", "../shared", absSchemas}
		opts.BigQueryAPIEnabled = true
		opts.CacheDir = ".bqpls-cache"
		opts.CacheTTLSeconds = 3600
		opts.DiagnosticsEnabled = false
		opts.RequirePartitionFilterSeverity = SeverityError

		ResolveLSPPaths(opts, workspace)

		assert.Equal(t, []string{
			filepath.Join(workspace, "schemas"),
			filepath.Join(root, "shared"),
			absSchemas,
		}, opts.SchemaDirs)
		assert.Equal(t, filepath.Join(workspace, ".bqpls-cache"), opts.CacheDir)

		cp := opts.Clone()
		cp.SchemaDirs[0] = "/mutated"
		cp.DefaultProject = "mutated"
		assert.Equal(t, filepath.Join(workspace, "schemas"), opts.SchemaDirs[0])
		assert.Equal(t, "analytics-prod", opts.DefaultProject)
	})

	t.Run("explicit empty cache_dir stays empty", func(t *testing.T) {
		t.Parallel()

		opts := DefaultLSPOptions()
		opts.CacheDir = ""
		ResolveLSPPaths(opts, "/tmp/repo")
		assert.Empty(t, opts.CacheDir)
	})
}

func TestLSPValidationErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		toml       string
		wantSubstr string
	}{
		{
			name:       "legacy lsp table rejected in config.toml",
			toml:       "[lsp]\ndefault_project = \"p\"\n",
			wantSubstr: "[lsp] is not part of config.toml",
		},
		{
			name:       "legacy options table rejected in config.toml",
			toml:       "[options]\nindentation = 2\n",
			wantSubstr: "options",
		},
		{
			name:       "legacy print_options table rejected in config.toml",
			toml:       "[print_options]\nindentation = 2\n",
			wantSubstr: "print_options",
		},
		{
			name:       "legacy styles table rejected in config.toml",
			toml:       "[[styles]]\nname = \"s\"\n",
			wantSubstr: "styles",
		},
		{
			name:       "unknown top-level key",
			toml:       "stray_key = 1\n",
			wantSubstr: `unknown option "stray_key"`,
		},
		{
			name:       "invalid cost warn_above",
			toml:       "[cost]\nwarn_above = \"not-a-size\"\n",
			wantSubstr: "warn_above",
		},
		{
			name:       "invalid cost severity",
			toml:       "[cost]\nseverity = \"critical\"\n",
			wantSubstr: "severity",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			cfgPath := FolderConfigPath(dir)
			require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
			require.NoError(t, os.WriteFile(cfgPath, []byte(tc.toml), 0o600))

			_, err := NewLoader(cfgPath, WithUserConfig(""))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantSubstr)
		})
	}
}

func TestLoaderDiscoveryCachingAndRace(t *testing.T) {
	t.Parallel()

	t.Run("missing config returns defaults and empty metadata", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		loader, err := NewLoader("")
		require.NoError(t, err)

		cfg, err := loader.ConfigFor(filepath.Join(dir, "sub", "query.sql"), false)
		require.NoError(t, err)
		assert.Empty(t, cfg.BaseDir)
		assert.Empty(t, cfg.ConfigPath)
		assert.Equal(t, formatter.DefaultPrintOptions(), cfg.PrintOptions)
		assert.Equal(t, DefaultLSPOptions(), cfg.LSP)

		opts, err := loader.OptionsFor(filepath.Join(dir, "sub", "query.sql"), false)
		require.NoError(t, err)
		assert.Equal(t, formatter.DefaultPrintOptions(), opts)
	})

	t.Run("Invalidate reloads discovered and explicit configs", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		sub := filepath.Join(dir, "nested")
		require.NoError(t, os.MkdirAll(sub, 0o750))

		cfgPath := FolderConfigPath(dir)
		require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
		queryPath := filepath.Join(sub, "q.sql")

		require.NoError(t, os.WriteFile(cfgPath, []byte("[format]\nkeyword_style = \"LOWER_CASE\"\n[cost]\nwarn_above = \"$1\"\n"), 0o600))

		loader, err := NewLoader("", WithUserConfig(""))
		require.NoError(t, err)

		cfg1, err := loader.ConfigFor(queryPath, false)
		require.NoError(t, err)
		assert.Equal(t, formatter.LowerCase, cfg1.PrintOptions.KeywordStyle)
		assert.InDelta(t, 1.0, cfg1.LSP.CostWarningThresholdUSD, 1e-9)

		// Update file on disk; the cache revalidates by stat identity, so the
		// next lookup sees the edit without Invalidate.
		require.NoError(t, os.WriteFile(cfgPath, []byte("[format]\nkeyword_style = \"UPPER_CASE\"\n[cost]\nwarn_above = \"$2\"\n"), 0o600))

		reloaded, err := loader.ConfigFor(queryPath, false)
		require.NoError(t, err)
		assert.Equal(t, formatter.UpperCase, reloaded.PrintOptions.KeywordStyle)
		assert.InDelta(t, 2.0, reloaded.LSP.CostWarningThresholdUSD, 1e-9)

		// Explicit loader Invalidate reloads and surfaces parse errors if file becomes invalid.
		explicitLoader, err := NewLoader(cfgPath, WithUserConfig(""))
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(cfgPath, []byte("[cost]\nwarn_above = \"$3\"\n"), 0o600))
		require.NoError(t, explicitLoader.Invalidate())

		ecfg, err := explicitLoader.ConfigFor(queryPath, false)
		require.NoError(t, err)
		assert.InDelta(t, 3.0, ecfg.LSP.CostWarningThresholdUSD, 1e-9)

		require.NoError(t, os.WriteFile(cfgPath, []byte("bad_key = 1\n"), 0o600))
		err = explicitLoader.Invalidate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), `unknown option "bad_key"`)
	})

	t.Run("concurrent ConfigFor, OptionsFor, and Invalidate pass race detector", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		sub1 := filepath.Join(dir, "a", "b")
		sub2 := filepath.Join(dir, "c", "d")
		require.NoError(t, os.MkdirAll(sub1, 0o750))
		require.NoError(t, os.MkdirAll(sub2, 0o750))

		cfgPath := FolderConfigPath(dir)
		require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
		require.NoError(t, os.WriteFile(cfgPath, []byte(`
[format]
keyword_style = "UPPER_CASE"

[[format.styles]]
name = "a"
regex = "^a/"
[format.styles.options]
keyword_style = "LOWER_CASE"

[cost]
warn_above = "$7"
`), 0o600))

		loader, err := NewLoader("", WithUserConfig(""))
		require.NoError(t, err)

		explicitLoader, err := NewLoader(cfgPath, WithUserConfig(""))
		require.NoError(t, err)

		var wg sync.WaitGroup

		for i := range 16 {
			wg.Add(1)

			go func(idx int) {
				defer wg.Done()

				target := filepath.Join(sub1, "q.sql")
				if idx%2 == 1 {
					target = filepath.Join(sub2, "q.sql")
				}

				for j := range 20 {
					cfg, cerr := loader.ConfigFor(target, false)
					if cerr == nil && cfg.LSP.CostWarningThresholdUSD != 7 {
						t.Errorf("unexpected CostWarningThresholdUSD: %v", cfg.LSP.CostWarningThresholdUSD)
					}

					_, _ = explicitLoader.OptionsFor(target, false)

					if j%5 == 0 {
						_ = loader.Invalidate()
						_ = explicitLoader.Invalidate()
					}
				}
			}(i)
		}

		wg.Wait()
	})
}

func TestLoaderStdinDiscovery(t *testing.T) {
	// Uses t.Chdir, so runs sequentially.
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o750))

	cfgPath := FolderConfigPath(dir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
	require.NoError(t, os.WriteFile(cfgPath, []byte(`
[format]
keyword_style = "UPPER_CASE"

[[format.styles]]
name = "sub"
include = "sub/*.sql"
[format.styles.options]
keyword_style = "LOWER_CASE"

[cost]
warn_above = "$4"
`), 0o600))

	t.Chdir(sub)

	loader, err := NewLoader("", WithUserConfig(""))
	require.NoError(t, err)

	cfg, err := loader.ConfigFor("<standard input>", true)
	require.NoError(t, err)
	assert.Equal(t, formatter.UpperCase, cfg.PrintOptions.KeywordStyle)
	assert.InDelta(t, 4.0, cfg.LSP.CostWarningThresholdUSD, 1e-9)
	assert.Equal(t, cfgPath, cfg.ConfigPath)
}

func TestLSPDefinedFieldsAndMergePrecedence(t *testing.T) {
	t.Parallel()

	clientOpts := &LSPOptions{
		DefaultProject:                 "ext-proj",
		DefaultDataset:                 "ext-ds",
		SchemaDirs:                     []string{"/ext/schemas"},
		BigQueryAPIEnabled:             true,
		CacheDir:                       "/ext/cache",
		CacheTTLSeconds:                3600,
		SemanticRecheckAfterSeconds:    120,
		DiagnosticsEnabled:             false,
		RequirePartitionFilterSeverity: SeverityError,
	}
	clientDef := LSPDefinedFields{
		DefaultProject:                 true,
		DefaultDataset:                 true,
		SchemaDirs:                     true,
		BigQueryAPIEnabled:             true,
		CacheDir:                       true,
		CacheTTLSeconds:                true,
		SemanticRecheckAfterSeconds:    true,
		DiagnosticsEnabled:             true,
		RequirePartitionFilterSeverity: true,
	}

	t.Run("no config file uses extension settings", func(t *testing.T) {
		t.Parallel()

		merged := MergeLSPOptions(DefaultLSPOptions(), LSPDefinedFields{}, clientOpts, clientDef)
		assert.Equal(t, "ext-proj", merged.DefaultProject)
		assert.Equal(t, "ext-ds", merged.DefaultDataset)
		assert.Equal(t, []string{"/ext/schemas"}, merged.SchemaDirs)
		assert.True(t, merged.BigQueryAPIEnabled)
		assert.Equal(t, "/ext/cache", merged.CacheDir)
		assert.Equal(t, 3600, merged.CacheTTLSeconds)
		assert.Equal(t, 120, merged.SemanticRecheckAfterSeconds)
		assert.False(t, merged.DiagnosticsEnabled)
		assert.Equal(t, SeverityError, merged.RequirePartitionFilterSeverity)
	})

	t.Run("formatting-only config file inherits all extension settings", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		cfgPath := FolderConfigPath(dir)
		require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
		require.NoError(t, os.WriteFile(cfgPath, []byte("[format]\nindentation = 4\n"), 0o600))

		loader, err := NewLoader(cfgPath, WithUserConfig(""))
		require.NoError(t, err)

		loaded, err := loader.ConfigFor(filepath.Join(dir, "q.sql"), false)
		require.NoError(t, err)
		assert.False(t, loaded.LSPDefined.Any())

		merged := MergeLSPOptions(loaded.LSP, loaded.LSPDefined, clientOpts, clientDef)
		assert.Equal(t, "ext-proj", merged.DefaultProject)
		assert.True(t, merged.BigQueryAPIEnabled)
		assert.False(t, merged.DiagnosticsEnabled)
	})

	t.Run("file LSP overrides beat extension settings including explicit false and zero", func(t *testing.T) {
		t.Parallel()

		fileOpts := DefaultLSPOptions()
		fileOpts.DefaultProject = "file-proj"
		fileOpts.BigQueryAPIEnabled = false
		fileOpts.CacheTTLSeconds = 0
		fileOpts.SemanticRecheckAfterSeconds = 0
		fileOpts.DiagnosticsEnabled = true
		fileDef := LSPDefinedFields{
			DefaultProject:              true,
			BigQueryAPIEnabled:          true,
			CacheTTLSeconds:             true,
			SemanticRecheckAfterSeconds: true,
			DiagnosticsEnabled:          true,
		}

		merged := MergeLSPOptions(fileOpts, fileDef, clientOpts, clientDef)
		assert.Equal(t, "file-proj", merged.DefaultProject)
		assert.Equal(t, "ext-ds", merged.DefaultDataset, "omitted file field inherits extension value")
		assert.Equal(t, []string{"/ext/schemas"}, merged.SchemaDirs, "omitted file field inherits extension value")
		assert.False(t, merged.BigQueryAPIEnabled, "explicit false must override extension true")
		assert.Equal(t, "/ext/cache", merged.CacheDir)
		assert.Equal(t, 0, merged.CacheTTLSeconds, "explicit 0 must override extension TTL")
		assert.Equal(t, 0, merged.SemanticRecheckAfterSeconds, "explicit 0 must override extension semantic recheck threshold")
		assert.True(t, merged.DiagnosticsEnabled, "explicit true must override extension false")
		assert.Equal(t, SeverityError, merged.RequirePartitionFilterSeverity)
	})
}

func TestLintCoexistenceAndStrictRejectionAcrossAllLayouts(t *testing.T) {
	t.Parallel()

	t.Run("valid lint configurations in config.toml", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name        string
			toml        string
			wantKeyword formatter.PrintCase
			wantResolve ResolveMode
			wantFormat  FormatAfterFixMode
			wantAny     bool
		}{
			{
				name:        "standalone lint",
				toml:        "[lint]\nresolve = \"auto\"\nformat_after_fix = false\nselect = [\"BQP\"]\n",
				wantKeyword: formatter.UpperCase,
				wantResolve: ResolveModeAuto,
				wantFormat:  FormatAfterFixFalse,
				wantAny:     true,
			},
			{
				name:        "empty lint table sets Section without Any",
				toml:        "[lint]\n",
				wantKeyword: formatter.UpperCase,
				wantResolve: ResolveModeFalse,
				wantFormat:  FormatAfterFixAuto,
				wantAny:     false,
			},
			{
				name:        "lint alongside format",
				toml:        "[format]\nkeyword_style = \"LOWER_CASE\"\n[lint]\nenabled = false\nresolve = true\n",
				wantKeyword: formatter.LowerCase,
				wantResolve: ResolveModeTrue,
				wantFormat:  FormatAfterFixAuto,
				wantAny:     true,
			},
			{
				name: "lint alongside format styles and cost",
				toml: `
[format]
keyword_style = "LOWER_CASE"

[[format.styles]]
name = "default"
include = "*.sql"
[format.styles.options]
keyword_style = "LOWER_CASE"

[cost]
warn_above = "$5"

[lint]
resolve = false
format_after_fix = "auto"

[lint.severity]
require_partition_filter = "Error"
BQC = "warning"

[lint.per_file_ignores]
"models/staging/**/*.sql" = ["BQP004"]

[lint.rules.bqn]
exempt_columns = ["record_source"]
`,
				wantKeyword: formatter.LowerCase,
				wantResolve: ResolveModeFalse,
				wantFormat:  FormatAfterFixAuto,
				wantAny:     true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				dir := t.TempDir()
				cfgPath := FolderConfigPath(dir)
				require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
				require.NoError(t, os.WriteFile(cfgPath, []byte(tc.toml), 0o600))

				target := filepath.Join(dir, "q.sql")

				loader, err := NewLoader("", WithUserConfig(""))
				require.NoError(t, err)

				cfg, err := loader.ConfigFor(target, false)
				require.NoError(t, err)
				assert.Equal(t, tc.wantKeyword, cfg.PrintOptions.KeywordStyle)
				assert.Equal(t, tc.wantResolve, cfg.Lint.Resolve)
				assert.Equal(t, tc.wantFormat, cfg.Lint.FormatAfterFix)
				assert.True(t, cfg.LintDefined.Section)
				assert.Equal(t, tc.wantAny, cfg.LintDefined.Any())

				explicitLoader, err := NewLoader(cfgPath, WithUserConfig(""))
				require.NoError(t, err)

				ecfg, err := explicitLoader.ConfigFor(target, false)
				require.NoError(t, err)
				assert.Equal(t, tc.wantResolve, ecfg.Lint.Resolve)
				assert.Equal(t, tc.wantFormat, ecfg.Lint.FormatAfterFix)
			})
		}
	})

	t.Run("rejects unknown keys inside lint", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name       string
			toml       string
			wantSubstr string
		}{
			{
				name:       "unknown key in standalone lint",
				toml:       "[lint]\nunknown_lint_key = true\n",
				wantSubstr: `unknown option "lint.unknown_lint_key"`,
			},
			{
				name:       "unknown key in lint alongside format",
				toml:       "[format]\nkeyword_style = \"LOWER_CASE\"\n[lint]\nunknown_lint_key = true\n",
				wantSubstr: `unknown option "lint.unknown_lint_key"`,
			},
			{
				name:       "unknown nested table inside lint",
				toml:       "[lint.bogus]\nx = 1\n",
				wantSubstr: `unknown option "lint.bogus`,
			},
			{
				name:       "unknown top-level key alongside valid lint",
				toml:       "stray_key = 1\n[lint]\nenabled = true\n",
				wantSubstr: `unknown option "stray_key"`,
			},
			{
				name:       "unknown key inside lint.rules.al06",
				toml:       "[format]\nindentation = 2\n[lint.rules.al06]\nunknown_sub = 1\n",
				wantSubstr: `unknown option "lint.rules.al06.unknown_sub"`,
			},
			{
				name:       "non-table lint value",
				toml:       "lint = \"not-a-table\"\n",
				wantSubstr: "parse config",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				dir := t.TempDir()
				cfgPath := FolderConfigPath(dir)
				require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
				require.NoError(t, os.WriteFile(cfgPath, []byte(tc.toml), 0o600))

				_, err := NewLoader(cfgPath, WithUserConfig(""))
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantSubstr)
			})
		}
	})

	t.Run("explicit empty lint cache_dir stays empty while relative resolves against BaseDir", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		cfgPath := FolderConfigPath(dir)
		require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
		require.NoError(t, os.WriteFile(cfgPath, []byte("[lint]\ncache_dir = \"\"\n"), 0o600))

		loader, err := NewLoader(cfgPath, WithUserConfig(""))
		require.NoError(t, err)

		loaded, err := loader.ConfigFor(filepath.Join(dir, "q.sql"), false)
		require.NoError(t, err)
		assert.Empty(t, loaded.Lint.CacheDir)

		relCfg := filepath.Join(dir, "rel.toml")
		require.NoError(t, os.WriteFile(relCfg, []byte("[lint]\ncache_dir = \".bqlint-cache\"\n"), 0o600))

		relLoader, err := NewLoader(relCfg, WithUserConfig(""))
		require.NoError(t, err)

		relLoaded, err := relLoader.ConfigFor(filepath.Join(dir, "q.sql"), false)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, ".bqlint-cache"), relLoaded.Lint.CacheDir)
	})
}

func TestCloneOrDefaultLSPOptions(t *testing.T) {
	t.Parallel()

	def := CloneOrDefaultLSPOptions(nil)
	require.NotNil(t, def)
	assert.Equal(t, DefaultLSPOptions(), def)

	orig := DefaultLSPOptions()
	orig.DefaultProject = "proj-a"
	orig.SchemaDirs = []string{"/schemas/a"}
	orig.ProjectCacheTTLSeconds = map[string]int{"proj-a": 60}

	cloned := CloneOrDefaultLSPOptions(orig)
	cloned.DefaultProject = "proj-b"
	cloned.SchemaDirs[0] = "/schemas/b"
	cloned.ProjectCacheTTLSeconds["proj-a"] = 120

	assert.Equal(t, "proj-a", orig.DefaultProject)
	assert.Equal(t, []string{"/schemas/a"}, orig.SchemaDirs)
	assert.Equal(t, 60, orig.ProjectCacheTTLSeconds["proj-a"])
}
