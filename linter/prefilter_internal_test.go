package linter

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
)

// unfilteredRegistry returns a copy of the global registry whose bindings
// carry no pre-filter, so every enabled rule runs on every statement.
func unfilteredRegistry() *ruleRegistry {
	reg := *buildGlobalRegistry()
	reg.dispatcher = ASTDispatcher{}
	reg.requiredKinds = [MaxRules][8]uint64{}
	for i := range reg.bindings {
		b := &reg.bindings[i]
		b.RequiredTokens, b.RequiredKinds = 0, nil
		if b.CheckASTNode != nil {
			reg.dispatcher.Register(RuleID(i), reg.rules[i].Code, 0, b.ASTKinds, nil, b.CheckASTNode)
		}
	}

	return &reg
}

type prefilterInput struct {
	name     string
	filename string
	sql      string
	config   string
}

// prefilterInputs collects every SQL input of the rule fixtures and the rule
// documentation examples: each rule's positive cases sit just inside the
// facts its pre-filter requires.
func prefilterInputs(t *testing.T) []prefilterInput {
	t.Helper()

	var out []prefilterInput

	fixtures, err := filepath.Glob(filepath.Join("testdata", "rules", "*.toml"))
	require.NoError(t, err)
	require.NotEmpty(t, fixtures)
	for _, path := range fixtures {
		var file struct {
			Cases []struct {
				Kind       string `toml:"kind"`
				Filename   string `toml:"filename"`
				ConfigTOML string `toml:"config_toml"`
				Input      string `toml:"input"`
			} `toml:"cases"`
		}
		_, err = toml.DecodeFile(path, &file)
		require.NoError(t, err, path)

		for i, c := range file.Cases {
			filename := c.Filename
			if filename == "" {
				filename = "fixture.sql"
				if c.Kind == "jinja" {
					filename = "fixture.sql.j2"
				}
			}

			out = append(out, prefilterInput{
				name:     fmt.Sprintf("%s#%d", filepath.Base(path), i),
				filename: filename,
				sql:      c.Input,
				config:   c.ConfigTOML,
			})
		}
	}

	docs, err := filepath.Glob(filepath.Join("ruledocs", "*.toml"))
	require.NoError(t, err)
	require.NotEmpty(t, docs)
	for _, path := range docs {
		var file struct {
			Examples []struct {
				Bad  string `toml:"bad"`
				Good string `toml:"good"`
			} `toml:"examples"`
		}
		_, err = toml.DecodeFile(path, &file)
		require.NoError(t, err, path)

		for _, ex := range file.Examples {
			for _, sql := range []string{ex.Bad, ex.Good} {
				if sql != "" {
					out = append(out, prefilterInput{name: filepath.Base(path), filename: "doc.sql", sql: sql})
				}
			}
		}
	}

	return out
}

// allRulesConfig returns caseConfig with every rule selected, keeping its
// rule options.
func allRulesConfig(t *testing.T, caseConfig string) string {
	t.Helper()

	m := map[string]any{}
	_, err := toml.Decode(caseConfig, &m)
	require.NoError(t, err)

	lint, _ := m["lint"].(map[string]any)
	if lint == nil {
		lint = map[string]any{}
	}

	for _, key := range []string{"ignore", "extend_ignore", "extend_select"} {
		delete(lint, key)
	}

	lint["select"] = []string{"ALL"}
	m["lint"] = lint

	var buf bytes.Buffer
	require.NoError(t, toml.NewEncoder(&buf).Encode(m))

	return buf.String()
}

func newPrefilterLinter(t *testing.T, config string, store *catalog.Store) *Linter {
	t.Helper()

	cfgPath := bqconfig.FolderConfigPath(t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o750))
	require.NoError(t, os.WriteFile(cfgPath, []byte(config), 0o600))
	loader, err := bqconfig.NewLoader(cfgPath)
	require.NoError(t, err)

	opts := []Option{WithCLIOnlyRules(), WithConfigLoader(loader), WithResolve(bqconfig.ResolveModeFalse)}
	if store != nil {
		opts = append(opts, WithResolve(bqconfig.ResolveModeTrue), WithStore(store))
	}

	l, err := New(opts...)
	require.NoError(t, err)

	return l
}

func newPrefilterStore(t *testing.T) *catalog.Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.SchemaDirs = []string{filepath.Join("testdata", "schemas")}
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	return store
}

// TestPrefiltersKeepFindings lints every fixture and documentation input
// with all rules on, with and without resolution, once with the rules'
// pre-filters and once with none, and requires identical diagnostics: a
// pre-filter may only skip statements where its rule reports nothing.
func TestPrefiltersKeepFindings(t *testing.T) {
	t.Parallel()

	inputs := prefilterInputs(t)
	byConfig := map[string][]prefilterInput{}
	for _, in := range inputs {
		byConfig[in.config] = append(byConfig[in.config], in)
	}

	unfiltered := unfilteredRegistry()
	store := newPrefilterStore(t)
	total := 0
	for caseConfig, group := range byConfig {
		config := allRulesConfig(t, caseConfig)
		for _, s := range []*catalog.Store{nil, store} {
			filtered := newPrefilterLinter(t, config, s)
			plain := newPrefilterLinter(t, config, s)
			plain.registry = unfiltered

			for _, in := range group {
				opts := CheckOptions{Filename: in.filename}
				want, err := plain.Check(t.Context(), in.sql, opts)
				require.NoError(t, err, in.name)
				got, err := filtered.Check(t.Context(), in.sql, opts)
				require.NoError(t, err, in.name)
				assert.Equal(t, want, got, "%s (resolve=%t): pre-filters changed the findings", in.name, s != nil)
				total += len(want)
			}
		}
	}

	assert.Greater(t, total, 2000, "the inputs must exercise the rules")
}

