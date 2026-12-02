package workerpool_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/workerpool"
)

func TestReviewMAJ13AcquireChecksCanceledContext(t *testing.T) {
	t.Parallel()

	var localCalled atomic.Bool
	p := workerpool.NewWithLocalContext("echo", 2, func(_ context.Context, req []byte) []byte {
		localCalled.Store(true)

		return req
	})
	defer p.Close()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := p.Call(ctx, []byte("hello"))
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, localCalled.Load(), "canceled context must not invoke local handler")
	assert.Zero(t, p.Started(), "canceled context must not spawn workers")
}

func TestReviewMAJ13NewWithLocalContextPassesContext(t *testing.T) {
	t.Parallel()

	type ctxKey struct{}
	var seen any

	p := workerpool.NewWithLocalContext("echo", 0, func(ctx context.Context, req []byte) []byte {
		seen = ctx.Value(ctxKey{})

		return req
	})
	defer p.Close()

	ctx := context.WithValue(t.Context(), ctxKey{}, "marker")
	resp, err := p.Call(ctx, []byte("ping"))
	require.NoError(t, err)
	assert.Equal(t, []byte("ping"), resp)
	assert.Equal(t, "marker", seen)
}
