package lintcli

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/linter"
)

const sampleSQLFluff = `# project lint settings
[sqlfluff]
dialect = bigquery
templater = jinja
Rules = AL01, aliasing.length,
    L010, CV04, structure,
    references.from, LT05
exclude_rules = ST06, AL07
warnings = RF01
max_line_length = 120
processes = 4

[sqlfluff:rules]
allow_scalar = False
tab_space_size = 4

[sqlfluff:rules:aliasing.length]
min_alias_length = 3
max_alias_length = None

[sqlfluff:rules:L011]
aliasing: implicit

[sqlfluff:rules:convention.count_rows]
prefer_count_1 = True

[sqlfluff:rules:references.keywords]
unquoted_identifiers_policy = table_aliases

[sqlfluff:rules:capitalisation.keywords]
capitalisation_policy = upper

[sqlfluff:indentation]
indented_joins = False
`

func TestParseSQLFluffINI(t *testing.T) {
	t.Parallel()

	cfg, err := parseSQLFluffINI(sampleSQLFluff)
	require.NoError(t, err)

	assert.Equal(t, "AL01, aliasing.length,\nL010, CV04, structure,\nreferences.from, LT05", cfg["sqlfluff"]["rules"])
	assert.Equal(t, "implicit", cfg["sqlfluff:rules:L011"]["aliasing"])
	assert.Equal(t, "None", cfg["sqlfluff:rules:aliasing.length"]["max_alias_length"])

	_, err = parseSQLFluffINI("rules = AL01\n")
	require.Error(t, err)
}

func TestParseSQLFluffPyproject(t *testing.T) {
	t.Parallel()

	cfg, ok, err := parseSQLFluffPyproject(`
[project]
name = "x"

[tool.sqlfluff.core]
dialect = "bigquery"
rules = ["AL01", "AL06"]
exclude_rules = "ST06"

[tool.sqlfluff.rules]
allow_scalar = false

[tool.sqlfluff.rules.aliasing.length]
min_alias_length = 3

[tool.sqlfluff.layout.type.comma]
line_position = "leading"
`)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "AL01,AL06", cfg["sqlfluff"]["rules"])
	assert.Equal(t, "ST06", cfg["sqlfluff"]["exclude_rules"])
	assert.Equal(t, "False", cfg["sqlfluff:rules"]["allow_scalar"])
	assert.Equal(t, "3", cfg["sqlfluff:rules:aliasing.length"]["min_alias_length"])
	assert.Equal(t, "leading", cfg["sqlfluff:layout:type:comma"]["line_position"])

	_, ok, err = parseSQLFluffPyproject("[project]\nname = \"x\"\n")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestTranslateSQLFluffRendersLintBlock(t *testing.T) {
	t.Parallel()

	cfg, err := parseSQLFluffINI(sampleSQLFluff)
	require.NoError(t, err)

	m := translateSQLFluff(cfg)

	// Explicit selection keeps bqlint DEFAULT for BigQuery-native rules and
	// only adjusts SQLFluff-compatible ones.
	// The structure group pulls in opt-in ST05/ST07/ST09; ST06 is excluded.
	assert.Equal(t, []string{"AL01", "AL06", "ST05", "ST07", "ST09"}, m.ExtendSelect)
	assert.Contains(t, m.Ignore, "AL04", "default-on rule outside the explicit list is ignored")
	assert.Contains(t, m.Ignore, "JJ01")
	assert.NotContains(t, m.Ignore, "ST06", "opt-in rule excluded twice is a no-op")
	assert.NotContains(t, m.Ignore, "CV04")
	assert.NotContains(t, m.Ignore, "RF01")
	assert.NotContains(t, m.Ignore, "ST01", "structure group selects ST01")
	for _, code := range m.Ignore {
		meta, ok := linter.LookupRule(code)
		require.True(t, ok, code)
		assert.True(t, meta.DefaultEnabled, code)
	}

	assert.Equal(t, map[string]string{"RF01": "info"}, m.Severity)
	assert.Equal(t, map[string]map[string]any{
		"AL01": {"aliasing": "implicit"},
		"AL03": {"allow_scalar": false},
		"AL06": {"min_alias_length": 3},
		"CV04": {"prefer_count_1": true},
		// ST05 is selected through the structure group; CV01 is not.
		"ST05": {"forbid_subquery_in": "join"},
	}, m.RuleOptions)

	warnings := strings.Join(m.Warnings, "\n")
	assert.Contains(t, warnings, "processes")
	assert.Contains(t, warnings, `unquoted_identifiers_policy = "table_aliases"`)
	assert.NotContains(t, warnings, "capitalisation", "delegated sections become notes, not warnings")

	out := renderLintTOML(m, []string{".sqlfluff"})
	assert.Contains(t, out, "# Layout, capitalisation, and quoting rules are enforced by bqfmt, not bqlint: CP01, LT05.")
	assert.Contains(t, out, "# Not applicable to BigQuery and dropped: AL07.")
	assert.Contains(t, out, "max_line_length = 120 is a bqfmt concern (soft_max_cols).")
	assert.Contains(t, out, "[lint]\nselect = [\"DEFAULT\"]\nextend_select = [\"AL01\", \"AL06\", \"ST05\", \"ST07\", \"ST09\"]\nignore = [")
	assert.Contains(t, out, "[lint.severity]\nRF01 = \"info\"\n")
	assert.Contains(t, out, "[lint.rules.al06]\nmin_alias_length = 3\n")
	assert.Contains(t, out, "[lint.rules.al01]\naliasing = \"implicit\"\n")

	assertLoadsAsBQLangConfig(t, out)
}

