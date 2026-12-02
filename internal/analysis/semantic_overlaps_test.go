package analysis

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"testing"
)

// resolveOverlapsStableSort is resolveOverlaps with sort.SliceStable, the
// reference for TestResolveOverlapsMatchesStableSort.
func resolveOverlapsStableSort(candidates []ByteSemanticToken) []ByteSemanticToken {
	filtered := make([]ByteSemanticToken, 0, len(candidates))
	for _, c := range candidates {
		if c.Start >= 0 && c.End > c.Start {
			filtered = append(filtered, c)
		}
	}

	sort.SliceStable(filtered, func(i, j int) bool {
		if filtered[i].Priority != filtered[j].Priority {
			return filtered[i].Priority > filtered[j].Priority
		}

		if filtered[i].Start != filtered[j].Start {
			return filtered[i].Start < filtered[j].Start
		}

		return filtered[i].End < filtered[j].End
	})

	var placed []ByteSemanticToken
	for i := 0; i < len(filtered); {
		prio := filtered[i].Priority
		j := i + 1
		for j < len(filtered) && filtered[j].Priority == prio {
			j++
		}

		placed = overlayPriorityLevel(placed, mergeSamePrioritySorted(filtered[i:j]))
		i = j
	}

	return placed
}

// TestResolveOverlapsMatchesStableSort compares resolveOverlaps with its
// sort.SliceStable form on random candidates full of ties: few priorities,
// close positions, and different types and modifiers on equal ranges,
// where an order of tied candidates other than the input's would change
// the result. Some inputs are sorted runs, the shape a build passes.
func TestResolveOverlapsMatchesStableSort(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(13, 14))
	for round := range 5000 {
		n := rng.IntN(400)
		candidates := make([]ByteSemanticToken, n)
		for i := range candidates {
			start := rng.IntN(60) - 2
			candidates[i] = ByteSemanticToken{
				Start:     start,
				End:       start + rng.IntN(8),
				Type:      SemanticTokenType(rng.IntN(5)),
				Modifiers: SemanticTokenModifier(rng.IntN(4)),
				Priority:  uint8(rng.IntN(4)),
			}
		}

		if round%2 == 1 {
			slices.SortStableFunc(candidates, compareCandidates)
		}

		want := resolveOverlapsStableSort(slices.Clone(candidates))
		if got := resolveOverlaps(candidates); !slices.Equal(got, want) {
			t.Fatalf("round %d: results differ\n got: %v\nwant: %v", round, got, want)
		}
	}

	// A real document: the candidates of a 300-statement snapshot.
	eng, err := NewEngine(nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	eng.OpenDocument("untitled:overlaps.sql", perfDocument(300, true), 1, nil)

	entry, _ := eng.lookupEntry("untitled:overlaps.sql")
	entry.mu.Lock()
	snap := entry.snapshot
	entry.mu.Unlock()

	if snap == nil || len(snap.SemanticByteTokens()) == 0 {
		t.Fatal("no snapshot tokens")
	}

	candidates := extractScannerTokens(snap.Text, snap.Tokens)
	for _, st := range snap.Statements {
		candidates = append(candidates, st.ParserTokens...)
	}

	if got, want := resolveOverlaps(slices.Clone(candidates)), resolveOverlapsStableSort(candidates); !slices.Equal(got, want) {
		t.Fatal("results differ on a real document")
	}
}

// TestSemanticTokensIndependentOfPosition repeats statements whose parser
// tokens give one range two types and requires every copy to get the same
// tokens. With an unstable sort, the type that won depended on where the
// statement sat in a large document.
func TestSemanticTokensIndependentOfPosition(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, stmt := range []string{
		"CREATE TEMP TABLE t (c INT64, d STRUCT<e STRING>);",
		"WITH a AS (SELECT 1 AS x) SELECT a.x FROM a;",
	} {
		const copies = 400

		uri := "untitled:position.sql"
		eng.OpenDocument(uri, strings.Repeat(stmt+"\n", copies), 1, nil)

		entry, _ := eng.lookupEntry(uri)
		entry.mu.Lock()
		snap := entry.snapshot
		entry.mu.Unlock()

		width := len(stmt) + 1
		variants := make(map[string]int)
		allByteToks := snap.SemanticByteTokens()
		for i := range copies {
			var sig strings.Builder
			for _, tok := range allByteToks {
				if tok.Start >= i*width && tok.End <= (i+1)*width {
					fmt.Fprintf(&sig, "%d-%d:%d/%d ", tok.Start-i*width, tok.End-i*width, tok.Type, tok.Modifiers)
				}
			}

			variants[sig.String()]++
		}

		if len(variants) != 1 {
			t.Errorf("%q: %d different token sets across %d copies: %v", stmt, len(variants), copies, variants)
		}
	}
}
