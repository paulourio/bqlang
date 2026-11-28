package linter_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/linter"
)

// cancelAfterCtx reports context.Canceled from its (k+1)-th Err call on, so a
// test can cancel a check at each of its checkpoints in turn.
type cancelAfterCtx struct {
	context.Context

	calls atomic.Int64
	k     int64
}

func (c *cancelAfterCtx) Err() error {
	if c.calls.Add(1) > c.k {
		return context.Canceled
	}

	return nil
}

// TestCheckNeverReturnsPartialFindingsOnCancel cancels a multi-statement check
// at every checkpoint. Each result must be the complete finding list or an
// error: the CLI caches a nil-error result and the language server publishes
// it, so a partial list would hide findings until the file changed.
func TestCheckNeverReturnsPartialFindingsOnCancel(t *testing.T) {
	t.Parallel()

	l, err := linter.New()
	require.NoError(t, err)

	src := strings.Repeat("select * from t where a = null;\n", 6) //nolint:unqueryvet // SQL test fixture
	opts := linter.CheckOptions{Filename: "q.sql"}

	full, err := l.Check(context.Background(), src, opts)
	require.NoError(t, err)

	lines := map[int]bool{}
	for _, d := range full {
		lines[d.Range.Start.Line] = true
	}
	require.GreaterOrEqual(t, len(lines), 6, "fixture needs findings on every statement")

	cancelled := 0
	for k := int64(0); ; k++ {
		ctx := &cancelAfterCtx{Context: context.Background(), k: k}
		got, err := l.Check(ctx, src, opts)
		if err == nil {
			require.Equal(t, full, got, "cancel after %d checkpoints returned partial findings", k)
			require.LessOrEqual(t, ctx.calls.Load(), k, "a completed check saw the cancellation")

			break
		}

		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, got)
		cancelled++
	}

	require.Greater(t, cancelled, 6, "expected a checkpoint per statement")
}
