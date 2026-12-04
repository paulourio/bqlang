package catalog

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

// TestSemanticRecheckAtMapBoundAndPrune checks that Store.semanticRecheckAt
// keeps all entries below maxNegCacheEntries (4096), evicts the oldest
// timestamp once full (pruning expired entries first), and prunes expired
// entries during PruneExpired.
func TestSemanticRecheckAtMapBoundAndPrune(t *testing.T) {
	t.Parallel()

	var (
		mu  sync.Mutex
		now = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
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
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""
	opts.CacheTTLSeconds = 86400

	store, err := NewStore(opts, WithClock(clock))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	seedStale := func(name string, fetchedAt time.Time) TableRef {
		ref := TableRef{Project: "p", Dataset: "d", Table: name}
		store.mu.Lock()
		store.putLocked(&TableMeta{
			Ref:    ref,
			Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
		}, fetchedAt, false)
		store.mu.Unlock()

		return ref
	}

	fetchedAt := clock()
	advance(2 * time.Minute)

	// Control: fill exactly maxNegCacheEntries (4096) entries with distinct timestamps.
	const minAge = 60 * time.Second
	for i := range maxNegCacheEntries {
		ref := seedStale(fmt.Sprintf("tbl_%04d", i), fetchedAt)
		stats, rErr := store.RecheckTable(ref, minAge)
		require.NoError(t, rErr)
		require.Equal(t, RefreshStats{Evicted: 1}, stats)
		advance(time.Millisecond)
	}

	store.mu.RLock()
	assert.Len(t, store.semanticRecheckAt, maxNegCacheEntries)
	_, hasOldest := store.semanticRecheckAt["p.d.tbl_0000"]
	store.mu.RUnlock()
	assert.True(t, hasOldest, "control at cap keeps every recorded entry")

	// Crossing the cap while all entries are still unexpired evicts the oldest entry.
	overflowRef := seedStale("tbl_overflow", fetchedAt)
	stats, err := store.RecheckTable(overflowRef, minAge)
	require.NoError(t, err)
	assert.Equal(t, RefreshStats{Evicted: 1}, stats)

	store.mu.RLock()
	assert.Len(t, store.semanticRecheckAt, maxNegCacheEntries)
	_, hasOldest = store.semanticRecheckAt["p.d.tbl_0000"]
	_, hasOverflow := store.semanticRecheckAt["p.d.tbl_overflow"]
	store.mu.RUnlock()
	assert.False(t, hasOldest, "oldest timestamp must be evicted when cap is exceeded")
	assert.True(t, hasOverflow, "newly rechecked table must be recorded")

	// ClearNegativeCache must preserve semanticRecheckAt.
	store.ClearNegativeCache()
	store.mu.RLock()
	assert.Len(t, store.semanticRecheckAt, maxNegCacheEntries)
	store.mu.RUnlock()

	// Advancing past maxSemanticRecheckWindow and calling PruneExpired clears expired entries.
	advance(2 * time.Minute)
	store.PruneExpired()
	store.mu.RLock()
	assert.Empty(t, store.semanticRecheckAt)
	store.mu.RUnlock()
}
