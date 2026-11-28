package wasm

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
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

// TestParserOptionsCarryNoArenas guards the fix for unbounded WASM memory
// growth: options holding an arena make every parse allocate into it, and
// it is freed only with the options, which live for the whole process.
func TestParserOptionsCarryNoArenas(t *testing.T) {
	t.Parallel()

	require.NoError(t, Init())

	po, err := NewParserOptions()
	require.NoError(t, err)

	for name, opts := range map[string]*googlesql.ParserOptions{
		"wasm.NewParserOptions":       po,
		"bqlang.DefaultParserOptions": WithLockResult(bqlang.DefaultParserOptions),
	} {
		arenas, err := WithLockErr(opts.AllArenasAreInitialized)
		require.NoError(t, err)
		assert.False(t, arenas, "%s created arenas", name)

		_, err = WithLockErr(func() (*googlesql.ParserOutput, error) {
			return googlesql.ParseStatement("SELECT a FROM t", opts)
		})
		require.NoError(t, err)

		arenas, err = WithLockErr(opts.AllArenasAreInitialized)
		require.NoError(t, err)
		assert.False(t, arenas, "%s gained arenas from a parse", name)
	}
}

// TestParsedTreeOutlivesDroppedOutput checks that a statement node keeps its
// tree alive after the caller drops the ParserOutput. With arena-free
// options the tree lives in the output's own arena, so a node that did not
// keep the output reachable would read freed memory once other parses
// reuse it.
func TestParsedTreeOutlivesDroppedOutput(t *testing.T) {
	t.Parallel()

	require.NoError(t, Init())

	po, err := NewParserOptions()
	require.NoError(t, err)

	expr := "x"
	for i := range 40 {
		expr = fmt.Sprintf("COALESCE(%s, %d)", expr, i)
	}

	sql := "SELECT " + expr + " AS v FROM t"
	stmt, want := parseStatementAndDump(t, po, sql)

	for i := range 200 {
		runtime.GC()
		_, _ = parseStatementAndDump(t, po, fmt.Sprintf("SELECT %d AS a, '%s' AS b FROM u%d", i, strings.Repeat("z", i), i))
	}

	runtime.GC()
	runtime.GC()

	got, err := WithLockErr(func() (string, error) { return stmt.(interface{ DebugString(int32) (string, error) }).DebugString(0) })
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

// parseStatementAndDump parses sql, drops the ParserOutput, and returns the
// statement node with its DebugString taken while the output was alive.
func parseStatementAndDump(t *testing.T, po *googlesql.ParserOptions, sql string) (googlesql.ASTStatementNode, string) {
	t.Helper()

	type result struct {
		stmt googlesql.ASTStatementNode
		dump string
	}

	res, err := WithLockErr(func() (result, error) {
		out, err := googlesql.ParseStatement(sql, po)
		if err != nil {
			return result{}, err
		}

		stmt, err := out.Statement()
		if err != nil {
			return result{}, err
		}

		dump, err := stmt.(interface{ DebugString(int32) (string, error) }).DebugString(0)

		return result{stmt: stmt, dump: dump}, err
	})
	require.NoError(t, err)
	require.NotEmpty(t, res.dump)

	return res.stmt, res.dump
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
