package analysis_test

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

// TestDocumentCostMemo checks that a snapshot's cost summary is computed
// once and recomputed when the store's dry-run caches change or an entry
// expires, without the engine being told.
func TestDocumentCostMemo(t *testing.T) {
	t.Parallel()

	var (
		mu  sync.Mutex
		now = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"

	store, err := catalog.NewStore(opts, catalog.WithClock(clock))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(makeSizedTable("small_users", 1000, 1<<30, false))

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	uri := "file:///queries/memo.sql"
	query := "SELECT id FROM proj.ds.small_users"
	eng.OpenDocument(uri, query+";\n", 1, &analysis.DocumentConfig{Store: store, Options: opts})

	first, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	again, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	assert.Same(t, first, again, "an unchanged snapshot reuses its summary")
	require.Len(t, first.Statements, 1)
	assert.Equal(t, analysis.CostSourceOffline, first.Statements[0].Source)

	// A dry-run result arrives; nothing calls InvalidateCost.
	store.PutDryRun("proj", "ds", query, &catalog.DryRunResult{
		TotalBytesProcessed: 50 << 20,
		TotalBytesBilled:    50 << 20,
		Accuracy:            "PRECISE",
		StatementType:       "SELECT",
	})

	fresh, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, fresh.Statements, 1)
	assert.Equal(t, analysis.CostSourceDryRun, fresh.Statements[0].Source, "a new dry-run result replaces the memo")

	// Just before the result expires the memo holds; past it, the offline
	// estimate is back although no cache entry changed.
	advance(5*time.Minute - time.Second)
	held, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	assert.Same(t, fresh, held)

	advance(2 * time.Second)
	expired, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, expired.Statements, 1)
	assert.Equal(t, analysis.CostSourceOffline, expired.Statements[0].Source, "an expired dry-run result replaces the memo")
}
