package linter_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/benchdata"
	"github.com/paulourio/bqlang/linter"
)

// monotonicityInput is one SQL source linted under resolve=false and
// resolve=true by the registry-wide TierHybrid monotonicity suite.
type monotonicityInput struct {
	name     string
	filename string
	sql      string
	corpus   bool // resolve against the e2e corpus schemas instead of linter/testdata/schemas
}

// diagLocation identifies one diagnostic by rule code and byte span.
type diagLocation struct {
	code       string
	start, end int
}

// knownMonotonicityViolations lists "<CODE>|<input name>" pairs with a known
// locations(resolved) ⊄ locations(ast) violation. Each entry must carry a
// reproduction and is skipped instead of failing the suite. Empty means every
// TierHybrid rule is monotone on every input.
var knownMonotonicityViolations = map[string]string{}

// TestTierHybridMonotonicityRegistryWide verifies the M3 exit-gate invariant
// locations(resolved) ⊆ locations(ast) for every implemented
// ResolutionUpgradable rule over every fixture input of every rule, the e2e
// bqlint corpus, and the shared benchmark inputs, with select = ["ALL"].
func TestTierHybridMonotonicityRegistryWide(t *testing.T) {
	t.Parallel()

	hybrid := hybridRuleCodes()
	require.NotEmpty(t, hybrid, "registry must contain implemented ResolutionUpgradable rules")

	fixtureStore := newFixtureCatalogStore(t)
	corpusStore := newCorpusCatalogStore(t, filepath.Join(corpusRoot(), "schemas"), false, "")

	astLinter := newMonotonicityLinter(t, nil, bqconfig.ResolveModeFalse)
	fixtureResolved := newMonotonicityLinter(t, fixtureStore, bqconfig.ResolveModeTrue)
	corpusResolved := newMonotonicityLinter(t, corpusStore, bqconfig.ResolveModeTrue)

	inputs := collectMonotonicityInputs(t)
	require.NotEmpty(t, inputs)

	// Null control: if neither catalog store resolves anything, resolve=true
	// degenerates to the AST pass and the subset check proves nothing.
	// Positive control: resolution must suppress some AST-tier findings,
	// otherwise the subset comparison never sees two different sets.
	var semanticDiags, suppressedByResolve atomic.Int64
	t.Cleanup(func() {
		if !t.Failed() {
			assert.Positive(t, semanticDiags.Load(), "resolve=true produced no ResolutionRequired diagnostics; catalog stores are not wired")
			assert.Positive(t, suppressedByResolve.Load(), "resolve=true never narrowed a TierHybrid finding; the subset check is vacuous")
		}
	})

	for _, in := range inputs {
		t.Run(in.name, func(t *testing.T) {
			t.Parallel()

			resolved := fixtureResolved
			if in.corpus {
				resolved = corpusResolved
			}

			checkOpts := linter.CheckOptions{Filename: in.filename}
			astDiags, err := astLinter.Check(t.Context(), in.sql, checkOpts)
			require.NoError(t, err)
			resDiags, err := resolved.Check(t.Context(), in.sql, checkOpts)
			require.NoError(t, err)

			countSemantic(resDiags, &semanticDiags)

			astLocs := diagLocations(astDiags)
			resLocs := diagLocations(resDiags)
			for _, code := range hybrid {
				suppressedByResolve.Add(int64(len(locationsMissingFrom(astDiags, resLocs, code))))

				extra := locationsMissingFrom(resDiags, astLocs, code)
				if len(extra) == 0 {
					continue
				}

				key := code + "|" + in.name
				if repro, known := knownMonotonicityViolations[key]; known {
					t.Logf("known TierHybrid monotonicity violation %s: %s", key, repro)

					continue
				}

				t.Errorf("TierHybrid monotonicity violated: rule %s on %s reports resolved-only locations %s\ninput (%s):\n%s",
					code, in.name, formatLocations(in.sql, extra), in.filename, in.sql)
			}
		})
	}
}

