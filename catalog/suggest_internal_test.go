package catalog

import (
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

// suggestTableNameReference is SuggestTableName as it was before the
// bounded matcher: a full distance to every candidate of every cached table,
// in sorted order, keeping the first strictly closer one.
func suggestTableNameReference(s *Store, parts []string) string {
	if len(parts) == 0 {
		return ""
	}

	target := strings.ToLower(strings.Join(parts, "."))
	bestName := ""
	bestDist := maxSuggestDist + 1

	for _, meta := range s.ListCachedTables() {
		candidates := []string{meta.Ref.Table, meta.Ref.FullName()}
		if meta.Ref.Dataset != "" {
			candidates = append(candidates, meta.Ref.Dataset+"."+meta.Ref.Table)
		}

		for _, cand := range candidates {
			if d := levenshtein(target, strings.ToLower(cand)); d < bestDist {
				bestDist = d
				bestName = meta.Ref.FullName()
			}
		}
	}

	if bestDist > maxSuggestDist {
		return ""
	}

	return bestName
}

// TestSuggestTableNameMatchesReference compares SuggestTableName with the
// reference on random catalogs whose names come from a small alphabet, so
// ties at the best distance are frequent. Names mix letter case, some carry a
// non-ASCII letter, and some entries have expired.
func TestSuggestTableNameMatchesReference(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(7, 11))
	// Mostly a and b, so names collide often; é is rare, so most names take
	// the ASCII path.
	symbols := []string{"a", "b", "a", "b", "a", "b", "A", "B", "_", "1", "é"}
	word := func(n int) string {
		var b strings.Builder
		for range n {
			b.WriteString(symbols[rng.IntN(len(symbols))])
		}

		return b.String()
	}

	start := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &testClock{now: start}

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.CacheTTLSeconds = 60

	for round := range 40 {
		s, err := NewStore(opts, WithClock(clock.Now))
		require.NoError(t, err)

		for range 1 + rng.IntN(60) {
			meta := &TableMeta{
				Ref:    TableRef{Project: []string{"p", "P2", "pé"}[rng.IntN(3)], Dataset: word(1 + rng.IntN(3)), Table: word(1 + rng.IntN(6))},
				Type:   TableTypeTable,
				Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
			}

			fetchedAt := start
			if rng.IntN(5) == 0 {
				fetchedAt = start.Add(-2 * time.Minute) // past the 60 s TTL
			}

			s.mu.Lock()
			s.putLocked(meta, fetchedAt, false)
			s.mu.Unlock()
		}

		for range 50 {
			var parts []string
			for range 1 + rng.IntN(3) {
				parts = append(parts, word(rng.IntN(7)))
			}

			require.Equal(t, suggestTableNameReference(s, parts), s.SuggestTableName(parts), "round %d, parts %q", round, parts)
		}

		require.NoError(t, s.Close())
	}
}

func TestSuggestTableNameAllocatesNothingPerTable(t *testing.T) {
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false

	s, err := NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	for i := range 500 {
		s.PutTable(&TableMeta{
			Ref:    TableRef{Project: "proj", Dataset: "analytics", Table: "events_" + strings.Repeat("x", i%7) + string(rune('a'+i%26))},
			Type:   TableTypeTable,
			Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
		})
	}

	// The target, the matcher's two buffers, and the result: a constant, not
	// one or more per table. Each call is measured alone, because the map
	// hands out candidates in a new order every time and an average would
	// hide a buffer that grows with that order.
	parts := []string{"proj", "analytics", "evnets_xa"}
	for range 50 {
		require.LessOrEqual(t, testing.AllocsPerRun(1, func() { _ = s.SuggestTableName(parts) }), 4.0)
	}

	// A name longer than the buffers still matches.
	long := "events_" + strings.Repeat("y", 2*suggestBufLen)
	s.PutTable(&TableMeta{
		Ref:    TableRef{Project: "proj", Dataset: "analytics", Table: long},
		Type:   TableTypeTable,
		Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
	})
	require.Equal(t, "proj.analytics."+long, s.SuggestTableName([]string{"proj", "analytics", long[:len(long)-1] + "z"}))
}
