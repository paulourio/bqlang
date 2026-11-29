package rulegen

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/linter"
)

// TestCheckExampleRejectsMisbehavingExamples starts from an example that
// passes and changes one field per case, so only the check under test can
// reject it.
func TestCheckExampleRejectsMisbehavingExamples(t *testing.T) {
	t.Parallel()

	cv04, ok := linter.LookupRule("CV04")
	require.True(t, ok)

	control := linter.RuleExample{Bad: "SELECT COUNT(1) AS n\n  FROM t\n", Good: "SELECT COUNT(*) AS n\n  FROM t\n"}

	got, err := checkExample(t.Context(), cv04, control)
	require.NoError(t, err, "control")
	assert.Equal(t, control.Good, got.Fixed, "the safe CV04 fix rewrites bad to good")
	assert.False(t, got.FixUnsafe)

	cases := map[string]struct {
		edit func(*linter.RuleExample)
		want string
	}{
		"rule misses bad":          {func(ex *linter.RuleExample) { ex.Bad = control.Good }, "the rule does not report bad"},
		"rule reports good":        {func(ex *linter.RuleExample) { ex.Good = control.Bad }, "the rule reports good"},
		"good does not parse":      {func(ex *linter.RuleExample) { ex.Good = "SELECT COUNT(*) FROM;\n" }, "good has syntax errors"},
		"bad not bqfmt output":     {func(ex *linter.RuleExample) { ex.Bad = "SELECT COUNT(1) AS n FROM t\n" }, "bad is not bqfmt output"},
		"good not bqfmt output":    {func(ex *linter.RuleExample) { ex.Good = "select COUNT(*) AS n\n  FROM t\n" }, "good is not bqfmt output"},
		"stale unformatted marker": {func(ex *linter.RuleExample) { ex.GoodUnformatted = true }, "good is bqfmt output, so drop good_unformatted"},
		"marker on parsing SQL":    {func(ex *linter.RuleExample) { ex.BadSyntaxError = true }, "bad parses, but bad_syntax_error is set"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ex := control
			tc.edit(&ex)

			_, err := checkExample(t.Context(), cv04, ex)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestCheckExampleLabelsUnsafeFixes uses AL05, whose fix is unsafe without
// resolution although the registry lists the rule as safe.
func TestCheckExampleLabelsUnsafeFixes(t *testing.T) {
	t.Parallel()

	al05, ok := linter.LookupRule("AL05")
	require.True(t, ok)
	require.Equal(t, linter.ApplicabilitySafe, al05.Fixability)

	got, err := checkExample(t.Context(), al05, linter.RuleExample{
		Bad:  "SELECT 1 AS c\n  FROM users AS u\n",
		Good: "SELECT 1 AS c\n  FROM users\n",
	})
	require.NoError(t, err)
	assert.Equal(t, "SELECT 1 AS c\n  FROM users\n", got.Fixed)
	assert.True(t, got.FixUnsafe)
}

// TestCheckRuleDocsRequiresImplementedRules fails a registry with an
// implemented rule that has no docs, and accepts the same rule once it is
// marked unimplemented.
func TestCheckRuleDocsRequiresImplementedRules(t *testing.T) {
	t.Parallel()

	m, ok := linter.LookupRule("CV04")
	require.True(t, ok)

	m.Code = "ZZ99"

	_, err := checkRuleDocs(t.Context(), []linter.RuleMeta{m})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ZZ99: no linter/ruledocs/ZZ99.toml")

	m.Implemented = false
	pages, err := checkRuleDocs(t.Context(), []linter.RuleMeta{m})
	require.NoError(t, err)
	assert.Empty(t, pages)
}

// TestCheckExampleExemptsLayoutWithMarker: AL01's implicit alias is what
// bqfmt rewrites, so that example passes only with bad_unformatted set.
func TestCheckExampleExemptsLayoutWithMarker(t *testing.T) {
	t.Parallel()

	al01, ok := linter.LookupRule("AL01")
	require.True(t, ok)

	ex := linter.RuleExample{Bad: "SELECT u.user_id\n  FROM users u\n", Good: "SELECT u.user_id\n  FROM users AS u\n"}

	_, err := checkExample(t.Context(), al01, ex)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad is not bqfmt output")

	ex.BadUnformatted = true
	_, err = checkExample(t.Context(), al01, ex)
	require.NoError(t, err)
}