func hybridRuleCodes() []string {
	var codes []string
	for _, m := range linter.Rules() {
		if m.Implemented && m.ResolutionMode == linter.ResolutionUpgradable {
			codes = append(codes, m.Code)
		}
	}

	return codes
}

func newMonotonicityLinter(t *testing.T, store *catalog.Store, mode bqconfig.ResolveMode) *linter.Linter {
	t.Helper()

	opts := []linter.Option{
		linter.WithCLIOnlyRules(),
		linter.WithResolve(mode),
		linter.WithOverrides(&bqconfig.LintOverrides{Select: []string{"ALL"}, SelectDefined: true}),
	}
	if store != nil {
		opts = append(opts, linter.WithStore(store))
	}

	l, err := linter.New(opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	return l
}

func corpusRoot() string {
	return filepath.Join("..", "e2e", "testdata", "bqlint_corpus")
}

func collectMonotonicityInputs(t *testing.T) []monotonicityInput {
	t.Helper()

	var inputs []monotonicityInput

	fixtureFiles, err := filepath.Glob(filepath.Join("testdata", "rules", "*.toml"))
	require.NoError(t, err)
	slices.Sort(fixtureFiles)

	for _, path := range fixtureFiles {
		td := mustDecodeRuleFixtureFile(t, path)
		for idx, tc := range td.Cases {
			inputs = append(inputs, monotonicityInput{
				name:     fmt.Sprintf("fixture/%s/%02d_%s", td.Rule, idx, tc.Kind),
				filename: fixtureFilename(tc),
				sql:      tc.Input,
			})
		}
	}

	root := corpusRoot()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if d.IsDir() || !strings.HasSuffix(path, ".sql") {
			return nil
		}

		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}

		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}

		inputs = append(inputs, monotonicityInput{
			name:     "corpus/" + filepath.ToSlash(rel),
			filename: filepath.Base(path),
			sql:      string(data),
			corpus:   true,
		})

		return nil
	})
	require.NoError(t, err)

	for _, c := range benchdata.Cases() {
		inputs = append(inputs, monotonicityInput{
			name:     "benchdata/" + c.Name,
			filename: c.Filename,
			sql:      c.SQL,
		})
	}

	return inputs
}

func countSemantic(diags []linter.Diagnostic, counter *atomic.Int64) {
	for _, d := range diags {
		if m, ok := linter.LookupRule(d.Code); ok && m.ResolutionMode == linter.ResolutionRequired {
			counter.Add(1)
		}
	}
}

func diagLocations(diags []linter.Diagnostic) map[diagLocation]bool {
	out := make(map[diagLocation]bool, len(diags))
	for _, d := range diags {
		out[diagLocation{code: d.Code, start: d.Start, end: d.End}] = true
	}

	return out
}

// locationsMissingFrom returns the diagnostics of rule code in diags whose
// location is absent from locs.
func locationsMissingFrom(diags []linter.Diagnostic, locs map[diagLocation]bool, code string) []linter.Diagnostic {
	var extra []linter.Diagnostic
	for _, d := range diags {
		if d.Code == code && !locs[diagLocation{code: d.Code, start: d.Start, end: d.End}] {
			extra = append(extra, d)
		}
	}

	return extra
}

func formatLocations(src string, diags []linter.Diagnostic) string {
	parts := make([]string, 0, len(diags))
	for _, d := range diags {
		snippet := ""
		if d.Start >= 0 && d.End <= len(src) && d.Start <= d.End {
			snippet = src[d.Start:d.End]
		}

		parts = append(parts, fmt.Sprintf("[%d,%d) L%d:C%d %q (%s)",
			d.Start, d.End, d.Range.Start.Line+1, d.Range.Start.Character+1, snippet, d.Message))
	}

	return strings.Join(parts, "; ")
}
