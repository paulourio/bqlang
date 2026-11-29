package linter

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseRuleDocsRejectsMalformedFiles checks each rejection against a
// control that differs only in the defect, so only that check can fail it.
func TestParseRuleDocsRejectsMalformedFiles(t *testing.T) {
	t.Parallel()

	const valid = `
rationale = "Why."

[[examples]]
bad = "SELECT COUNT(1) AS n FROM t;"
good = "SELECT COUNT(*) AS n FROM t;"
`

	parse := func(name, body string) error {
		_, err := parseRuleDocs(fstest.MapFS{ruleDocDir + "/" + name: {Data: []byte(body)}})

		return err
	}

	require.NoError(t, parse("CV04.toml", valid), "control")

	cases := map[string]struct {
		name, body, want string
	}{
		"unknown rule":           {"ZZ99.toml", valid, `no registered rule "ZZ99"`},
		"unknown key":            {"CV04.toml", valid + "\n[[examples]]\nbad = \"x\"\ngood = \"y\"\nbadd = \"z\"\n", "unknown keys"},
		"missing rationale":      {"CV04.toml", "rationale = \" \"\n" + valid[len("\nrationale = \"Why.\"\n"):], "missing rationale"},
		"no examples":            {"CV04.toml", "rationale = \"Why.\"\n", "no examples"},
		"missing good":           {"CV04.toml", "rationale = \"Why.\"\n[[examples]]\nbad = \"x\"\n", "bad and good are both required"},
		"tables without resolve": {"CV04.toml", valid + "\n[[examples.tables]]\nname = \"p.d.t\"\njson = \"[]\"\n", "tables need resolve = true"},
		"bad table name":         {"CV04.toml", "rationale = \"Why.\"\n[[examples]]\nbad = \"x\"\ngood = \"y\"\nresolve = true\n[[examples.tables]]\nname = \"t\"\njson = \"[]\"\n", "must be project.dataset.table"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := parse(tc.name, tc.body)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestRuleDocsAreCopies guards the cached docs against callers that modify
// what RuleDocs or LookupRuleDoc return.
func TestRuleDocsAreCopies(t *testing.T) {
	t.Parallel()

	a, ok := LookupRuleDoc("BQC012")
	require.True(t, ok)
	require.NotEmpty(t, a.Examples[0].Tables)

	a.Examples[0].Bad = "changed"
	a.Examples[0].Tables[0].Ref.Table = "changed"

	b, ok := LookupRuleDoc("BQC012")
	require.True(t, ok)
	assert.NotEqual(t, "changed", b.Examples[0].Bad)
	assert.NotEqual(t, "changed", b.Examples[0].Tables[0].Ref.Table)
}