// TestPrefilterBoundaries lints, for each rule given a pre-filter, an input
// that holds only the facts the pre-filter requires, and a control without
// them. The rule must report on the first; on the control the pre-filter
// must skip the rule.
func TestPrefilterBoundaries(t *testing.T) {
	t.Parallel()

	cases := []struct {
		code    string
		why     string
		sql     string
		control string
	}{
		{
			code:    "RF02",
			why:     "a comma join has no JOIN keyword but parses as Join(COMMA)",
			sql:     "SELECT a FROM t1 AS x, t2 AS y;\n",
			control: "SELECT a FROM t1 AS x;\n",
		},
		{
			code:    "RF02",
			why:     "a pipe JOIN stage holds a Join node",
			sql:     "FROM t1 AS x\n|> JOIN t2 AS y ON x.id = y.id\n|> SELECT a;\n",
			control: "FROM t1 AS x\n|> WHERE x.id > 0\n|> SELECT a;\n",
		},
		{
			code:    "BQP007",
			why:     "INFORMATION_SCHEMA inside a backtick-quoted path",
			sql:     "SELECT job_id FROM `region-us.INFORMATION_SCHEMA.JOBS`;\n",
			control: "SELECT job_id FROM `region-us.jobs_mirror.JOBS`;\n",
		},
		{
			code:    "BQP007",
			why:     "an escape sequence spells INFORMATION_SCHEMA once unescaped",
			sql:     "SELECT job_id FROM `region-us.INFORMATION\\x5fSCHEMA.JOBS`;\n",
			control: "SELECT job_id FROM region_us.INFORMATION_SCHEMATA.JOBS;\n",
		},
		{
			code:    "BQP021",
			why:     "a wildcard table name is backtick-quoted",
			sql:     "SELECT x FROM `proj.ds.events_*`;\n",
			control: "SELECT x * 2 FROM `proj.ds.events_2026`;\n",
		},
		{
			code:    "BQP021",
			why:     "an escape sequence spells '*' once unescaped",
			sql:     "SELECT x FROM `proj.ds.events_\\x2a`;\n",
			control: "SELECT x FROM `proj.ds.events`;\n",
		},
		{
			code:    "AL08",
			why:     "two columns of one SELECT list are separated by a comma",
			sql:     "SELECT a, a FROM t;\n",
			control: "SELECT a AS a FROM t;\n",
		},
		{
			code:    "ST06",
			why:     "two columns of one SELECT list are separated by a comma",
			sql:     "SELECT a + 1 AS b, c FROM t;\n",
			control: "SELECT a + 1 AS b FROM t;\n",
		},
		{
			code:    "BQC005",
			why:     "BEGIN and the DDL are separate statements of the script",
			sql:     "BEGIN TRANSACTION;\nCREATE TABLE ds.t (x INT64);\nCOMMIT TRANSACTION;\n",
			control: "CREATE TABLE ds.t (x INT64);\nCOMMIT TRANSACTION;\n",
		},
		{
			code: "BQM004",
			why:  "the scaled table and the CREATE MODEL are separate statements",
			sql: "CREATE TABLE ds.scaled AS SELECT ML.STANDARD_SCALER(x) OVER () AS x, y FROM ds.raw;\n" +
				"CREATE MODEL ds.m OPTIONS (model_type = 'linear_reg', input_label_cols = ['y']) AS SELECT x, y FROM ds.scaled;\n",
			control: "CREATE TABLE ds.scaled AS SELECT ML.STANDARD_SCALER(x) OVER () AS x, y FROM ds.raw;\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.code+"/"+tc.why, func(t *testing.T) {
			t.Parallel()

			l := newPrefilterLinter(t, "[lint]\nselect = [\""+tc.code+"\"]\n", nil)
			id, ok := lookupRuleID(tc.code)
			require.True(t, ok)

			admitted := func(sql string) bool {
				parsed, err := l.ParseInput(t.Context(), sql, CheckOptions{Filename: "boundary.sql"})
				require.NoError(t, err)
				in, err := l.AnalyzeParsed(t.Context(), parsed, parsed.eff.store)
				require.NoError(t, err)

				if l.registry.bindings[id].CheckScript != nil {
					mask, kinds := scriptTriggers(in.Statements)

					return l.registry.admits(id, mask, &kinds)
				}

				for _, st := range in.Statements {
					require.NotNil(t, st.FlatAST, "%q must parse", sql)
					if l.registry.bindings[id].CheckASTNode != nil {
						if l.registry.dispatcher.PruneStatement(RuleSet{}.With(id), st.FlatAST.TriggerMask, &st.FlatAST.KindPresent).Has(id) {
							return true
						}
					} else if l.registry.admits(id, st.FlatAST.TriggerMask, &st.FlatAST.KindPresent) {
						return true
					}
				}

				return false
			}

			diags, err := l.Check(t.Context(), tc.sql, CheckOptions{Filename: "boundary.sql"})
			require.NoError(t, err)
			assert.NotEmpty(t, filterCode(diags, tc.code), "%s must report: %s", tc.code, tc.why)
			assert.True(t, admitted(tc.sql), "the pre-filter must admit the input")
			assert.False(t, admitted(tc.control), "the pre-filter must skip the control")
		})
	}
}

func filterCode(diags []Diagnostic, code string) []Diagnostic {
	var out []Diagnostic
	for _, d := range diags {
		if d.Code == code {
			out = append(out, d)
		}
	}

	return out
}
