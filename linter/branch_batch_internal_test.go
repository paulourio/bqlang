package linter

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/jinjacorpus"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

// oracleParseSingleBranchLocked is the per-branch algorithm that
// parseBranchesLocked replaced: one ProjectBranch projection per branch and a
// parse of every statement overlapping the branch body.
func oracleParseSingleBranchLocked(
	src string,
	tokens []syntax.Token,
	br syntax.BranchSpan,
	parserOpts *googlesql.ParserOptions,
) (BranchSyntaxError, bool) {
	brProj := syntax.ProjectBranch(src, tokens, br)
	brSpans := syntax.SplitStatements(brProj.SQL, nil)
	shadowBodyStart := brProj.OffsetMap.OrigByteToShadow(br.BodyStart)
	shadowBodyEnd := brProj.OffsetMap.OrigByteToShadow(br.BodyEnd)

	for _, sp := range brSpans {
		if sp.End <= shadowBodyStart || sp.Start >= shadowBodyEnd {
			continue
		}

		stmtSQL := brProj.SQL[sp.Start:sp.End]
		if strings.TrimSpace(stmtSQL) == "" {
			continue
		}

		_, _, err := parseSingleStatementLocked(stmtSQL, parserOpts)
		if err == nil {
			continue
		}

		line, col, msg := parseGoogleSQLError(err)
		if line <= 0 || strings.Contains(msg, "__bqpls_expr_") {
			continue
		}

		localOff := syntax.NewLineIndex(stmtSQL).ByteOffsetFromGoogleSQL(line, col)
		if origOff, ok := brProj.OffsetMap.ShadowByteToOrig(sp.Start + localOff); ok &&
			origOff >= br.BodyStart && origOff < br.BodyEnd {
			return BranchSyntaxError{OrigOffset: origOff, Message: msg}, true
		}
	}

	return BranchSyntaxError{}, false
}

func newTestParserOptions(t *testing.T) *googlesql.ParserOptions {
	t.Helper()
	require.NoError(t, wasm.Init())
	opts, err := wasm.NewParserOptions()
	require.NoError(t, err)

	return opts
}

// fixtureJinjaCases returns every rule-fixture input that contains a Jinja
// block tag.
func fixtureJinjaCases(t *testing.T) []jinjacorpus.Case {
	t.Helper()

	paths, err := filepath.Glob(filepath.Join("testdata", "rules", "*.toml"))
	require.NoError(t, err)

	var out []jinjacorpus.Case
	for _, path := range paths {
		var fx struct {
			Cases []struct {
				Description string `toml:"description"`
				Input       string `toml:"input"`
			} `toml:"cases"`
		}
		_, err := toml.DecodeFile(path, &fx)
		require.NoError(t, err, path)
		for _, c := range fx.Cases {
			if strings.Contains(c.Input, "{%") {
				out = append(out, jinjacorpus.Case{Name: filepath.Base(path) + ": " + c.Description, SQL: c.Input})
			}
		}
	}
	require.NotEmpty(t, out)

	return out
}

type branchErrResult struct {
	err BranchSyntaxError
	ok  bool
}

type linterComparison struct {
	branches int
	masked   int
}

