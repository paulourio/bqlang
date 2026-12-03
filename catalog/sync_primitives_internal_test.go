package catalog

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFlightGroupDedupAndRefCountedCancel(t *testing.T) {
	t.Parallel()

	t.Run("partial abandon keeps shared flight running", func(t *testing.T) {
		t.Parallel()

		var fg flightGroup
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		var canceled atomic.Bool

		newCtx := func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		}
		fn := func(ctx context.Context) (string, error) {
			calls.Add(1)
			close(started)
			select {
			case <-ctx.Done():
				canceled.Store(true)

				return "", ctx.Err()
			case <-release:
				return "ok", nil
			}
		}

		ctx1, cancel1 := context.WithCancel(t.Context())
		defer cancel1()

		res1Ch := make(chan error, 1)
		go func() {
			_, err := doFlight(ctx1, &fg, "k", newCtx, fn)
			res1Ch <- err
		}()
		<-started

		res2Ch := make(chan string, 1)
		err2Ch := make(chan error, 1)
		go func() {
			v, err := doFlight(t.Context(), &fg, "k", newCtx, fn)
			res2Ch <- v
			err2Ch <- err
		}()
		require.Eventually(t, func() bool { return fg.waiters("k") == 2 }, 2*time.Second, time.Millisecond)

		// Abandoning only the first caller must not cancel the flight.
		cancel1()
		require.ErrorIs(t, <-res1Ch, context.Canceled)
		assert.False(t, canceled.Load())

		close(release)
		require.NoError(t, <-err2Ch)
		assert.Equal(t, "ok", <-res2Ch)
		assert.Equal(t, int32(1), calls.Load())
		assert.Equal(t, 0, fg.waiters("k"))
	})

	t.Run("abandoning last waiter cancels flight", func(t *testing.T) {
		t.Parallel()

		var fg flightGroup
		started := make(chan struct{})
		flightCanceled := make(chan struct{})

		ctx, cancel := context.WithCancel(t.Context())
		errCh := make(chan error, 1)
		go func() {
			_, err := doFlight(ctx, &fg, "solo", func() (context.Context, context.CancelFunc) {
				return context.WithCancel(context.Background())
			}, func(flightCtx context.Context) (int, error) {
				close(started)
				<-flightCtx.Done()
				close(flightCanceled)

				return 0, flightCtx.Err()
			})
			errCh <- err
		}()

		<-started
		cancel()
		require.ErrorIs(t, <-errCh, context.Canceled)

		select {
		case <-flightCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("flight context was not canceled after last waiter abandoned")
		}
		assert.Equal(t, 0, fg.waiters("solo"))
	})
}

func TestSubRegistryOrderingIdempotentUnsubAndLegacySlot(t *testing.T) {
	t.Parallel()

	var (
		mu  sync.RWMutex
		reg subRegistry[func() string]
	)

	unsub1 := reg.subscribe(&mu, func() string { return "s1" })
	unsub2 := reg.subscribe(&mu, func() string { return "s2" })

	mu.Lock()
	reg.setLegacyLocked(func() string { return "leg1" }, true)
	mu.Unlock()

	collect := func() []string {
		mu.RLock()
		snap := reg.snapshotLocked()
		mu.RUnlock()

		out := make([]string, 0, len(snap))
		for _, fn := range snap {
			out = append(out, fn())
		}

		return out
	}

	assert.Equal(t, []string{"s1", "s2", "leg1"}, collect())

	// Replacing legacy callback drops leg1 and keeps s1, s2 intact.
	mu.Lock()
	reg.setLegacyLocked(func() string { return "leg2" }, true)
	mu.Unlock()
	assert.Equal(t, []string{"s1", "s2", "leg2"}, collect())

	// Clearing legacy callback drops leg2 only.
	mu.Lock()
	reg.setLegacyLocked(nil, false)
	mu.Unlock()
	assert.Equal(t, []string{"s1", "s2"}, collect())

	// Unsubscribe is idempotent.
	unsub1()
	unsub1()
	assert.Equal(t, []string{"s2"}, collect())

	unsub2()
	assert.Empty(t, collect())
}
