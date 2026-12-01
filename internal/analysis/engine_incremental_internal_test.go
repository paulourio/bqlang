package analysis

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

func TestSplitProjectedStatementsReusesTokensWithComments(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "line and block comments",
			src:  "-- header comment\nSELECT 1 /* inline */ AS a;\n# hash comment\nSELECT 'a--b' AS s;\n",
		},
		{
			name: "utf8 bom with comments",
			src:  syntax.UTF8BOM + "-- bom comment\nSELECT 1;\nSELECT 2;\n",
		},
		{
			name: "jinja template falls back cleanly",
			src:  "{% set x = 1 %}\nSELECT {{ x }} FROM t;\n",
		},
	}

	corpus := filepath.Join("..", "..", "e2e", "testdata", "bqlint_corpus")
	for _, sub := range []string{"anti_patterns", "compliant", "examples"} {
		files, err := filepath.Glob(filepath.Join(corpus, sub, "*.sql"))
		require.NoError(t, err)
		for _, f := range files {
			raw, readErr := os.ReadFile(f)
			require.NoError(t, readErr)
			cases = append(cases, struct {
				name string
				src  string
			}{name: filepath.Base(f), src: string(raw)})
		}
	}

	for _, tc := range cases {
		tokens, mask := syntax.ScanWithFlags(tc.src)
		proj := syntax.ProjectSQL(tc.src, tokens)
		got := splitProjectedStatements(proj.SQL, tc.src, tokens, mask)
		want := syntax.SplitStatements(proj.SQL, nil)
		assert.Equal(t, want, got, tc.name)
	}
}

func TestScriptRoutineWithFingerprintZeroAlloc(t *testing.T) {
	// Not parallel: testing.AllocsPerRun is cleaner without parallel noise.
	col := catalog.ColumnMeta{Name: "x", Type: "INT64"}
	ret := catalog.ColumnMeta{Type: "FLOAT64"}
	r := catalog.ScriptRoutine{
		Kind:    catalog.RoutineScalarFunction,
		Name:    []string{"proj", "ds", "scale_val"},
		Args:    []catalog.RoutineArg{{Name: "x", Type: &col}},
		Returns: &ret,
	}

	want := r.Fingerprint()
	cached := r.WithFingerprint()
	assert.Equal(t, want, cached.Fingerprint())

	allocs := testing.AllocsPerRun(50, func() {
		_ = cached.Fingerprint()
	})
	assert.Zero(t, allocs, "cached ScriptRoutine.Fingerprint must not allocate")
}