func compareLinterBranches(t *testing.T, parserOpts *googlesql.ParserOptions, c jinjacorpus.Case) linterComparison {
	t.Helper()

	tokens := syntax.Scan(c.SQL)
	branches := syntax.ProjectSQL(c.SQL, tokens).Branches

	var (
		got      []BranchSyntaxError
		resolved []syntax.BranchResolution[StmtArenaEntry]
		want     []branchErrResult
	)
	wasm.WithLock(func() {
		got, _ = parseBranchesLocked(c.SQL, tokens, branches, parserOpts, nil)
		resolved = syntax.ResolveBranches(c.SQL, tokens, branches, func(stmtSQL string) (StmtArenaEntry, bool) {
			_, _, err := parseSingleStatementLocked(stmtSQL, parserOpts)

			return StmtArenaEntry{ParseErr: err}, err == nil
		})
		for _, br := range branches {
			e, ok := oracleParseSingleBranchLocked(c.SQL, tokens, br, parserOpts)
			want = append(want, branchErrResult{err: e, ok: ok})
		}
	})

	var perBranch []BranchSyntaxError
	cmp := linterComparison{branches: len(branches)}
	for i, res := range resolved {
		e, ok := branchSyntaxError(res)
		if ok {
			perBranch = append(perBranch, e)
		}
		if (branchErrResult{err: e, ok: ok}) == want[i] {
			continue
		}
		require.False(t, res.Isolated, "%s branch %d: isolated resolution differs from oracle", c.Name, i)
		require.False(t, ok, "%s branch %d: batching may only mask errors, got %+v want %+v", c.Name, i, e, want[i])
		cmp.masked++
	}
	require.Equal(t, perBranch, got, c.Name)

	return cmp
}

func TestParseBranchesMatchesPerBranchOracle(t *testing.T) {
	parserOpts := newTestParserOptions(t)

	t.Run("curated and fixtures", func(t *testing.T) {
		cases := append(jinjacorpus.Curated(), fixtureJinjaCases(t)...)
		total := 0
		for _, c := range cases {
			got := compareLinterBranches(t, parserOpts, c)
			total += got.branches
			if c.Name == jinjacorpus.MaskedCombinationCase {
				assert.Equal(t, 1, got.masked, "the documented masking case must still diverge")

				continue
			}
			assert.Zero(t, got.masked, c.Name)
		}
		assert.Greater(t, total, 100)
	})

	t.Run("random", func(t *testing.T) {
		branches, masked := 0, 0
		for _, c := range jinjacorpus.Random(1, 150) {
			got := compareLinterBranches(t, parserOpts, c)
			branches += got.branches
			masked += got.masked
		}
		t.Logf("branches=%d masked=%d", branches, masked)
		require.NotZero(t, branches)
		assert.Less(t, float64(masked), 0.02*float64(branches))
	})
}

// brokenColumns returns a SELECT of n columns whose {% else %} branches all
// fail to parse on their own.
func brokenColumns(n int) string {
	var b strings.Builder
	b.WriteString("SELECT\n")
	for i := range n {
		if i > 0 {
			b.WriteString(",\n")
		}
		fmt.Fprintf(&b, "  {%% if p%d %%}x%d{%% else %%}x%d +*{%% endif %%} AS a%d", i, i, i, i)
	}
	b.WriteString("\nFROM t;\n")

	return b.String()
}

// Batched, the else of q leaves "1 +" before the else of r, so the parser
// fails inside r's body although r is valid on its own.
const neighbourErrorStatement = "SELECT {% if q %}y{% else %}1 +{% endif %} {% if r %}AS w{% else %}AS z{% endif %} FROM u;\n"

// pastBudgetCases exhaust BranchSplitBudget with one statement holding many
// failing branches, next to statements whose branches are left in batched
// projections once the budget is spent.
func pastBudgetCases() []jinjacorpus.Case {
	var pairs strings.Builder
	for i := range 40 {
		fmt.Fprintf(&pairs, "SELECT {%% if q%d %%}y{%% else %%}1 +{%% endif %%} {%% if r%d %%}AS w{%% else %%}AS z{%% endif %%} FROM u;\n", i, i)
	}

	cases := []jinjacorpus.Case{
		{Name: "neighbour_error_in_valid_body", SQL: brokenColumns(40) + neighbourErrorStatement},
		{Name: "neighbour_before_dense", SQL: neighbourErrorStatement + brokenColumns(100)},
		{Name: "dense_then_pairs", SQL: brokenColumns(70) + pairs.String()},
		{Name: "all_broken_heavy", SQL: jinjacorpus.Heavy(120, allIndices(120)...)},
	}
	for seed := range uint64(3) {
		var parts []string
		for _, c := range jinjacorpus.Random(seed+40, 12) {
			parts = append(parts, c.SQL)
		}
		cases = append(cases, jinjacorpus.Case{
			Name: fmt.Sprintf("dense_then_random_%d", seed),
			SQL:  brokenColumns(70) + strings.Join(parts, ";\n"),
		})
	}

	return cases
}

