package analysis

import (
	"math/rand/v2"
	"slices"
	"sort"
	"testing"
)

// resolveOverlapsSortSlice is resolveOverlaps as it was with sort.Slice,
// the reference for TestResolveOverlapsMatchesSortSlice.
func resolveOverlapsSortSlice(candidates []ByteSemanticToken) []ByteSemanticToken {
	filtered := make([]ByteSemanticToken, 0, len(candidates))
	for _, c := range candidates {
		if c.Start >= 0 && c.End > c.Start {
			filtered = append(filtered, c)
		}
	}

	sort.Slice(filtered, func(i, j int) bool {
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

// TestResolveOverlapsMatchesSortSlice compares resolveOverlaps with its
// sort.Slice form on random candidates full of ties: few priorities, close
// positions, and different types and modifiers on equal ranges, where an
// order that differs between the two sorts would change the result.
func TestResolveOverlapsMatchesSortSlice(t *testing.T) {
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

		want := resolveOverlapsSortSlice(slices.Clone(candidates))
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

	if snap == nil || len(snap.AllByteTokens) == 0 {
		t.Fatal("no snapshot tokens")
	}

	candidates := extractScannerTokens(snap.Text, snap.Tokens)
	for _, st := range snap.Statements {
		candidates = append(candidates, st.ParserTokens...)
	}

	if got, want := resolveOverlaps(slices.Clone(candidates)), resolveOverlapsSortSlice(candidates); !slices.Equal(got, want) {
		t.Fatal("results differ on a real document")
	}
}
