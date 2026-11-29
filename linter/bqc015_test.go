package linter_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/linter"
)

// TestBQC008AndBQC015SplitFloatComparisons checks that with both rules
// selected every float comparison is reported exactly once: BQC008 when its
// float type shows in the AST, BQC015 when only the catalog shows it, and
// neither for exempt shapes.
func TestBQC008AndBQC015SplitFloatComparisons(t *testing.T) {
	t.Parallel()

	store := newFixtureCatalogStore(t)
	l := newFixtureLinter(t, store, true, "[lint]\nselect = [\"BQC008\", \"BQC015\"]\n")

	cases := []struct {
		where string
		want  string // "" for no finding
	}{
		{"score = 0.1", "BQC008"},
		{"CAST(qty AS FLOAT64) = score", "BQC008"},
		{"score = 0.0", ""},
		{"score = 0", ""},
		{"qty = metric_id", ""},
		{"score = score * 2", "BQC015"},
		{"qty = score", "BQC015"},
	}

	for _, tc := range cases {
		t.Run(tc.where, func(t *testing.T) {
			t.Parallel()

			diags, err := l.Check(t.Context(), "SELECT metric_id FROM bqc_metrics WHERE "+tc.where+";\n", linter.CheckOptions{Filename: "q.sql"})
			require.NoError(t, err)

			var got []string
			for _, d := range diags {
				if d.Code == "BQC008" || d.Code == "BQC015" {
					got = append(got, d.Code)
				}
			}

			if tc.want == "" {
				assert.Empty(t, got)
			} else {
				assert.Equal(t, []string{tc.want}, got)
			}
		})
	}
}

// TestBQC015MessageSuggestsFixFromOperands checks the three message shapes:
// a filter with =, a filter with <>, and a JOIN condition.
func TestBQC015MessageSuggestsFixFromOperands(t *testing.T) {
	t.Parallel()

	store := newFixtureCatalogStore(t)
	l := newFixtureLinter(t, store, true, "[lint]\nselect = [\"BQC015\"]\n")

	cases := map[string]string{
		"SELECT a.metric_id FROM bqc_metrics AS a WHERE a.score = a.qty;\n":                            "a fix could look like ABS(a.score - a.qty) < 1e-8",
		"SELECT a.metric_id FROM bqc_metrics AS a WHERE a.score <> a.qty;\n":                           "a fix could look like ABS(a.score - a.qty) >= 1e-8",
		"SELECT a.metric_id FROM bqc_metrics AS a INNER JOIN bqc_metrics AS b ON a.score = b.score;\n": "join on ROUND(a.score, 6) = ROUND(b.score, 6) or NUMERIC keys",
	}

	for sql, want := range cases {
		diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "q.sql"})
		require.NoError(t, err)
		require.Len(t, diags, 1, sql)
		assert.Contains(t, diags[0].Message, want)
	}
}