func allIndices(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}

	return out
}

// TestParseBranchesPastBudgetNeverAddsErrors checks with the real parser that
// once the split budget is spent, batched checking still reports only errors
// that per-branch checking reports.
func TestParseBranchesPastBudgetNeverAddsErrors(t *testing.T) {
	parserOpts := newTestParserOptions(t)

	for _, c := range pastBudgetCases() {
		t.Run(c.Name, func(t *testing.T) {
			tokens := syntax.Scan(c.SQL)
			branches := syntax.ProjectSQL(c.SQL, tokens).Branches
			require.Greater(t, len(branches), syntax.BranchSplitBudget/2)

			var got, want []BranchSyntaxError
			wasm.WithLock(func() {
				got, _ = parseBranchesLocked(c.SQL, tokens, branches, parserOpts, nil)
				for _, br := range branches {
					if e, ok := oracleParseSingleBranchLocked(c.SQL, tokens, br, parserOpts); ok {
						want = append(want, e)
					}
				}
			})

			for _, e := range got {
				line := strings.Count(c.SQL[:e.OrigOffset], "\n") + 1
				assert.Contains(t, want, e, "error at line %d is not reported by per-branch checking", line)
			}
			t.Logf("branches=%d per-branch errors=%d batched errors=%d", len(branches), len(want), len(got))
		})
	}
}

// TestParseBranchesBudgetFavoursSmallStatements checks that a statement with
// many failing branches cannot spend the split budget of a small statement
// whose failing branches need projections of their own.
func TestParseBranchesBudgetFavoursSmallStatements(t *testing.T) {
	parserOpts := newTestParserOptions(t)
	small := "SELECT {% if s %}y{% else %}y +*{% endif %} AS a, {% if u %}z{% else %}z +*{% endif %} AS b FROM u;\n"
	src := brokenColumns(100) + small
	smallStart := len(src) - len(small)

	tokens := syntax.Scan(src)
	branches := syntax.ProjectSQL(src, tokens).Branches
	var got []BranchSyntaxError
	wasm.WithLock(func() {
		got, _ = parseBranchesLocked(src, tokens, branches, parserOpts, nil)
	})

	var inSmall []int
	for _, e := range got {
		if e.OrigOffset >= smallStart {
			inSmall = append(inSmall, e.OrigOffset-smallStart)
		}
	}
	assert.Equal(t, []int{strings.Index(small, "*"), strings.LastIndex(small, "*")}, inSmall)
}

// TestBranchBudgetNoticeNamesTheLimit checks that a template whose failing
// branches exceed the split budget gets one info diagnostic naming the
// limit, and that a template the budget fully covers gets none.
func TestBranchBudgetNoticeNamesTheLimit(t *testing.T) {
	l, err := New()
	require.NoError(t, err)

	notices := func(src string) []Diagnostic {
		diags, err := l.Check(t.Context(), src, CheckOptions{})
		require.NoError(t, err)

		var out []Diagnostic
		for _, d := range diags {
			if d.Severity == bqconfig.SeverityInfo && strings.Contains(d.Message, "checked only in part") {
				out = append(out, d)
			}
		}

		return out
	}

	// 16 failing branches need at most 30 extra projections: every branch
	// is checked on its own and nothing is masked.
	assert.Empty(t, notices(brokenColumns(16)))

	got := notices(brokenColumns(100))
	require.Len(t, got, 1)
	assert.Equal(t, "syntax", got[0].Code)
	assert.Contains(t, got[0].Message, fmt.Sprintf("limit of %d extra parses", syntax.BranchSplitBudget))
	assert.Contains(t, got[0].Message, "of 100 Jinja branches")
}
