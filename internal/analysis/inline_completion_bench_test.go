package analysis

import (
	"fmt"
	"strings"
	"testing"
	"time"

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
	fixed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	now := func() time.Time { return fixed }
	cacheDir := b.TempDir()
	seedPerfDiskCache(b, cacheDir, n, now)

	opts := perfOptions(cacheDir, false)
	store, err := catalog.NewStore(opts, catalog.WithClock(now))
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:              catalog.TableRef{Project: opts.DefaultProject, Dataset: opts.DefaultDataset, Table: "bench_part"},
		Type:             catalog.TableTypeTable,
		Schema:           []catalog.ColumnMeta{{Name: "id", Type: "INT64"}, {Name: "dt", Type: "DATE"}},
		TimePartitioning: &catalog.TimePartitioning{Type: "DAY", Field: "dt"},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(b, err)

	text := perfDocument(n, false)
	off := strings.Index(text, fmt.Sprintf("col_%d,", n/2)) + len(fmt.Sprintf("col_%d", n/2))

	if atEnd {
		text += "\nSELECT id\n  FROM bench_part "
		off = len(text)
	}

	pos := syntax.NewLineIndex(text).PositionAt(off)

	const uri = "untitled:inline_perf.sql"
	ctx := b.Context()
	eng.OpenDocument(uri, text, 1, nil)
	_, err = eng.Diagnostics(ctx, uri)
	require.NoError(b, err)

	got, err := eng.InlineComplete(ctx, uri, pos)
	require.NoError(b, err)

	if atEnd {
		require.NotEmpty(b, got, "the partition filter path must run")
	}

	b.ReportAllocs()

	for b.Loop() {
		if _, err := eng.InlineComplete(ctx, uri, pos); err != nil {
			b.Fatal(err)
		}
	}
}
