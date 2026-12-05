package syntax

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/jinjacorpus"
)

// fakeParse is a deterministic stand-in for the GoogleSQL parser. It returns
// the byte offset of the first error in stmt, or -1: an unmatched ')', two
// adjacent numbers, an operator followed by a keyword or closing token, and
// an unclosed '(' (reported at the end, like an unexpected end of input).
func fakeParse(stmt string) (int, bool) {
	toks := Scan(stmt)
	depth := 0
	var prev Token
	for _, tok := range toks {
		if tok.IsTrivia() {
			continue
		}
		text := strings.ToUpper(tok.Text(stmt))
		switch {
		case text == ")" && depth == 0:
			return int(tok.Start), false
		case text == ")":
			depth--
		case text == "(":
			depth++
		case prev.Kind == TokenNumber && tok.Kind == TokenNumber:
			return int(tok.Start), false
		case prev.Kind == TokenOperator && slices.Contains([]string{"AS", "FROM", "WHERE", ",", ")"}, text):
			return int(tok.Start), false
		}
		prev = tok
	}
	if depth > 0 || prev.Kind == TokenOperator {
		return len(stmt), false
	}

	return -1, true
}

var placeholderRe = regexp.MustCompile(`__bqpls_expr_\d+__`)

// normalizePlaceholders drops {{ expr }} placeholder numbers, which count the
// expressions projected before a statement and so differ between a batched
// projection and a branch's own.
func normalizePlaceholders(sql string) string {
	return placeholderRe.ReplaceAllString(sql, "__bqpls_expr__")
}

func projectedBody(proj ProjectedSQL, br BranchSpan) string {
	return proj.SQL[proj.OffsetMap.OrigByteToShadow(br.BodyStart):proj.OffsetMap.OrigByteToShadow(br.BodyEnd)]
}

type fakeBranchResult struct {
	errOrig int
	hasErr  bool
}

func firstFakeErrorInBody(om *OffsetMap, br BranchSpan, stmts []BranchStatement[int]) fakeBranchResult {
	for _, st := range stmts {
		if st.Result < 0 {
			continue
		}
		if orig, ok := om.ShadowByteToOrig(st.Span.Start + st.Result); ok && orig >= br.BodyStart && orig < br.BodyEnd {
			return fakeBranchResult{errOrig: orig, hasErr: true}
		}
	}

	return fakeBranchResult{}
}

// oracleBranchStatements is the per-branch algorithm ResolveBranches
// replaces: one ProjectBranch projection per branch, parsing every non-blank
// statement overlapping the branch body.
func oracleBranchStatements(src string, br BranchSpan) (ProjectedSQL, []BranchStatement[int]) {
	proj := ProjectBranch(src, nil, br)
	shadowBodyStart := proj.OffsetMap.OrigByteToShadow(br.BodyStart)
	shadowBodyEnd := proj.OffsetMap.OrigByteToShadow(br.BodyEnd)

	var out []BranchStatement[int]
	for _, sp := range SplitStatements(proj.SQL, nil) {
		if sp.End <= shadowBodyStart || sp.Start >= shadowBodyEnd {
			continue
		}
		stmtSQL := proj.SQL[sp.Start:sp.End]
		if strings.TrimSpace(stmtSQL) == "" {
			continue
		}
		off, _ := fakeParse(stmtSQL)
		out = append(out, BranchStatement[int]{Span: sp, SQL: stmtSQL, Result: off})
	}

	return proj, out
}

type branchComparison struct {
	branches  int
	isolated  int
	masked    int
	divergent []string
}

func compareWithOracle(t *testing.T, c jinjacorpus.Case) branchComparison {
	t.Helper()

	branches := ProjectSQL(c.SQL, nil).Branches
	resolved := ResolveBranches(c.SQL, nil, branches, fakeParse)
	require.Len(t, resolved, len(branches), c.Name)

	cmpRes := branchComparison{branches: len(branches)}
	for i, br := range branches {
		res := resolved[i]
		require.Equal(t, br, res.Branch, c.Name)

		oracleProj, oracleStmts := oracleBranchStatements(c.SQL, br)
		want := firstFakeErrorInBody(oracleProj.OffsetMap, br, oracleStmts)
		got := firstFakeErrorInBody(res.Projection.OffsetMap, br, res.Statements)

		if res.Isolated {
			cmpRes.isolated++
			require.Equal(t, oracleProj.SQL, res.Projection.SQL, "%s branch %d", c.Name, i)
			require.Equal(t, oracleStmts, res.Statements, "%s branch %d", c.Name, i)
		} else {
			oracleSQL := make(map[string]bool, len(oracleStmts))
			for _, st := range oracleStmts {
				oracleSQL[normalizePlaceholders(st.SQL)] = true
			}
			for _, st := range res.Statements {
				if st.Result >= 0 {
					require.True(t, oracleSQL[normalizePlaceholders(st.SQL)],
						"%s branch %d accepted a failing batched statement that is not its own: %q", c.Name, i, st.SQL)
				}
			}
			if len(res.Statements) > 0 {
				require.Equal(t, normalizePlaceholders(projectedBody(oracleProj, br)),
					normalizePlaceholders(projectedBody(*res.Projection, br)),
					"%s branch %d: batched body differs from its own projection", c.Name, i)
			}
		}

		if got != want {
			require.False(t, res.Isolated, "%s branch %d", c.Name, i)
			require.False(t, got.hasErr, "%s branch %d: batching may only mask errors", c.Name, i)
			cmpRes.masked++
			cmpRes.divergent = append(cmpRes.divergent, c.Name)
		}
	}

	return cmpRes
}

