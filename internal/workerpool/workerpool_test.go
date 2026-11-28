package workerpool_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/workerpool"
)

// TestMain turns the test binary into a worker when a pool starts it.
func TestMain(m *testing.M) {
	switch workerpool.Role() {
	case "echo":
		_ = workerpool.Serve(os.Stdin, os.Stdout, func(req []byte) []byte {
			switch {
			case string(req) == "die":
				os.Exit(3)
			case string(req) == "slow":
				time.Sleep(300 * time.Millisecond)
			case strings.HasPrefix(string(req), "work:"):
				time.Sleep(5 * time.Millisecond)
			}

			return append([]byte("echo:"), req...)
		})
		os.Exit(0)
	case "":
	default:
		os.Exit(2)
	}

	os.Exit(m.Run())
}

func TestPoolStartsWorkersOnlyWhenRequestsOverlap(t *testing.T) {
	t.Parallel()

	p := workerpool.New("echo", 4)
	t.Cleanup(p.Close)

	for i := range 5 {
		resp, err := p.Call(t.Context(), fmt.Appendf(nil, "r%d", i))
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("echo:r%d", i), string(resp))
	}

	assert.Equal(t, 1, p.Started(), "sequential calls reuse one worker")
}

func TestPoolRunsConcurrentRequestsUpToMax(t *testing.T) {
	t.Parallel()

	const maxWorkers = 3

	p := workerpool.New("echo", maxWorkers)
	t.Cleanup(p.Close)

	resps, errs := callConcurrently(t, p, 40, "r%d")
	for i := range 40 {
		require.NoError(t, errs[i])
		assert.Equal(t, fmt.Sprintf("echo:r%d", i), resps[i])
	}

	assert.LessOrEqual(t, p.Started(), maxWorkers)
	assert.GreaterOrEqual(t, p.Started(), 1)
}

func TestPoolReplacesAWorkerThatDies(t *testing.T) {
	t.Parallel()

	p := workerpool.New("echo", 1)
	t.Cleanup(p.Close)

	_, err := p.Call(t.Context(), []byte("die"))
	require.Error(t, err)
	require.NotErrorIs(t, err, workerpool.ErrUnavailable)

	resp, err := p.Call(t.Context(), []byte("again"))
	require.NoError(t, err)
	assert.Equal(t, "echo:again", string(resp))
	assert.Equal(t, 2, p.Started())
}

func TestPoolUnavailable(t *testing.T) {
	t.Parallel()

	empty := workerpool.New("echo", 0)
	_, err := empty.Call(t.Context(), []byte("x"))
	require.ErrorIs(t, err, workerpool.ErrUnavailable)

	closed := workerpool.New("echo", 2)
	closed.Close()
	_, err = closed.Call(t.Context(), []byte("x"))
	require.ErrorIs(t, err, workerpool.ErrUnavailable)
}

func TestPoolWaitHonorsContext(t *testing.T) {
	t.Parallel()

	p := workerpool.New("echo", 1)
	t.Cleanup(p.Close)

	slow := make(chan error, 1)
	go func() {
		_, err := p.Call(context.Background(), []byte("slow"))
		slow <- err
	}()

	// Wait until the slow request holds the only worker.
	for p.Started() == 0 {
		time.Sleep(time.Millisecond)
	}

	time.Sleep(50 * time.Millisecond)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	_, err := p.Call(ctx, []byte("waits"))
	require.ErrorIs(t, err, context.DeadlineExceeded)

	require.NoError(t, <-slow)

	resp, err := p.Call(t.Context(), []byte("after"))
	require.NoError(t, err)
	assert.Equal(t, "echo:after", string(resp))
	assert.Equal(t, 1, p.Started(), "the waiter gave up without starting or losing a worker")
}

func TestLocalSlotServesSequentialCallsWithoutWorkers(t *testing.T) {
	t.Parallel()

	p := workerpool.NewWithLocal("echo", 4, func(req []byte) []byte {
		return append([]byte("local:"), req...)
	})
	t.Cleanup(p.Close)

	for i := range 5 {
		resp, err := p.Call(t.Context(), fmt.Appendf(nil, "r%d", i))
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("local:r%d", i), string(resp))
	}

	assert.Zero(t, p.Started())
}

// TestLocalSlotSharesWorkWithWorkers checks that, with requests waiting, the
// local slot keeps taking them alongside the workers instead of idling.
func TestLocalSlotSharesWorkWithWorkers(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex

	local := 0
	p := workerpool.NewWithLocal("echo", 2, func(req []byte) []byte {
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		local++
		mu.Unlock()

		return append([]byte("echo:"), req...)
	})
	t.Cleanup(p.Close)

	// Workers and the local slot take the same 5 ms per request.
	resps, errs := callConcurrently(t, p, 60, "work:r%d")
	for i := range 60 {
		require.NoError(t, errs[i])
		assert.Equal(t, fmt.Sprintf("echo:work:r%d", i), resps[i])
	}

	assert.LessOrEqual(t, p.Started(), 2)
	assert.Positive(t, p.Started(), "requests overlapped, so workers should have started")
	assert.Greater(t, local, 10, "the local slot handled only %d of 60 requests", local)
}

func TestLocalSlotAloneWhenWorkersCannotStart(t *testing.T) {
	t.Parallel()

	p := workerpool.NewWithLocal("echo", 0, func(req []byte) []byte {
		time.Sleep(time.Millisecond)

		return append([]byte("local:"), req...)
	})
	t.Cleanup(p.Close)

	resps, errs := callConcurrently(t, p, 10, "r%d")
	for i := range 10 {
		require.NoError(t, errs[i])
		assert.Equal(t, fmt.Sprintf("local:r%d", i), resps[i])
	}

	assert.Zero(t, p.Started())
}

func TestSize(t *testing.T) {
	t.Parallel()

	assert.Equal(t, 3, workerpool.Size(3, 8, 16), "explicit request taken as given")
	assert.Equal(t, 8, workerpool.Size(0, 8, 16), "auto capped by maxAuto")
	assert.Equal(t, 4, workerpool.Size(0, 8, 4), "auto capped by CPUs")
	assert.Equal(t, 1, workerpool.Size(0, 8, 0), "never below one")
}

// callConcurrently makes n concurrent calls with requests fmt.Sprintf(format,
// i) and returns the responses and errors by index, for assertions on the
// test goroutine.
func callConcurrently(t *testing.T, p *workerpool.Pool, n int, format string) ([]string, []error) {
	t.Helper()

	resps := make([]string, n)
	errs := make([]error, n)

	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			b, err := p.Call(t.Context(), fmt.Appendf(nil, format, i))
			resps[i], errs[i] = string(b), err
		})
	}

	wg.Wait()

	return resps, errs
}
