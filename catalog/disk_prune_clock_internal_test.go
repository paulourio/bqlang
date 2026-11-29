package catalog

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

// TestDiskCachePruneUsesStoreClock opens a new cache.db under a fake clock.
// The prune stamp must come from that clock: with the real clock it lies
// years before the fake now, so the first write would prune at once.
func TestDiskCachePruneUsesStoreClock(t *testing.T) {
	t.Parallel()

	fixed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts, WithClock(func() time.Time { return fixed }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NotNil(t, store.disk)

	// Open the new file without writing: a write would prune at once under
	// the wrong stamp and then re-stamp it, hiding the bug.
	_, release, err := store.disk.acquireDB(true)
	require.NoError(t, err)
	release()

	assert.Equal(t, fixed.UnixNano(), store.disk.lastPruneUnixNano.Load(), "the new file is stamped with the store's clock")
	assert.False(t, store.disk.shouldPruneByTime(fixed.Add(pruneTimeInterval-time.Nanosecond)), "control: not due just before the interval")
	assert.True(t, store.disk.shouldPruneByTime(fixed.Add(pruneTimeInterval)), "due one interval later")
}