func TestResolveBranchesMatchesPerBranchOracleCurated(t *testing.T) {
	for _, c := range jinjacorpus.Curated() {
		t.Run(c.Name, func(t *testing.T) {
			got := compareWithOracle(t, c)
			require.NotZero(t, got.branches)
			if c.Name == jinjacorpus.MaskedCombinationCase {
				assert.Equal(t, 1, got.masked, "the documented masking case must still diverge")

				return
			}
			assert.Zero(t, got.masked)
		})
	}
}

func TestResolveBranchesMatchesPerBranchOracleRandom(t *testing.T) {
	var total branchComparison
	for seed := range uint64(4) {
		for _, c := range jinjacorpus.Random(seed, 500) {
			got := compareWithOracle(t, c)
			total.branches += got.branches
			total.isolated += got.isolated
			total.masked += got.masked
			total.divergent = append(total.divergent, got.divergent...)
		}
	}
	require.NotZero(t, total.branches)
	t.Logf("branches=%d isolated=%d masked=%d (%.2f%%) e.g. %v",
		total.branches, total.isolated, total.masked,
		100*float64(total.masked)/float64(total.branches), total.divergent[:min(3, len(total.divergent))])
	assert.Less(t, float64(total.masked), 0.02*float64(total.branches))
}

// The predicates below are the single-target projector logic that
// selectBranches replaced; a one-element selection must decide every block
// exactly as they did, which makes ProjectBranch output byte-identical.
func oracleShouldBlankPrimary(meta *jinjaBlockMeta, target BranchSpan) bool {
	if meta.blockStart == target.BlockStart {
		return true
	}
	for _, b := range meta.branches {
		if b.BodyStart <= target.TagStart && target.TagStart < b.BodyEnd {
			return true
		}
	}

	return false
}

func oracleShouldBlankSecondary(meta *jinjaBlockMeta, tagStart int, target BranchSpan) bool {
	if meta.blockStart == target.BlockStart {
		return tagStart != target.TagStart
	}
	for _, b := range meta.branches {
		if b.TagStart == tagStart && b.BodyStart <= target.TagStart && target.TagStart < b.BodyEnd {
			return false
		}
	}

	return true
}

func TestSelectBranchesSingleTargetMatchesOriginalPredicates(t *testing.T) {
	cases := jinjacorpus.Curated()
	cases = append(cases, jinjacorpus.Random(99, 300)...)
	for _, c := range cases {
		tokens := Scan(c.SQL)
		blocks := analyzeJinjaBlocks(c.SQL, tokens)

		var targets []BranchSpan
		for _, m := range blocks {
			targets = append(targets, m.branches...)
		}
		targets = append(targets, ProjectSQL(c.SQL, tokens).Branches...)

		for _, target := range targets {
			p := projector{blocks: blocks, selected: selectBranches(blocks, []BranchSpan{target})}
			for _, meta := range blocks {
				require.Equal(t, oracleShouldBlankPrimary(meta, target), p.shouldBlankPrimaryBranch(meta), c.Name)
				for _, b := range meta.branches {
					require.Equal(t, oracleShouldBlankSecondary(meta, b.TagStart, target),
						p.shouldBlankSecondaryBranch(meta, b.TagStart), c.Name)
				}
			}
		}
	}
}

func layersOf(src string) [][]int {
	tokens := Scan(src)

	return branchLayers(analyzeJinjaBlocks(src, tokens), ProjectSQL(src, tokens).Branches)
}