func TestTranslateSQLFluffDefaultsAndUnknowns(t *testing.T) {
	t.Parallel()

	m := translateSQLFluff(sqlfluffConfig{
		"sqlfluff":                                   {"rules": "all", "exclude_rules": "AM09, nope", "dialect": "snowflake"},
		"sqlfluff:rules:L1":                          {"x": "1"},
		"sqlfluff:custom":                            {"y": "2"},
		"sqlfluff:rules:aliasing.length":             {"min_alias_length": "2"},
		"sqlfluff:rules:convention.last_select_star": {"force_enable": "False"},
	})

	// "all" keeps bqlint DEFAULT, enabling only opt-in rules the config tunes.
	assert.Equal(t, []string{"AL06"}, m.ExtendSelect)
	assert.Contains(t, strings.Join(m.Notes, "\n"), "opt-in and stay off: AL01, AL02")
	assert.Equal(t, []string{"AM09"}, m.Ignore)
	warnings := strings.Join(m.Warnings, "\n")
	assert.Contains(t, warnings, `unknown rule reference "nope"`)
	assert.Contains(t, warnings, "snowflake")
	assert.Contains(t, warnings, "[sqlfluff:rules:L1]")
	assert.Contains(t, warnings, "[sqlfluff:custom]")
}

// TestSQLFluffOptionTableMatchesBQConfig renders every translatable option
// and loads the result through bqconfig, the canonical [lint.rules.*]
// schema, so the mapping cannot drift from what bqlint accepts.
func TestSQLFluffOptionTableMatchesBQConfig(t *testing.T) {
	t.Parallel()

	m := lintMigration{RuleOptions: make(map[string]map[string]any)}
	for _, code := range slices.Sorted(maps.Keys(sqlfluffRuleOptions)) {
		_, ok := linter.LookupRule(code)
		require.True(t, ok, code)
		assert.Equal(t, dispIncluded, classifySQLFluffCode(code), code)

		m.RuleOptions[code] = make(map[string]any)
		for key, spec := range sqlfluffRuleOptions[code] {
			raw := map[optKind]string{optBool: "True", optInt: "3", optString: "x", optList: "a,b"}[spec.kind]
			if len(spec.allowed) > 0 {
				raw = spec.allowed[len(spec.allowed)-1]
			}

			val, err := convertSQLFluffValue(spec, raw)
			require.NoError(t, err, "%s.%s", code, key)
			m.RuleOptions[code][key] = val
		}
	}

	for key, code := range sqlfluffSharedRuleOptions {
		assert.Contains(t, sqlfluffRuleOptions[code], key)
	}

	assertLoadsAsBQLangConfig(t, renderLintTOML(m, []string{"test"}))
}

