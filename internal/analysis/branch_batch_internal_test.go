package analysis

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/benchdata"
	"github.com/paulourio/bqlang/internal/jinjacorpus"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

// oracleAnalyzeSingleBranchLocked is the per-branch algorithm that
// analyzeBranchesLocked replaced: one ProjectBranch projection per branch and
// a parse of every statement overlapping the branch body. clean reports
// whether all of those statements parsed.
func (e *Engine) oracleAnalyzeSingleBranchLocked(entry *docEntry, br syntax.BranchSpan) (ba BranchAnalysis, clean bool) {
	brProj := syntax.ProjectBranch(entry.text, entry.tokens, br)
	brSpans := syntax.SplitStatements(brProj.SQL, nil)

	ba = BranchAnalysis{Branch: br}
	clean = true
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

		cachedAST := e.getOrParseASTLocked(entry, stmtSQL, sha256.Sum256([]byte(stmtSQL)), false)
		appendBranchTokens(&ba, brProj.OffsetMap, sp.Start, br, cachedAST.parserTokens)
		recordBranchParseError(&ba, brProj.OffsetMap, sp.Start, br, stmtSQL, cachedAST)
		clean = clean && cachedAST.parseErr == nil && (cachedAST.parsedOK || !isNilNode(cachedAST.astStmt))
	}

	return ba, clean
}

func newBranchTestEngine(t *testing.T) *Engine {
	t.Helper()

	opts := perfOptions(t.TempDir(), false)
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	return eng
}

type engineComparison struct {
	branches int
	diverged int
}

func compareEngineBranches(t *testing.T, eng *Engine, uri string, c jinjacorpus.Case) engineComparison {
	t.Helper()

	eng.OpenDocument(uri, c.SQL, 1, nil)
	entry, ok := eng.lookupEntry(uri)
	require.True(t, ok)
	entry.mu.Lock()
	defer entry.mu.Unlock()

	proj := entry.projected
	var (
		got       []BranchAnalysis
		want      []BranchAnalysis
		wantClean []bool
		resolved  []syntax.BranchResolution[*cachedAST]
	)
	wasm.WithLock(func() {
		got, _ = eng.analyzeBranchesLocked(entry, proj)
		resolved = syntax.ResolveBranches(entry.text, entry.tokens, proj.Branches, func(stmtSQL string) (*cachedAST, bool) {
			ca := eng.getOrParseASTLocked(entry, stmtSQL, sha256.Sum256([]byte(stmtSQL)), false)

			return ca, ca.parseErr == nil && (ca.parsedOK || !isNilNode(ca.astStmt))
		})
		for _, br := range proj.Branches {
			ba, clean := eng.oracleAnalyzeSingleBranchLocked(entry, br)
			want = append(want, ba)
			wantClean = append(wantClean, clean)
		}
	})

	require.Len(t, got, len(want), c.Name)
	cmp := engineComparison{branches: len(want)}
	for i := range want {
		require.Equal(t, branchAnalysis(resolved[i]), got[i], c.Name)
		if assert.ObjectsAreEqual(want[i], got[i]) {
			continue
		}
		// The only accepted difference: the branch was accepted from a batch
		// that parses cleanly although its isolated projection does not, so
		// an error inside the body may be masked and tokens gained.
		require.False(t, resolved[i].Isolated, "%s branch %d: isolated resolution differs from oracle", c.Name, i)
		require.False(t, wantClean[i], "%s branch %d: differs although the isolated parse is clean", c.Name, i)
		require.False(t, got[i].HasParseErr, "%s branch %d: batching may only mask errors", c.Name, i)
		cmp.diverged++
	}

	return cmp
}

func TestAnalyzeBranchesMatchesPerBranchOracle(t *testing.T) {
	eng := newBranchTestEngine(t)

	t.Run("curated", func(t *testing.T) {
		total, diverged := 0, 0
		for i, c := range jinjacorpus.Curated() {
			got := compareEngineBranches(t, eng, fmt.Sprintf("file:///curated_%d.sql.j2", i), c)
			total += got.branches
			diverged += got.diverged
			if c.Name == jinjacorpus.MaskedCombinationCase {
				assert.Equal(t, 1, got.diverged, "the documented masking case must still diverge")
			}
		}
		t.Logf("branches=%d diverged=%d", total, diverged)
		assert.Greater(t, total, 100)
	})

	t.Run("random", func(t *testing.T) {
		branches, diverged := 0, 0
		for i, c := range jinjacorpus.Random(2, 120) {
			got := compareEngineBranches(t, eng, fmt.Sprintf("file:///random_%d.sql.j2", i), c)
			branches += got.branches
			diverged += got.diverged
		}
		t.Logf("branches=%d diverged=%d", branches, diverged)
		require.NotZero(t, branches)
	})
}

// TestAnalyzeBranchesParsesEachLayerOnce checks that independent
// {% if %}/{% else %} blocks in one SELECT cost one branch parse in total
// instead of one parse of the whole SELECT per branch.
func TestAnalyzeBranchesParsesEachLayerOnce(t *testing.T) {
	eng := newBranchTestEngine(t)

	const uri = "file:///heavy.sql.j2"
	before := eng.freshParses.Load()
	eng.OpenDocument(uri, benchdata.JinjaHeavy(200), 1, nil)
	parses := eng.freshParses.Load() - before

	entry, ok := eng.lookupEntry(uri)
	require.True(t, ok)
	entry.mu.Lock()
	stmts := len(syntax.SplitStatements(entry.projected.SQL, nil))
	branches := len(entry.projected.Branches)
	entry.mu.Unlock()

	require.Equal(t, 200, branches)
	assert.Equal(t, uint64(stmts+1), parses)
}