func TestBranchLayers(t *testing.T) {
	t.Run("independent blocks share one layer", func(t *testing.T) {
		layers := layersOf(jinjacorpus.Heavy(50))
		require.Len(t, layers, 1)
		assert.Len(t, layers[0], 50)
	})

	t.Run("one layer per alternative", func(t *testing.T) {
		src := "SELECT {% if a %}1{% elif b %}2{% else %}3{% endif %}, " +
			"{% if c %}4{% elif d %}5{% elif e %}6{% else %}7{% endif %}, {% if f %}8{% else %}9{% endif %}"
		assert.Len(t, layersOf(src), 3)
	})

	t.Run("blocks inside the primary branch stay apart from the outer else", func(t *testing.T) {
		src := "{% if outer %}\n" + jinjacorpus.Heavy(20) + "{% else %}\nSELECT 1;\n{% endif %}\n"
		layers := layersOf(src)
		require.Len(t, layers, 2)
		assert.Len(t, layers[0], 20)
		assert.Len(t, layers[1], 1)
	})

	t.Run("siblings inside an else share a layer apart from it", func(t *testing.T) {
		src := "SELECT 1 {% if x %}, 2{% else %}, 3{% if y %}, 4{% else %}, 5{% endif %}{% if z %}, 6{% else %}, 7{% endif %}{% endif %}"
		layers := layersOf(src)
		require.Len(t, layers, 2)
		assert.Equal(t, []int{0, 1}, layers[0])
		assert.Equal(t, []int{2}, layers[1])
	})

	t.Run("layers never mix choices of one block nor nest members", func(t *testing.T) {
		for _, c := range append(jinjacorpus.Curated(), jinjacorpus.Random(7, 300)...) {
			tokens := Scan(c.SQL)
			blocks := analyzeJinjaBlocks(c.SQL, tokens)
			branches := ProjectSQL(c.SQL, tokens).Branches
			paths := branchChoicePaths(blocks, branches)
			seen := make(map[int]bool)
			for _, layer := range branchLayers(blocks, branches) {
				choices := make(map[int]int)
				for _, bi := range layer {
					for _, other := range layer {
						ob := branches[other]
						tag := branches[bi].TagStart
						require.False(t, other != bi && ob.BodyStart <= tag && tag < ob.BodyEnd,
							"%s: branch %d nested in layer member %d", c.Name, bi, other)
					}
					require.False(t, seen[bi], c.Name)
					seen[bi] = true
					for _, ch := range paths[bi] {
						if tag, ok := choices[ch.blockStart]; ok {
							require.Equal(t, tag, ch.tagStart, c.Name)
						}
						choices[ch.blockStart] = ch.tagStart
					}
				}
			}
			require.Len(t, seen, len(branches), c.Name)
		}
	})
}

func countingParse(calls *int) func(string) (int, bool) {
	return func(stmt string) (int, bool) {
		*calls++

		return fakeParse(stmt)
	}
}

func TestResolveBranchesBisectsFailingBatch(t *testing.T) {
	broken := []int{7, 50, 93}
	src := jinjacorpus.Heavy(100, broken...)
	branches := ProjectSQL(src, nil).Branches
	require.Len(t, branches, 100)

	calls := 0
	resolved := ResolveBranches(src, nil, branches, countingParse(&calls))

	// One batched parse, then at most two parses per bisection level for each
	// broken branch: 1 + 2*3*ceil(log2(100)).
	assert.LessOrEqual(t, calls, 1+2*len(broken)*7)
	for i, res := range resolved {
		got := firstFakeErrorInBody(res.Projection.OffsetMap, res.Branch, res.Statements)
		if slices.Contains(broken, i) {
			assert.True(t, res.Isolated, "branch %d", i)
			assert.True(t, got.hasErr, "branch %d", i)
		} else {
			assert.False(t, got.hasErr, "branch %d", i)
		}
	}
}

func TestResolveBranchesSplitBudget(t *testing.T) {
	all := make([]int, 200)
	for i := range all {
		all[i] = i
	}
	src := jinjacorpus.Heavy(200, all...)
	branches := ProjectSQL(src, nil).Branches

	calls := 0
	resolved := ResolveBranches(src, nil, branches, countingParse(&calls))

	// Each projection parses the one SELECT holding every block.
	assert.Equal(t, 1+BranchSplitBudget, calls)
	isolated := 0
	for _, res := range resolved {
		require.NotNil(t, res.Projection)
		if res.Isolated {
			isolated++
		}
	}
	assert.Positive(t, isolated)
	assert.Less(t, isolated, BranchSplitBudget)

	masked := 0
	for _, res := range resolved {
		if res.Masked {
			masked++
			assert.False(t, res.Isolated, "an isolated branch is checked in full")
		}
	}
	assert.Positive(t, masked, "past the budget some branches must be reported as masked")
}

func TestResolveBranchesSmallTemplatesAreExact(t *testing.T) {
	all := make([]int, 32)
	for i := range all {
		all[i] = i
	}
	src := jinjacorpus.Heavy(32, all...)
	resolved := ResolveBranches(src, nil, ProjectSQL(src, nil).Branches, fakeParse)
	for i, res := range resolved {
		assert.True(t, res.Isolated, "branch %d", i)
		assert.False(t, res.Masked, "branch %d", i)
	}
}
