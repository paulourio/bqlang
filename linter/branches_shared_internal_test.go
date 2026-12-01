package linter

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/benchdata"
	"github.com/paulourio/bqlang/internal/syntax"
)

// newAllRulesLinter returns a linter that runs every rule on files in dir.
func newAllRulesLinter(t *testing.T, dir string) *Linter {
	t.Helper()

	cfg := bqconfig.FolderConfigPath(dir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfg), 0o750))
	require.NoError(t, os.WriteFile(cfg, []byte("[lint]\nselect = [\"ALL\"]\n"), 0o600))

	loader, err := bqconfig.NewLoader(cfg)
	require.NoError(t, err)

	l, err := New(WithResolve(bqconfig.ResolveModeFalse), WithConfigLoader(loader))
	require.NoError(t, err)

	return l
}

// randomTemplate builds a Jinja template whose secondary branches both
// share projections and conflict: select items with if/elif/else blocks,
// nested blocks, and blocks that switch whole statements. Branch bodies
// hold expressions that fire rules, such as IFNULL for CV02, and stay valid
// SQL so that every branch is parsed and linted.
func randomTemplate(rng *rand.Rand) string {
	exprs := []string{"col_a", "IFNULL(col_b, 0)", "UPPER(col_c)", "count(*)", "1", "col_a + col_a", "ifnull(col_d, '')"}
	item := func() string { return exprs[rng.IntN(len(exprs))] }
	top := []string{"col_a", "IFNULL(col_b, 0) AS b", "col_a AS col_a", "UPPER(col_c) AS c"}

	var stmts []string
	for range 1 + rng.IntN(3) {
		var cols []string
		for i := range 2 + rng.IntN(5) {
			switch rng.IntN(4) {
			case 0:
				cols = append(cols, top[rng.IntN(len(top))])
			case 1:
				cols = append(cols, fmt.Sprintf("{%% if f%d %%}%s{%% else %%}%s{%% endif %%} AS x%d", i, item(), item(), i))
			case 2:
				cols = append(cols, fmt.Sprintf("{%% if f%d %%}%s{%% elif g%d %%}%s{%% else %%}%s{%% endif %%} AS y%d", i, item(), i, item(), item(), i))
			default:
				cols = append(cols, fmt.Sprintf("{%% if f%d %%}{%% if h%d %%}%s{%% else %%}%s{%% endif %%}{%% else %%}%s{%% endif %%} AS z%d", i, i, item(), item(), item(), i))
			}
		}

		stmt := "SELECT " + strings.Join(cols, ", ") + " FROM t"
		if rng.IntN(3) == 0 {
			stmt = "{% if mode %}" + stmt + "{% else %}select DISTINCT col_a FROM u{% endif %}"
		}

		stmts = append(stmts, stmt)
	}

	return strings.Join(stmts, ";\n") + ";\n"
}

// TestBranchRunSharingMatchesPerBranchRuns checks that linting a statement
// shared by several branches once gives the findings that linting it once
// per branch gives, on fixed and on random templates, and that the
// 30-branch template lints its one shared statement once.
func TestBranchRunSharingMatchesPerBranchRuns(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	shared := newAllRulesLinter(t, dir)
	perBranch := newAllRulesLinter(t, dir)
	perBranch.noBranchRunSharing = true

	check := func(l *Linter, src string) []Diagnostic {
		t.Helper()

		diags, err := l.Check(t.Context(), src, CheckOptions{Filename: filepath.Join(dir, "model.sql")})
		require.NoError(t, err)

		return diags
	}

	templates := []string{
		benchdata.JinjaHeavy(30),
		"SELECT {% if a %}col_x{% else %}IFNULL(col_b, 0){% endif %} AS p, {% if c %}col_y{% else %}IFNULL(col_d, 0){% endif %} AS q FROM t;\n",
		"SELECT {% if a %}col_a{% elif b %}IFNULL(col_b, 0){% else %}*{% endif %} AS x FROM t;\n",
		"{% if a %}SELECT * FROM t{% else %}select col_a, col_a FROM t{% endif %};\nSELECT {% if b %}1{% else %}IFNULL(x, 0){% endif %} AS y FROM u;\n",
	}

	rng := rand.New(rand.NewPCG(5, 6))
	for range 150 {
		templates = append(templates, randomTemplate(rng))
	}

	// sharedBodyFindings counts findings inside the body of a secondary
	// branch that shares its projection with an earlier branch: the
	// findings that sharing must pass on.
	sharedBodyFindings := 0

	for i, src := range templates {
		want := check(perBranch, src)
		require.Equal(t, want, check(shared, src), "template %d:\n%s", i, src)

		in, err := shared.ParseInput(t.Context(), src, CheckOptions{Filename: filepath.Join(dir, "model.sql")})
		require.NoError(t, err)

		seen := map[*syntax.OffsetMap]bool{}
		for _, br := range shared.preparedBranches(in.Prepared) {
			om := br.Projected.OffsetMap
			if seen[om] {
				for _, d := range want {
					if d.Start >= br.Branch.BodyStart && d.End <= br.Branch.BodyEnd {
						sharedBodyFindings++
					}
				}
			}

			seen[om] = true
		}
	}

	require.Greater(t, sharedBodyFindings, 50, "findings in branches that share a projection")

	before := shared.branchStatementRuns.Load()
	check(shared, benchdata.JinjaHeavy(30))
	require.Equal(t, uint64(1), shared.branchStatementRuns.Load()-before, "30 branches share one statement")

	before = perBranch.branchStatementRuns.Load()
	check(perBranch, benchdata.JinjaHeavy(30))
	require.Equal(t, uint64(30), perBranch.branchStatementRuns.Load()-before, "control: one run per branch")
}
