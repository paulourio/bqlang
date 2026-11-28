package linter

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
