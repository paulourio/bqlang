package analysis_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestInlineUniquePrefixAndUnreferencedCTE checks ghost text for the one
// completion item a typed word can only become, and for the one CTE the
// final query has not read yet, each with the controls that rule it out.
func TestInlineUniquePrefixAndUnreferencedCTE(t *testing.T) {
	eng := newBoilerplateEngine(t)

	for _, tc := range []struct {
		name, doc string
		want      []string
	}{
		{"unique column", "SELECT id FROM orders WHERE custo|", []string{"mer_id"}},
		{"unique function", "SELECT APPROX_COUNT_DI|", []string{"STINCT"}},
		{"lower-case typing follows its case", "SELECT approx_count_di|", []string{"stinct"}},
		{"mixed-case typing cannot be completed by inserting", "SELECT Approx_Count_Di|", nil},
		{"several candidates", "SELECT APPROX_|", nil},
		{"one letter", "SELECT id FROM orders WHERE c|", nil},
		{"already the whole word", "SELECT id FROM orders WHERE amount|", nil},
		{"table paths are not listed inline", "SELECT * FROM staging_ord|", nil},

		{"the one unreferenced CTE", "WITH a AS (SELECT 1 AS x), b AS (SELECT x FROM a)\nSELECT * FROM |", []string{"b"}},
		{"two unreferenced CTEs", "WITH a AS (SELECT 1 AS x), b AS (SELECT 2 AS y)\nSELECT * FROM |", nil},
		{"every CTE referenced", "WITH a AS (SELECT 1 AS x)\nSELECT (SELECT x FROM a) AS v FROM |", nil},
	} {
		got := inlineAt(t, eng, nil, tc.doc)
		if tc.want == nil {
			assert.Empty(t, got, tc.name)

			continue
		}

		assert.Equal(t, tc.want, got, tc.name)
	}
}
