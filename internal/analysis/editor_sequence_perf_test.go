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

// BenchmarkEditorKeystrokeSequence measures the requests an editor such as
// bqui sends after each keystroke, beyond BenchmarkEditorLargeDocument's
// Diagnostics and DocumentCost: the outline, the cost code lenses, and one
// catalog update for a table no statement reads, as when a background fetch
// completes while the user types.
func BenchmarkEditorKeystrokeSequence(b *testing.B) {
	for _, n := range []int{100, 3000} {
		b.Run(fmt.Sprintf("stmts=%d", n), func(b *testing.B) {
			benchmarkEditorKeystrokeSequence(b, n, true)
		})
		b.Run(fmt.Sprintf("stmts=%d/no-catalog-update", n), func(b *testing.B) {
			benchmarkEditorKeystrokeSequence(b, n, false)
		})
	}
}

func benchmarkEditorKeystrokeSequence(b *testing.B, n int, withCatalogUpdate bool) {
	fixed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	now := func() time.Time { return fixed }
	cacheDir := b.TempDir()
	seedPerfDiskCache(b, cacheDir, n, now)

	opts := perfOptions(cacheDir, false)
	store, err := catalog.NewStore(opts, catalog.WithClock(now))
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close() })

	eng, err := NewEngine(store, opts)
	require.NoError(b, err)

	text := perfDocument(n, false)
	marker := fmt.Sprintf("col_%d,", n/2)
	off := strings.Index(text, marker) + len(marker) - 1
	pos := syntax.NewLineIndex(text).PositionAt(off)
	change := []syntax.TextChange{{Range: &syntax.Range{Start: pos, End: pos}, Text: "x"}}

	const uri = "untitled:editor_sequence_perf.sql"
	ctx := b.Context()
	eng.OpenDocument(uri, text, 1, nil)
	_, err = eng.Diagnostics(ctx, uri)
	require.NoError(b, err)

	unrelated := catalog.TableRef{Project: "proj", Dataset: "ds", Table: "fetched_elsewhere"}
	meta := &catalog.TableMeta{
		Ref:    unrelated,
		Type:   catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{{Name: "id", Type: "INT64"}},
	}

	version := 1
	before := readPerfCounters(eng, store)
	b.ReportAllocs()

	for b.Loop() {
		version++
		require.NoError(b, eng.ChangeDocument(uri, version, change))
		if withCatalogUpdate {
			store.PutTable(meta)
			eng.InvalidateCatalog(unrelated)
		}

		_, err = eng.Diagnostics(ctx, uri)
		require.NoError(b, err)
		_, err = eng.DocumentCost(ctx, uri)
		require.NoError(b, err)
		_, err = eng.CodeLenses(ctx, uri)
		require.NoError(b, err)
		_, err = eng.DocumentSymbols(ctx, uri)
		require.NoError(b, err)
	}

	after := readPerfCounters(eng, store)
	ops := float64(b.N)
	b.ReportMetric(float64(after.store.DiskTableQueries-before.store.DiskTableQueries)/ops, "diskq/op")
	b.ReportMetric(float64(after.analyses-before.analyses)/ops, "analyzed/op")
	b.ReportMetric(float64(after.suggestionChecks-before.suggestionChecks)/ops, "suggestchecks/op")
}
