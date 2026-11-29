package analysis

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

// BenchmarkInlineCompleteLargeDocument measures one inline completion
// request on the editor benchmark's document, with the snapshot already
// built as didChange leaves it: mid-document, where nothing is certain, and
// at the end after FROM on a partitioned table.
func BenchmarkInlineCompleteLargeDocument(b *testing.B) {
	for _, n := range []int{3000, 100} {
		b.Run(fmt.Sprintf("stmts=%d/cursor=middle", n), func(b *testing.B) {
			benchmarkInlineComplete(b, n, false)
		})
		b.Run(fmt.Sprintf("stmts=%d/cursor=partition_filter", n), func(b *testing.B) {
			benchmarkInlineComplete(b, n, true)
		})
	}
}

func benchmarkInlineComplete(b *testing.B, n int, atEnd bool) {
	eng, uri, pos := newInlinePerfEngine(b, n, atEnd)
	ctx := b.Context()

	b.ReportAllocs()

	for b.Loop() {
		if _, err := eng.InlineComplete(ctx, uri, pos); err != nil {
			b.Fatal(err)
		}
	}
}

// newInlinePerfEngine opens perfDocument(n) with the cursor after col_<n/2>,
// or, with atEnd, after a FROM on a partitioned table appended at its end,
// and runs one pass and one request.
func newInlinePerfEngine(tb testing.TB, n int, atEnd bool) (*Engine, string, syntax.Position) {
	tb.Helper()

	fixed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	now := func() time.Time { return fixed }
	cacheDir := tb.TempDir()
	seedPerfDiskCache(tb, cacheDir, n, now)

	opts := perfOptions(cacheDir, false)
	store, err := catalog.NewStore(opts, catalog.WithClock(now))
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:              catalog.TableRef{Project: opts.DefaultProject, Dataset: opts.DefaultDataset, Table: "bench_part"},
		Type:             catalog.TableTypeTable,
		Schema:           []catalog.ColumnMeta{{Name: "id", Type: "INT64"}, {Name: "dt", Type: "DATE"}},
		TimePartitioning: &catalog.TimePartitioning{Type: "DAY", Field: "dt"},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(tb, err)

	text := perfDocument(n, false)
	off := strings.Index(text, fmt.Sprintf("col_%d,", n/2)) + len(fmt.Sprintf("col_%d", n/2))

	if atEnd {
		text += "\nSELECT id\n  FROM bench_part "
		off = len(text)
	}

	pos := syntax.NewLineIndex(text).PositionAt(off)

	const uri = "untitled:inline_perf.sql"
	ctx := tb.Context()
	eng.OpenDocument(uri, text, 1, nil)
	_, err = eng.Diagnostics(ctx, uri)
	require.NoError(tb, err)

	got, err := eng.InlineComplete(ctx, uri, pos)
	require.NoError(tb, err)

	if atEnd {
		require.NotEmpty(tb, got, "the partition filter path must run")
	}

	return eng, uri, pos
}

// TestInlineCompleteAllocsDoNotGrowWithDocument checks that a request on an
// unchanged document reuses its statement bounds: re-splitting the document
// on each request made allocations grow with its length (12,037 per request
// at 3,000 statements against 431 at 100). The test is not parallel, since
// it analyzes on the shared WASM runtime.
func TestInlineCompleteAllocsDoNotGrowWithDocument(t *testing.T) {
	if testing.Short() {
		t.Skip("analyzes two documents")
	}

	allocs := func(n int) float64 {
		eng, uri, pos := newInlinePerfEngine(t, n, true)

		return testing.AllocsPerRun(20, func() {
			_, err := eng.InlineComplete(t.Context(), uri, pos)
			require.NoError(t, err)
		})
	}

	small, large := allocs(100), allocs(1000)
	assert.LessOrEqual(t, large, small+50, "allocations per request at 100 and 1,000 statements: %.0f and %.0f", small, large)
}
