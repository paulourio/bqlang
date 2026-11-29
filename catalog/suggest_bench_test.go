package catalog

import (
	"fmt"
	"testing"

	"github.com/paulourio/bqlang/bqconfig"
)

// suggestBenchTarget is a missed name one edit from benchTableRef(7, 7).
const suggestBenchTarget = "proj.analytics_7.daily_user_sesions_7"

// benchTableRef names the cached tables of the suggestion benchmarks. The
// names share long prefixes, as tables of one project do, so a distance
// rarely ends early.
func benchTableRef(dataset, table int) TableRef {
	return TableRef{
		Project: "proj",
		Dataset: fmt.Sprintf("analytics_%d", dataset),
		Table:   fmt.Sprintf("daily_user_sessions_%d", table),
	}
}

// BenchmarkSuggestDistance measures one bounded distance from a 37-byte
// target to candidates that are near it, share its prefix, or share nothing.
func BenchmarkSuggestDistance(b *testing.B) {
	for _, tc := range []struct{ name, cand string }{
		{"near", "proj.analytics_7.daily_user_sessions_7"},
		{"prefix", "proj.analytics_7.daily_user_events_v2_7"},
		{"unrelated", "billing.invoices_monthly_by_customer"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			m := newSuggestMatcher(suggestBenchTarget)
			cand := []byte(tc.cand)

			for b.Loop() {
				_ = m.distance(cand, maxSuggestDist)
			}
		})
	}
}

// BenchmarkSuggestTableName measures one "did you mean" lookup over a
// catalog of cached tables.
func BenchmarkSuggestTableName(b *testing.B) {
	for _, n := range []int{1_000, 10_000} {
		b.Run(fmt.Sprintf("tables=%d", n), func(b *testing.B) {
			opts := bqconfig.DefaultLSPOptions()
			opts.CacheDir = ""
			opts.BigQueryAPIEnabled = false

			s, err := NewStore(opts)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = s.Close() })

			for i := range n {
				s.PutTable(&TableMeta{Ref: benchTableRef(i%50, i), Type: TableTypeTable})
			}

			parts := []string{"proj", "analytics_7", "daily_user_sesions_7"}
			if got := s.SuggestTableName(parts); got != benchTableRef(7, 7).FullName() {
				b.Fatalf("suggestion %q", got)
			}

			b.ReportAllocs()

			for b.Loop() {
				_ = s.SuggestTableName(parts)
			}
		})
	}
}

// BenchmarkSuggestionMayChange measures the check a catalog update runs for
// each cached statement that missed a table.
func BenchmarkSuggestionMayChange(b *testing.B) {
	targets := []string{"analytics_3.orders_daily", suggestBenchTarget, "proj.staging.events_raw"}
	ref := benchTableRef(9, 9)

	b.ReportAllocs()

	for b.Loop() {
		_ = SuggestionMayChange(targets, ref)
	}
}
