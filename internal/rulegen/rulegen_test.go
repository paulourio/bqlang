package rulegen

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/linter"
)

const repoRoot = "../.."

func realInput(t *testing.T) Input {
	t.Helper()

	sources, err := readOptionSources(repoRoot)
	require.NoError(t, err)

	opts, err := ParseOptionCatalog(sources)
	require.NoError(t, err)

	return Input{Rules: linter.Rules(), Options: opts}
}

func findOption(t *testing.T, cat OptionCatalog, code, name string) Option {
	t.Helper()

	for _, o := range cat[code] {
		if o.Name == name {
			return o
		}
	}

	t.Fatalf("option %s.%s not parsed; got %+v", code, name, cat[code])

	return Option{}
}

// TestParseOptionCatalogReadsBqconfigSchemas checks each constraint shape the
// parser supports against the real bqconfig source.
func TestParseOptionCatalogReadsBqconfigSchemas(t *testing.T) {
	t.Parallel()

	cat := realInput(t).Options

	assert.Empty(t, cat["AL04"], "AL04 has no options")

	al01 := findOption(t, cat, "AL01", "aliasing") // shared local `al01Schema := schemaAliasing()`
	assert.Equal(t, []string{"explicit", "implicit"}, al01.Enum)
	assert.Equal(t, cat["AL01"], cat["AL02"])

	minLen := findOption(t, cat, "AL06", "min_alias_length") // `x, ok := m.Int(...)` then `ok && x < 1`
	assert.Equal(t, OptionInt, minLen.Type)
	require.NotNil(t, minLen.Minimum)
	assert.Equal(t, 1, *minLen.Minimum)

	scale := findOption(t, cat, "BQC014", "rate_scale") // range over a string-slice literal
	require.NotNil(t, scale.Minimum)
	assert.Equal(t, 0, *scale.Minimum)

	nodes := findOption(t, cat, "BQI006", "min_nodes") // schema in a separate bqconfig file
	require.NotNil(t, nodes.Minimum)
	assert.Equal(t, 2, *nodes.Minimum)

	regex := findOption(t, cat, "CV09", "blocked_regex")
	assert.True(t, regex.Regex)
	assert.Equal(t, OptionString, regex.Type)

	words := findOption(t, cat, "CV09", "blocked_words")
	assert.Equal(t, OptionStringArray, words.Type)
	assert.True(t, words.NonEmptyItems)

	pattern := findOption(t, cat, familyBQN, "dataset_pattern") // constraint in a called helper
	assert.True(t, pattern.Regex)
	assert.Len(t, cat[familyBQN], 6)

	force := findOption(t, cat, "RF01", "force_enable")
	assert.Equal(t, OptionBool, force.Type)
}

func TestRenderIsDeterministic(t *testing.T) {
	t.Parallel()

	in := realInput(t)

	a, err := Render(in)
	require.NoError(t, err)
	b, err := Render(in)
	require.NoError(t, err)
	assert.Equal(t, a, b)
}

// TestRenderMarksImplementationStatus forces a rule to unimplemented so the
// check does not depend on which registry rules are currently pending.
func TestRenderMarksImplementationStatus(t *testing.T) {
	t.Parallel()

	in := realInput(t)
	in.Rules = slices.Clone(in.Rules)
	in.Rules[0].Implemented = false
	in.Rules[1].Implemented = true
	pending, done := in.Rules[0], in.Rules[1]

	files, err := Render(in)
	require.NoError(t, err)

	assert.Contains(t, string(files[rulePagePath(pending.Code)]), notImplementedNote)
	assert.NotContains(t, string(files[rulePagePath(done.Code)]), notImplementedNote)

	index := string(files[path.Join(RulesDocDir, indexName)])
	assert.Contains(t, index, "[`"+pending.Code+"`]")
	assert.Regexp(t, "(?m)^\\| \\[`"+pending.Code+"`\\].*\\*\\*Not implemented\\*\\* \\|$", index)
	assert.Regexp(t, "(?m)^\\| \\[`"+done.Code+"`\\].*\\| Implemented \\|$", index)

	var schema map[string]any
	require.NoError(t, json.Unmarshal(files[SchemaPath], &schema))
	defs := schema["definitions"].(map[string]any)
	desc := defs[optionsDefName(pending.Code)].(map[string]any)["description"].(string)
	assert.Contains(t, desc, "Not implemented")
}

// TestRulePagesMatchDocURL ties the generated page names to the DocURL that
// SARIF helpUri and LSP codeDescription publish.
func TestRulePagesMatchDocURL(t *testing.T) {
	t.Parallel()

	for _, m := range linter.Rules() {
		assert.Equal(t, path.Base(m.DocURL)+".md", path.Base(rulePagePath(m.Code)), m.Code)
	}
}