func TestMigrateSQLFluffCLI(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".sqlfluff"), []byte(sampleSQLFluff), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte(
		"[tool.sqlfluff.rules.aliasing.length]\nmin_alias_length = 5\n"), 0o600))

	code, stdout, stderr := runBQLint(t, "migrate-sqlfluff", dir)
	assert.Equal(t, 0, code, stderr)
	assert.Contains(t, stdout, "min_alias_length = 5", "pyproject.toml overrides .sqlfluff")
	assert.Contains(t, stderr, "warning: ignoring [sqlfluff] processes")
	assertLoadsAsBQLangConfig(t, stdout)

	code, _, stderr = runBQLint(t, "migrate-sqlfluff", filepath.Join(dir, "missing"))
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "missing")

	code, _, _ = runBQLint(t, "migrate-sqlfluff")
	assert.Equal(t, 2, code)
}

// TestTranslateSQLFluffPinsDivergentDefaults keeps migrated CV01 and ST05
// on SQLFluff semantics: bqlint defaults to c_style and both, SQLFluff to
// consistent and join.
func TestTranslateSQLFluffPinsDivergentDefaults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		cfg        sqlfluffConfig
		want       map[string]map[string]any
		wantRender []string
	}{
		{
			name: "implicit all pins both",
			cfg:  sqlfluffConfig{"sqlfluff": {"dialect": "bigquery"}},
			want: map[string]map[string]any{
				"CV01": {"preferred_not_equal_style": "consistent"},
				"ST05": {"forbid_subquery_in": "join"},
			},
			wantRender: []string{
				"[lint.rules.cv01]\npreferred_not_equal_style = \"consistent\"\n",
				"[lint.rules.st05]\nforbid_subquery_in = \"join\"\n",
				"# Pinned to SQLFluff defaults because bqlint defaults differ",
			},
		},
		{
			name: "explicit values are kept",
			cfg: sqlfluffConfig{
				"sqlfluff":                            {"rules": "CV01, ST05"},
				"sqlfluff:rules:convention.not_equal": {"preferred_not_equal_style": "ansi"},
				"sqlfluff:rules:structure.subquery":   {"forbid_subquery_in": "both"},
			},
			want: map[string]map[string]any{
				"CV01": {"preferred_not_equal_style": "ansi"},
				"ST05": {"forbid_subquery_in": "both"},
			},
		},
		{
			name: "excluded and unselected rules are not pinned",
			cfg: sqlfluffConfig{
				"sqlfluff": {"rules": "CV01, AL01", "exclude_rules": "CV01"},
			},
			want: map[string]map[string]any{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			m := translateSQLFluff(tc.cfg)
			got := make(map[string]map[string]any)
			for _, code := range []string{"CV01", "ST05"} {
				if opts, ok := m.RuleOptions[code]; ok {
					got[code] = opts
				}
			}

			assert.Equal(t, tc.want, got)

			out := renderLintTOML(m, []string{".sqlfluff"})
			assertLoadsAsBQLangConfig(t, out)
			for _, frag := range tc.wantRender {
				assert.Contains(t, out, frag)
			}
		})
	}
}

func assertLoadsAsBQLangConfig(t *testing.T, lintBlock string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), bqconfig.FileName)
	require.NoError(t, os.WriteFile(path, []byte(lintBlock), 0o600))

	loader, err := bqconfig.NewLoader(path)
	require.NoError(t, err)
	_, err = loader.ConfigFor(path, false)
	require.NoError(t, err, "rendered block must be valid .bqlang/config.toml:\n%s", lintBlock)
}
