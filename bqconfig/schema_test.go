package bqconfig

import (
	"bytes"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

// decoderPaths lists every key path the strict decoder of config.toml
// accepts, read from the decoder's own types.
func decoderPaths() []string {
	var out []string

	for f := range reflect.TypeFor[rawFile]().Fields() {
		name := tomlName(f)
		if slices.Contains(legacyOnlyKeys, name) || slices.Contains(sections, name) || name == "ui" {
			continue
		}

		out = append(out, name)
	}

	for prefix, t := range map[string]reflect.Type{
		"format.": reflect.TypeFor[formatter.PrintOptions](),
		"lint.":   reflect.TypeFor[LintOptions](),
		"cost.":   reflect.TypeFor[rawCost](),
	} {
		for f := range t.Fields() {
			out = append(out, prefix+tomlName(f))
		}
	}

	out = append(out, "format.styles")
	slices.Sort(out)

	return out
}

func TestSchemaCoversTheDecoder(t *testing.T) {
	t.Parallel()

	var paths []string
	for _, s := range Schema() {
		paths = append(paths, s.Path)

		assert.NotEmpty(t, s.Title, s.Path)
		assert.NotEmpty(t, s.Description, s.Path)
		assert.NotEmpty(t, s.Kind, s.Path)
		assert.NotEmpty(t, s.Combine, s.Path)
	}

	slices.Sort(paths)
	assert.Equal(t, decoderPaths(), paths, "one entry per decoder key, and no other")
}

// sampleValues are valid values for the keys that have no default.
var sampleValues = map[string]any{
	"extends":               "..",
	"unset":                 []string{"labels.client"},
	"format.styles":         []map[string]any{{"name": "dbt", "include": "models/**/*.sql", "options": map[string]any{"indentation": 4}}},
	"lint.extend_select":    []string{"BQP"},
	"lint.ignore":           []string{"BQP001"},
	"lint.extend_ignore":    []string{"@fixable"},
	"lint.unfixable":        []string{"AL01"},
	"lint.exclude":          []string{"vendor/**"},
	"lint.extend_exclude":   []string{"*.tmp.sql"},
	"lint.cache_dir":        "/tmp/bqlint-cache",
	"lint.severity":         map[string]any{"BQP001": "error"},
	"lint.per_file_ignores": map[string]any{"legacy/*.sql": []string{"ALL"}},
	"lint.rules":            map[string]any{},
	"cost.warn_above":       "$5",
	"cost.max_bytes_billed": "50 GB",
	"labels":                map[string]any{"team": "growth", "analysis": "{folder}"},
	"billing_labels":        map[string]any{"acme-prod": map[string]any{"cost_center": "cc-1234"}},
}

func TestSchemaEntriesDecode(t *testing.T) {
	t.Parallel()

	for _, s := range Schema() {
		value, ok := sampleValues[s.Path]
		if s.Default != nil {
			value, ok = s.Default, true
		}

		require.True(t, ok, "%s has neither a default nor a sample value", s.Path)
		require.NoError(t, s.Validate(value), s.Path)

		for _, e := range s.Enum {
			var v any = e
			if b, isBool := map[string]bool{"true": true, "false": false}[e]; isBool && s.Kind == KindBoolOrEnum {
				require.NoError(t, s.Validate(b), "%s = %v as a boolean", s.Path, b)
			}

			require.NoError(t, s.Validate(v), "%s = %q", s.Path, e)
		}

		if len(s.Enum) > 0 {
			require.Error(t, s.Validate("NOT_A_VALUE"), "%s rejects a value outside its enum", s.Path)
		}

		if s.Min != nil {
			below := *s.Min - 1
			if s.Kind == KindInt {
				require.NoError(t, s.Validate(int64(*s.Min)), "%s at its minimum", s.Path)
				require.Error(t, s.Validate(int64(below)), "%s below its minimum", s.Path)
			} else {
				require.NoError(t, s.Validate(*s.Min), "%s at its minimum", s.Path)
				require.Error(t, s.Validate(below), "%s below its minimum", s.Path)
			}
		}

		if s.Max != nil {
			above := *s.Max + 1
			if s.Kind == KindInt {
				require.NoError(t, s.Validate(int64(*s.Max)), "%s at its maximum", s.Path)
				require.Error(t, s.Validate(int64(above)), "%s above its maximum", s.Path)
			} else {
				require.NoError(t, s.Validate(*s.Max), "%s at its maximum", s.Path)
				require.Error(t, s.Validate(above), "%s above its maximum", s.Path)
			}
		}
	}
}

// TestSchemaDefaultsAreTheDecoderDefaults writes every default into one
// file and decodes it: the result must equal the decoder's own defaults.
func TestSchemaDefaultsAreTheDecoderDefaults(t *testing.T) {
	t.Parallel()

	doc := map[string]map[string]any{}
	for _, s := range Schema() {
		section, key, ok := strings.Cut(s.Path, ".")
		if !ok || s.Default == nil || key == "styles" {
			continue
		}

		if doc[section] == nil {
			doc[section] = map[string]any{}
		}

		doc[section][key] = s.Default
	}

	var buf bytes.Buffer
	require.NoError(t, toml.NewEncoder(&buf).Encode(doc))

	cfg, err := parseFile(settingCheckPath, buf.Bytes())
	require.NoError(t, err)

	format, err := printOptionsFrom(cfg.format)
	require.NoError(t, err)
	assert.Equal(t, formatter.DefaultPrintOptions(), format)
	assert.Len(t, cfg.format, reflect.TypeFor[formatter.PrintOptions]().NumField(), "every [format] key has a default")

	want := DefaultLintOptions()
	want.CacheDir = cfg.lint.CacheDir // machine-dependent, so not in the schema
	assert.Equal(t, want, cfg.lint)

	lsp := DefaultLSPOptions()
	assert.Equal(t, lsp.CostDiagnosticSeverity, cfg.lsp.CostDiagnosticSeverity)
	assert.InDelta(t, lsp.CostPricePerTiBUSD, cfg.lsp.CostPricePerTiBUSD, 0)
	assert.Zero(t, cfg.lsp.CostWarningThresholdBytes, "no warn_above by default")
	assert.Zero(t, cfg.maxBytes, "no max_bytes_billed by default")
}

func TestSettingValidateMessages(t *testing.T) {
	t.Parallel()

	for path, tc := range map[string]struct {
		value any
		want  string
	}{
		"format.keyword_style":  {"SHOUT", `keyword_style="SHOUT": invalid print option`},
		"format.indentation":    {"two", "incompatible types"},
		"cost.max_bytes_billed": {"lots", `max_bytes_billed "lots": use a size such as "10 GB"`},
		"cost.warn_above":       {"$x", `use a size such as "1 TB" or dollars such as "$5"`},
		"lint.fail_on":          {"loud", `invalid severity "loud"`},
		"labels":                {map[string]any{"Team": "x"}, `label key "Team": must start with a lowercase letter`},
		"unset":                 {[]string{"format.nope"}, `unknown format option "nope"`},
	} {
		s, ok := SettingFor(path)
		require.True(t, ok, path)

		err := s.Validate(tc.value)
		require.Error(t, err, path)
		assert.Contains(t, err.Error(), tc.want, path)
		assert.NotContains(t, err.Error(), "bqlang-setting", "%s: the message leaves out the file name", path)
	}
}

func TestFormatBytesRoundTrips(t *testing.T) {
	t.Parallel()

	for n, want := range map[int64]string{
		50e9: "50 GB", 1 << 40: "1 TiB", 1536 << 30: "1536 GiB", 1000: "1 KB", 1024: "1 KiB", 7: "7 B",
	} {
		assert.Equal(t, want, FormatBytes(n))

		back, err := ParseBytes(want)
		require.NoError(t, err)
		assert.Equal(t, n, back)
	}
}
