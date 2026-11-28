package wasm

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/catalog"
)

func TestWithLockSerialization(t *testing.T) {
	t.Parallel()

	const (
		workers    = 16
		iterations = 50
	)

	var (
		active atomic.Int32
		wg     sync.WaitGroup
	)
	errCh := make(chan error, workers*iterations)

	for w := range workers {
		wg.Go(func() {
			for i := range iterations {
				switch (w + i) % 3 {
				case 0:
					WithLock(func() {
						assert.Equal(t, int32(1), active.Add(1))
						active.Add(-1)
					})
				case 1:
					got := WithLockResult(func() int {
						assert.Equal(t, int32(1), active.Add(1))
						active.Add(-1)

						return i
					})
					assert.Equal(t, i, got)
				case 2:
					got, err := WithLockErr(func() (int, error) {
						assert.Equal(t, int32(1), active.Add(1))
						active.Add(-1)

						return w, nil
					})
					if err != nil {
						errCh <- err
					}
					assert.Equal(t, w, got)
				}
			}
		})
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(0), active.Load())
}

func TestWithLockNilAndPanicSafety(t *testing.T) {
	t.Parallel()

	assert.NotPanics(t, func() {
		WithLock(nil)
	})
	assert.Equal(t, 0, WithLockResult[int](nil))

	got, err := WithLockErr[int](nil)
	require.NoError(t, err)
	assert.Equal(t, 0, got)

	assert.Panics(t, func() {
		WithLock(func() {
			panic("boom")
		})
	})

	// Lock must be released after panic so subsequent calls succeed.
	called := false
	WithLock(func() {
		called = true
	})
	assert.True(t, called)

	errSentinel := errors.New("sentinel")
	val, retErr := WithLockErr(func() (string, error) {
		return "ok", errSentinel
	})
	require.ErrorIs(t, retErr, errSentinel)
	assert.Equal(t, "ok", val)
}

func TestNewParserOptions(t *testing.T) {
	t.Parallel()

	require.NoError(t, Init())

	po1, err := NewParserOptions()
	require.NoError(t, err)
	require.NotNil(t, po1)

	po2, err := NewParserOptions()
	require.NoError(t, err)
	require.NotNil(t, po2)
	assert.NotSame(t, po1, po2)

	// Default uses catalog.DefaultLSPLanguageOptions (e.g. RANGE<DATE>, UUID).
	stmt, err := WithLockErr(func() (googlesql.ASTStatementNode, error) {
		parsed, parseErr := googlesql.ParseStatement(
			"CREATE TABLE t (id UUID, r RANGE<DATE>)",
			po1,
		)
		if parseErr != nil {
			return nil, parseErr
		}

		return parsed.Statement()
	})
	require.NoError(t, err)
	require.NotNil(t, stmt)

	// Single override is accepted.
	lang1 := WithLockResult(bqlang.DefaultLanguageOptions)
	customPO, err := NewParserOptions(lang1)
	require.NoError(t, err)
	require.NotNil(t, customPO)

	// More than one override returns ErrTooManyLanguageOptions.
	langA := WithLockResult(bqlang.DefaultLanguageOptions)
	langB := WithLockResult(bqlang.DefaultLanguageOptions)
	_, err = NewParserOptions(langA, langB)
	require.ErrorIs(t, err, ErrTooManyLanguageOptions)
}

func TestNewAnalyzerOptions(t *testing.T) {
	t.Parallel()

	require.NoError(t, Init())

	ao, tf, err := NewAnalyzerOptions()
	require.NoError(t, err)
	require.NotNil(t, ao)
	require.NotNil(t, tf)

	// Verify BigQuery @@system variables, named undeclared parameters, and parse locations work.
	out, err := WithLockErr(func() (*googlesql.AnalyzerOutput, error) {
		cat, catErr := googlesql.NewSimpleCatalog("test_cat", tf)
		if catErr != nil {
			return nil, catErr
		}

		if addErr := cat.AddBuiltinFunctionsAndTypes(&googlesql.BuiltinFunctionOptions{
			LanguageOptions: catalog.DefaultLSPLanguageOptions(),
		}); addErr != nil {
			return nil, addErr
		}

		return googlesql.AnalyzeStatement("SELECT @@project_id, @named_param", ao, cat, tf)
	})
	require.NoError(t, err)
	require.NotNil(t, out)

	// Single override is accepted.
	lang1 := WithLockResult(bqlang.DefaultLanguageOptions)
	customAO, customTF, err := NewAnalyzerOptions(lang1)
	require.NoError(t, err)
	require.NotNil(t, customAO)
	require.NotNil(t, customTF)

	// More than one override returns ErrTooManyLanguageOptions.
	langA := WithLockResult(bqlang.DefaultLanguageOptions)
	langB := WithLockResult(bqlang.DefaultLanguageOptions)
	_, _, err = NewAnalyzerOptions(langA, langB)
	require.ErrorIs(t, err, ErrTooManyLanguageOptions)
}

func TestMaybeNudgeGC(t *testing.T) {
	before := ops.Load()
	for range DefaultGCOpsInterval {
		MaybeNudgeGC()
	}

	assert.Equal(t, before+DefaultGCOpsInterval, ops.Load())
	require.Eventually(t, func() bool {
		return !gcPending.Load()
	}, 5*time.Second, 5*time.Millisecond)
}