func TestRenderSchemaCoversRegistrySelectors(t *testing.T) {
	t.Parallel()

	in := realInput(t)
	files, err := Render(in)
	require.NoError(t, err)

	var schema struct {
		Definitions struct {
			RuleSelector struct {
				AnyOf []struct {
					Enum []string `json:"enum"`
				} `json:"anyOf"`
			} `json:"ruleSelector"`
			SeveritySelector struct {
				AnyOf []struct {
					Enum []string `json:"enum"`
				} `json:"anyOf"`
			} `json:"severitySelector"`
			Rules struct {
				Properties map[string]any `json:"properties"`
			} `json:"rules"`
		} `json:"definitions"`
	}
	require.NoError(t, json.Unmarshal(files[SchemaPath], &schema))

	enum := schema.Definitions.RuleSelector.AnyOf[0].Enum
	for _, m := range in.Rules {
		for _, sel := range selectorSpellings(m) {
			assert.Contains(t, enum, sel)
			assert.Contains(t, schema.Definitions.Rules.Properties, sel)
		}
	}

	assert.Contains(t, enum, "DEFAULT")
	assert.Contains(t, enum, "BQP")

	// Rule sets are selectors in lists but not [lint.severity] keys.
	sevEnum := schema.Definitions.SeveritySelector.AnyOf[0].Enum
	for _, p := range bqconfig.RulePresets() {
		assert.Contains(t, enum, p.Name())
		assert.NotContains(t, sevEnum, p.Name())
	}

	assert.NotContains(t, sevEnum, "DEFAULT")
	assert.Contains(t, sevEnum, "ALL")
}

// TestRenderIndexListsRuleSets checks the rule set table against the
// registry, so its counts cannot drift from selector matching.
func TestRenderIndexListsRuleSets(t *testing.T) {
	t.Parallel()

	in := realInput(t)
	files, err := Render(in)
	require.NoError(t, err)

	index := string(files[path.Join(RulesDocDir, indexName)])
	for _, p := range bqconfig.RulePresets() {
		set, ok := linter.ResolveSelector(p.Name())
		require.True(t, ok)
		assert.Contains(t, index, fmt.Sprintf("| `%s` | %d | %s |\n", p.Name(), set.Count(), p.Summary()))
	}

	cv04 := string(files[rulePagePath("CV04")])
	assert.Contains(t, cv04, "| Rule sets | `@default`, `@all`, `@ast-only`, `@no-catalog`, `@fixable`, `@safe-fix` |\n")
}

func TestRenderRejectsRegistryOptionDrift(t *testing.T) {
	t.Parallel()

	in := realInput(t)

	missing := Input{Rules: in.Rules, Options: OptionCatalog{}}
	_, err := Render(missing)
	require.ErrorContains(t, err, "has no bqconfig option schema entry")

	extra := Input{Rules: in.Rules, Options: OptionCatalog{"ZZ01": nil}}
	maps.Copy(extra.Options, in.Options)

	_, err = Render(extra)
	require.ErrorContains(t, err, "names no registry rule")
}

func TestWriteAndStale(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	files := Files{
		path.Join(RulesDocDir, indexName): []byte("index\n"),
		SchemaPath:                        []byte("{}\n"),
	}

	stale, err := Stale(root, files)
	require.NoError(t, err)
	assert.Len(t, stale, 2)

	orphan := filepath.Join(root, filepath.FromSlash(RulesDocDir), "zz99.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(orphan), 0o750))
	require.NoError(t, os.WriteFile(orphan, []byte("old\n"), 0o600))

	require.NoError(t, Write(root, files))
	_, err = os.Stat(orphan)
	require.ErrorIs(t, err, os.ErrNotExist, "Write must remove pages for rules that no longer exist")

	// Generated files must use umask-respecting 0o644 permissions rather than 0o600.
	probePath := filepath.Join(root, "probe-0644")
	require.NoError(t, os.WriteFile(probePath, []byte("x"), 0o644))
	probeInfo, err := os.Stat(probePath)
	require.NoError(t, err)
	schemaInfo, err := os.Stat(filepath.Join(root, filepath.FromSlash(SchemaPath)))
	require.NoError(t, err)
	assert.Equal(t, probeInfo.Mode().Perm(), schemaInfo.Mode().Perm())

	stale, err = Stale(root, files)
	require.NoError(t, err)
	assert.Empty(t, stale)

	require.NoError(t, os.WriteFile(filepath.Join(root, filepath.FromSlash(SchemaPath)), []byte("{\"x\":1}\n"), 0o600))
	stale, err = Stale(root, files)
	require.NoError(t, err)
	assert.Equal(t, []string{SchemaPath + " (differs)"}, stale)

	require.NoError(t, os.WriteFile(orphan, []byte("old\n"), 0o600))
	stale, err = Stale(root, files)
	require.NoError(t, err)
	assert.Contains(t, stale, path.Join(RulesDocDir, "zz99.md")+" (not generated)")
	assert.True(t, strings.HasSuffix(stale[0], "(differs)"))
}

func TestCaseInsensitiveEscapesRegexMeta(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "[Aa][Ll]01", caseInsensitive("AL01"))
	assert.Equal(t, "@[Aa][Ss][Tt]-[Oo][Nn][Ll][Yy]", caseInsensitive("@ast-only"))

	meta := `a.b+c*d?e(f)[g]{h}^i$j|k\l`
	pat := caseInsensitive(meta)
	re, err := regexp.Compile("^" + pat + "$")
	require.NoError(t, err, "pattern %q must compile", pat)

	assert.True(t, re.MatchString(meta))
	assert.True(t, re.MatchString(strings.ToUpper(meta)))
	assert.False(t, re.MatchString(`aXb+c*d?e(f)[g]{h}^i$j|k\l`), "dot must be escaped and not match arbitrary runes")
}
