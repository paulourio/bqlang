package analysis

import (
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

// classifyStatementSpanReference is the scan statementKindIndex replaced:
// the first statement, in document order, with the largest overlap.
func classifyStatementSpanReference(stmts []*AnalyzedStatement, start, end int) StatementKind {
	var (
		bestKind    StatementKind
		bestOverlap int
	)

	for _, st := range stmts {
		if st == nil || st.ParseErr != nil || st.StmtKind == "" {
			continue
		}

		ovStart := max(start, st.OrigSpan.Start)
		ovEnd := min(end, st.OrigSpan.End)
		if ovEnd > ovStart && (ovEnd-ovStart) > bestOverlap {
			bestOverlap = ovEnd - ovStart
			bestKind = st.StmtKind
		}
	}

	return bestKind
}

// TestStatementKindIndexMatchesScan compares the index with the scan on
// random statements whose spans overlap, as Jinja branches can, with ties,
// parse errors, missing kinds and one statement much longer than the rest.
func TestStatementKindIndexMatchesScan(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(3, 5))
	kinds := []StatementKind{"QueryStatement", "InsertStatement", "CreateTableStatement", ""}

	for round := range 200 {
		var stmts []*AnalyzedStatement
		for range rng.IntN(30) {
			start := rng.IntN(200)
			length := 1 + rng.IntN(20)
			if rng.IntN(15) == 0 {
				length = 150
			}

			st := &AnalyzedStatement{
				OrigSpan:      syntax.ByteSpan{Start: start, End: start + length},
				statementData: &statementData{StmtKind: kinds[rng.IntN(len(kinds))]},
			}
			if rng.IntN(8) == 0 {
				st.ParseErr = errors.New("parse error")
			}

			stmts = append(stmts, st)
		}

		if rng.IntN(10) == 0 {
			stmts = append(stmts, nil)
		}

		idx := newStatementKindIndex(stmts)
		for range 40 {
			start := rng.IntN(220)
			end := start + rng.IntN(30)
			require.Equal(t, classifyStatementSpanReference(stmts, start, end), idx.kindAt(start, end),
				"round %d, span [%d, %d)", round, start, end)
		}
	}
}

// TestStatementKindIndexScalesLinearly checks that classifying every
// statement of a document looks at a bounded number of entries per lookup:
// at 4,000 statements, the scan it replaced looked at 16 million.
func TestStatementKindIndexScalesLinearly(t *testing.T) {
	t.Parallel()

	const n = 4000

	stmts := make([]*AnalyzedStatement, n)
	for i := range stmts {
		stmts[i] = &AnalyzedStatement{
			OrigSpan:      syntax.ByteSpan{Start: 10 * i, End: 10*i + 8},
			statementData: &statementData{StmtKind: "QueryStatement"},
		}
	}

	idx := newStatementKindIndex(stmts)
	looked := 0
	for i := range n {
		start, end := 10*i, 10*i+8
		looked += len(idx.window(start, end))
		require.Equal(t, StatementKind("QueryStatement"), idx.kindAt(start, end))
	}

	require.LessOrEqual(t, looked, 2*n)
}

func TestStatementAtByteOrderedMatchesLinear(t *testing.T) {
	t.Parallel()

	ordered := []*AnalyzedStatement{
		{
			OrigSpan:      syntax.ByteSpan{Start: 5, End: 10},
			statementData: &statementData{SQL: "s0"},
		},
		{
			OrigSpan:      syntax.ByteSpan{Start: 10, End: 10},
			statementData: &statementData{SQL: "s1"},
		},
		{
			OrigSpan:      syntax.ByteSpan{Start: 10, End: 20},
			statementData: &statementData{SQL: "s2"},
		},
		{
			OrigSpan:      syntax.ByteSpan{Start: 25, End: 30},
			statementData: &statementData{SQL: "s3"},
		},
	}
	require.True(t, areOrigSpansOrdered(ordered))

	fast := &DocumentSnapshot{Statements: ordered, origSpansOrdered: true}
	linear := &DocumentSnapshot{Statements: ordered, origSpansOrdered: false}

	for off := -2; off <= 35; off++ {
		gotSt, gotOK := fast.StatementAtByte(off)
		wantSt, wantOK := linear.StatementAtByte(off)
		require.Equal(t, wantOK, gotOK, "offset %d", off)
		require.Equal(t, wantSt, gotSt, "offset %d", off)
	}

	// Overlapping or nil spans must disable the binary-search fast path.
	require.False(t, areOrigSpansOrdered([]*AnalyzedStatement{
		{
			OrigSpan:      syntax.ByteSpan{Start: 0, End: 10},
			statementData: &statementData{},
		},
		{
			OrigSpan:      syntax.ByteSpan{Start: 9, End: 15},
			statementData: &statementData{},
		},
	}))
	require.False(t, areOrigSpansOrdered([]*AnalyzedStatement{nil}))
}

func TestOrderedStatementKindCursorMatchesReference(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(7, 11))
	kinds := []StatementKind{"QueryStatement", "InsertStatement", "CreateTableStatement", ""}

	for round := range 200 {
		var stmts []*AnalyzedStatement
		pos := rng.IntN(5)
		for range rng.IntN(30) {
			pos += rng.IntN(6) // 0 gives touching spans
			length := rng.IntN(20)
			st := &AnalyzedStatement{
				OrigSpan:      syntax.ByteSpan{Start: pos, End: pos + length},
				statementData: &statementData{StmtKind: kinds[rng.IntN(len(kinds))]},
			}
			if rng.IntN(8) == 0 {
				st.ParseErr = errors.New("parse error")
			}

			stmts = append(stmts, st)
			pos += length
		}

		require.True(t, areOrigSpansOrdered(stmts), "round %d", round)

		bounds := make([][2]int, 0, 40)
		bStart := 0
		for range 40 {
			bStart += rng.IntN(10) // monotonic non-decreasing, may repeat or overlap
			bEnd := bStart + rng.IntN(35)
			bounds = append(bounds, [2]int{bStart, bEnd})
		}

		require.True(t, boundsStartsNonDecreasing(bounds))
		cursor := orderedStatementKindCursor{stmts: stmts}
		for _, b := range bounds {
			got := cursor.kindAt(b[0], b[1])
			want := classifyStatementSpanReference(stmts, b[0], b[1])
			require.Equal(t, want, got, "round %d, span [%d, %d)", round, b[0], b[1])
		}
	}
}
