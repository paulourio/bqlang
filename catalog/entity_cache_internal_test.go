package catalog

import (
	"context"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestNegCacheEntryLayoutAndNotFoundLifecycle(t *testing.T) {
	t.Parallel()

	// Packing failures (int32) + notFound (bool) after retryAt (24 bytes) keeps
	// negCacheEntry at 32 bytes — identical to {int, time.Time} with zero growth.
	assert.LessOrEqual(t, unsafe.Sizeof(negCacheEntry{}), uintptr(32))

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts, WithClock(clock.Now))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	ref := TableRef{Project: "p", Dataset: "d", Table: "missing_proc"}
	key := ref.NormalizedKey()

	// Permanent offline marker survives PruneExpired and does not activate timed backoff.
	store.MarkRoutineNotFound(ref)
	assert.True(t, store.IsRoutineNotFound(ref))

	clock.Advance(10 * time.Minute)
	store.PruneExpired()
	assert.True(t, store.IsRoutineNotFound(ref), "permanent MarkRoutineNotFound must survive PruneExpired")

	store.mu.RLock()
	assert.False(t, isNegActive(store.routines.neg, key, clock.Now()), "permanent marker must not block live fetches")
	store.mu.RUnlock()

	// Timed 404 backoff expires after retryAt and clears notFound when overwritten by a non-404 failure.
	store.mu.Lock()
	recordNegBackoffStatus(store.routines.neg, key, clock.Now(), true)
	store.mu.Unlock()
	assert.True(t, store.IsRoutineNotFound(ref))

	store.mu.Lock()
	recordNegBackoffStatus(store.routines.neg, key, clock.Now(), false)
	store.mu.Unlock()
	assert.False(t, store.IsRoutineNotFound(ref), "non-404 error must clear stale notFound flag")

	// ClearNegativeCache removes permanent markers too.
	store.MarkRoutineNotFound(ref)
	require.True(t, store.IsRoutineNotFound(ref))
	store.ClearNegativeCache()
	assert.False(t, store.IsRoutineNotFound(ref))
}

func TestWaitForCondWakeupTimeoutAndCancel(t *testing.T) {
	t.Parallel()

	t.Run("resolves after broadcast", func(t *testing.T) {
		t.Parallel()

		ch := make(chan struct{})
		calls := 0
		go func() {
			time.Sleep(10 * time.Millisecond)
			close(ch)
		}()

		got, ok := waitForCond(t.Context(), time.Second, func() (string, bool, bool, <-chan struct{}) {
			calls++
			if calls == 1 {
				return "pending", false, false, ch
			}

			return "ready", true, true, nil
		})
		assert.True(t, ok)
		assert.Equal(t, "ready", got)
		assert.Equal(t, 2, calls)
	})

	t.Run("returns latest value on timeout and cancel", func(t *testing.T) {
		t.Parallel()

		never := make(chan struct{})
		got, ok := waitForCond(t.Context(), 15*time.Millisecond, func() (string, bool, bool, <-chan struct{}) {
			return "partial", false, false, never
		})
		assert.False(t, ok)
		assert.Equal(t, "partial", got)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		got, ok = waitForCond(ctx, time.Second, func() (string, bool, bool, <-chan struct{}) {
			return "canceled-val", false, false, never
		})
		assert.False(t, ok)
		assert.Equal(t, "canceled-val", got)
	})
}
