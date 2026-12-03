package formatter_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

// TestIndentMarkersDoNotChangeOutput formats every corpus case, under the
// stress and structural option profiles, with an indent marker for every
// run of leading padding, and compares the result with Format, which keeps
// runs shorter than a marker as spaces. Any code that reads encoded text as
// if it were plain, such as a width that counts a marker's bytes instead of
// its spaces, changes the output here even where the golden tests' short
// runs never become markers.
func TestIndentMarkersDoNotChangeOutput(t *testing.T) {
	t.Parallel()

	cases := loadFormatCorpus(t)
	require.NotEmpty(t, cases)

	profiles := append(buildStressOptionProfiles(t), buildStructuralStressProfiles()...)

	// Narrow lines make line breaks depend on the width of text after a
	// nested block, which a marker counted as bytes would change.
	for _, cols := range []int{20, 28, 36, 52} {
		opts := formatter.DefaultPrintOptions()
		opts.SoftMaxColumns = cols
		profiles = append(profiles, optionProfile{name: fmt.Sprintf("columns_%d", cols), opts: opts})
	}

	narrow := profiles[len(profiles)-4:]

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Every case under the default options, the narrow widths,
			// and one other profile each.
			checked := append([]optionProfile{profiles[0], profiles[i%len(profiles)]}, narrow...)
			for _, prof := range checked {
				bqf := formatter.NewBigQueryFormatter(
					formatter.WithParserOptions(tc.parserOpts),
					formatter.WithPrintOptions(prof.opts),
				)
				assertSameWithMarkers(t, bqf, tc.input, prof.name)
			}
		})
	}
}

// TestIndentMarkersDoNotChangeDeepOutput makes the same comparison on the
// nested expressions of the scaling tests, whose padding grows with depth.
func TestIndentMarkersDoNotChangeDeepOutput(t *testing.T) {
	t.Parallel()

	gens := map[string]func(int) string{
		"searched case":         nestedSelect("CASE WHEN x = 1 THEN 1 ELSE ", "0", " END"),
		"searched case in then": nestedSelect("CASE WHEN x = 1 THEN ", "0", " ELSE 1 END"),
		"simple case":           nestedSelect("CASE x WHEN 1 THEN ", "0", " END"),
		"scalar subquery":       nestedSelect("(SELECT ", "1", ")"),
		"array literal":         nestedSelect("[1, ", "0", "]"),
		"parenthesized and/or":  nestedSelect("(a AND (b OR ", "c", "))"),
		"struct":                nestedSelect("STRUCT(1 AS a, ", "0", " AS b)"),
		"function call":         nestedSelect("f(1, ", "0", ")"),
	}
	for name, gen := range gens {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			bqf := formatter.NewBigQueryFormatter()
			for _, depth := range []int{1, 2, 7, 30} {
				assertSameWithMarkers(t, bqf, gen(depth), fmt.Sprintf("depth %d", depth))
			}
		})
	}
}

func assertSameWithMarkers(t *testing.T, bqf *formatter.SQLFormatter, input, label string) {
	t.Helper()

	want, wantErr := bqf.Format(input)

	for _, minRun := range []int{1, 2} {
		got, gotErr := formatter.FormatWithIndentMinRun(bqf, input, minRun)
		assert.Equal(t, fmt.Sprint(wantErr), fmt.Sprint(gotErr), "%s, minRun %d: error", label, minRun)
		assert.Equal(t, want, got, "%s, minRun %d: output", label, minRun)
	}
}

// TestIndentSentinelDoesNotCollideWithTab guards against regression of C1:
// horizontalTab uses tag "5", so indentMarkerTag must be distinct ("8") or
// literal "\t<4-hex>\x1f" inside strings/comments decodes as an indent run.
func TestIndentSentinelDoesNotCollideWithTab(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "string literal with tab hex and unit separator",
			in:   "SELECT '\t0020\x1f'\n",
			want: "SELECT '\t0020\x1f'\n",
		},
		{
			name: "nested expression with tab hex and unit separator",
			in:   "SELECT CASE WHEN x = 1 THEN '\t0020\x1f' ELSE '\t000a\x1f' END FROM t\n",
			want: "SELECT CASE\n         WHEN x = 1 THEN '\t0020\x1f'\n                    ELSE '\t000a\x1f'\n       END\n  FROM t\n",
		},
		{
			name: "comment with tab hex and unit separator",
			in:   "SELECT 1 -- \t0020\x1f\n",
			want: "SELECT 1  -- \t0020\x1f\n",
		},
	}

	bqf := formatter.NewBigQueryFormatter()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := bqf.Format(tc.in)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)

			got2, err := bqf.Format(got)
			require.NoError(t, err)
			assert.Equal(t, got, got2, "must be idempotent")

			assertSameWithMarkers(t, bqf, tc.in, tc.name)
		})
	}
}
