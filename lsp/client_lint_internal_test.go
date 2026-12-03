package lsp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestParseClientLintOptionsAcceptsLintKeys(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"camelCase":     `{"lint": {"select": ["@no-catalog"], "extendSelect": ["CV08"], "extendIgnore": ["CV04"], "severity": {"bqp001": "error"}}}`,
		"snake_case":    `{"lint": {"select": ["@no-catalog"], "extend_select": ["CV08"], "extend_ignore": ["CV04"], "severity": {"BQP001": "error"}}}`,
		"bqpls wrapper": `{"bqpls": {"defaultProject": "p", "lint": {"select": ["@no-catalog"], "extendSelect": ["CV08"], "extendIgnore": ["CV04"], "severity": {"BQP001": "error"}}}}`,
	}

	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			opts, def, err := parseClientLintOptions(json.RawMessage(raw))
			require.NoError(t, err)
			require.NotNil(t, opts)
			assert.True(t, def.Section && def.Select && def.ExtendSelect && def.ExtendIgnore && def.Severity)
			assert.False(t, def.Ignore || def.Enabled, "unset keys stay undefined so lower layers apply")
			assert.Equal(t, []string{"@no-catalog"}, opts.Select)
			assert.Equal(t, []string{"CV08"}, opts.ExtendSelect)
			assert.Equal(t, []string{"CV04"}, opts.ExtendIgnore)
			assert.Equal(t, map[string]bqconfig.Severity{"BQP001": bqconfig.SeverityError}, opts.Severity)
		})
	}
}

func TestParseClientLintOptionsWithoutLintObject(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{``, `null`, `{}`, `{"defaultProject": "p"}`, `{"lint": null}`, `{"bqpls": {"cacheDir": "x"}}`} {
		opts, def, err := parseClientLintOptions(json.RawMessage(raw))
		require.NoError(t, err, raw)
		assert.Nil(t, opts, raw)
		assert.False(t, def.Section, raw)
	}
}

func TestParseClientLintOptionsRejectsInvalidSettings(t *testing.T) {
	t.Parallel()

	cases := map[string]struct{ raw, want string }{
		"unknown key":          {`{"lint": {"selct": ["CV04"]}}`, "unknown field"},
		"unknown rule set":     {`{"lint": {"select": ["@recommended"]}}`, "unknown rule set"},
		"rule set as severity": {`{"lint": {"severity": {"@semantic": "error"}}}`, "rule sets are not severity keys"},
		"bad severity":         {`{"lint": {"severity": {"CV04": "loud"}}}`, "CV04"},
		"lint not an object":   {`{"lint": ["CV04"]}`, "must be a JSON object"},
		"empty selector":       {`{"lint": {"ignore": [" "]}}`, "ignore[0]"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, _, err := parseClientLintOptions(json.RawMessage(tc.raw))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestParseClientLintOptionsBounds crosses each bound with a control just
// under it; every entry is a valid selector, so only the bound can fail.
func TestParseClientLintOptionsBounds(t *testing.T) {
	t.Parallel()

	selectors := func(n int) string {
		return `["` + strings.Repeat(`CV04", "`, n-1) + `CV04"]`
	}

	_, _, err := parseClientLintOptions(json.RawMessage(`{"lint": {"select": ` + selectors(maxClientLintSelectors) + `}}`))
	require.NoError(t, err, "control at the limit")

	_, _, err = parseClientLintOptions(json.RawMessage(`{"lint": {"select": ` + selectors(maxClientLintSelectors+1) + `}}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("the limit is %d", maxClientLintSelectors))

	severity := func(n int) string {
		keys := make([]string, n)
		for i := range keys {
			keys[i] = fmt.Sprintf(`"R%d": "warning"`, i)
		}

		return `{` + strings.Join(keys, ", ") + `}`
	}

	_, _, err = parseClientLintOptions(json.RawMessage(`{"lint": {"severity": ` + severity(maxClientLintSeverityKeys) + `}}`))
	require.NoError(t, err, "control at the limit")

	_, _, err = parseClientLintOptions(json.RawMessage(`{"lint": {"severity": ` + severity(maxClientLintSeverityKeys+1) + `}}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("the limit is %d", maxClientLintSeverityKeys))

	nested := func(depth int) string {
		return strings.Repeat(`{"bqpls": `, depth) + `{"lint": {"select": ["CV04"]}}` + strings.Repeat(`}`, depth)
	}

	opts, _, err := parseClientLintOptions(json.RawMessage(nested(maxClientSettingsDepth)))
	require.NoError(t, err, "control at the limit")
	require.NotNil(t, opts)

	_, _, err = parseClientLintOptions(json.RawMessage(nested(maxClientSettingsDepth + 1)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("more than %d deep", maxClientSettingsDepth))

	// parseClientLSPOptions enforces the same 4-level wrapper depth limit for both bqpls and lsp.
	for _, wrapper := range []string{"bqpls", "lsp"} {
		nestedLSP := func(depth int) string {
			return strings.Repeat(`{"`+wrapper+`": `, depth) + `{"defaultProject": "my-proj"}` + strings.Repeat(`}`, depth)
		}

		lspOpts, lspDef, _, lspErr := parseClientLSPOptions(json.RawMessage(nestedLSP(maxClientSettingsDepth)), "")
		require.NoError(t, lspErr, "%s control at depth %d", wrapper, maxClientSettingsDepth)
		require.NotNil(t, lspOpts)
		assert.True(t, lspDef.DefaultProject)
		assert.Equal(t, "my-proj", lspOpts.DefaultProject)

		_, _, _, lspErr = parseClientLSPOptions(json.RawMessage(nestedLSP(maxClientSettingsDepth+1)), "")
		require.Error(t, lspErr, "%s over depth %d must fail", wrapper, maxClientSettingsDepth)
		assert.Contains(t, lspErr.Error(), fmt.Sprintf("more than %d deep", maxClientSettingsDepth))
	}
}
