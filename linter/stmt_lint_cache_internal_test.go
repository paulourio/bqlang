package linter

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"weak"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/linter/rules"
)

func TestStmtLintCacheHitMissAndClear(t *testing.T) {
	t.Parallel()

	l, err := New(WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	src0 := strings.Join([]string{
		"SELECT a AS a FROM t1;",
		"SELECT b AS b FROM t2;",
		"SELECT c AS c FROM t3;",
	}, "\n") + "\n"

	// Insert a newline inside statement 1 so statements 2 and 3 shift lines
	// and bytes while remaining unchanged.
	src1 := strings.Join([]string{
		"SELECT\n  a AS a FROM t1;",
		"SELECT b AS b FROM t2;",
		"SELECT c AS c FROM t3;",
	}, "\n") + "\n"

	ctx := t.Context()
	p0, err := l.ParseInput(ctx, src0, CheckOptions{Filename: "q.sql"})
	require.NoError(t, err)
	in0, err := l.AnalyzeParsed(ctx, p0, nil)
	require.NoError(t, err)

	p1, err := l.ParseInput(ctx, src1, CheckOptions{Filename: "q.sql"})
	require.NoError(t, err)
	in1, err := l.AnalyzeParsed(ctx, p1, nil)
	require.NoError(t, err)

	d0, err := l.CheckPrepared(ctx, in0)
	require.NoError(t, err)
	require.NotEmpty(t, d0)

	entries, totalBytes, hits, misses := l.stmtLint.stats()
	assert.Equal(t, 3, entries)
	assert.Positive(t, totalBytes)
	assert.Equal(t, uint64(0), hits)
	assert.Equal(t, uint64(3), misses)

	d1, err := l.CheckPrepared(ctx, in1)
	require.NoError(t, err)
	require.NotEmpty(t, d1)

	entries, totalBytes, hits, misses = l.stmtLint.stats()
	assert.Equal(t, 4, entries)
	assert.Positive(t, totalBytes)
	assert.Equal(t, uint64(2), hits, "statements 2 and 3 must hit cache despite shifted lines/offsets")
	assert.Equal(t, uint64(4), misses, "only edited statement 1 should miss")

	// Cold reference must match d1 identically.
	cold, err := New(WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cold.Close() })

	want1, err := cold.CheckPrepared(ctx, in1)
	require.NoError(t, err)
	assert.Equal(t, want1, d1)

	// ClearStatementCache must release all retained entries and bytes.
	l.ClearStatementCache()
	entries, totalBytes, _, _ = l.stmtLint.stats()
	assert.Equal(t, 0, entries)
	assert.Equal(t, int64(0), totalBytes)

	// Re-checking after clear must still match cold reference identically.
	d1AfterClear, err := l.CheckPrepared(ctx, in1)
	require.NoError(t, err)
	assert.Equal(t, want1, d1AfterClear)

	// ResetCaches clears both statement cache and rule-table cache.
	l.ResetCaches()
	entries, totalBytes, _, _ = l.stmtLint.stats()
	assert.Equal(t, 0, entries)
	assert.Equal(t, int64(0), totalBytes)
}

func TestStmtLintCacheEvictionBounds(t *testing.T) {
	t.Parallel()

	t.Run("max_entries_bound", func(t *testing.T) {
		t.Parallel()

		l, err := New(WithResolve(bqconfig.ResolveModeFalse))
		require.NoError(t, err)
		l.stmtLint.maxEntries = 4
		l.stmtLint.maxBytes = defaultStmtLintCacheMaxBytes

		cold, err := New(WithResolve(bqconfig.ResolveModeFalse))
		require.NoError(t, err)

		var sb strings.Builder
		for i := range 20 {
			fmt.Fprintf(&sb, "SELECT col_%d AS col_%d FROM tbl_%d;\n", i, i, i)
		}

		src := sb.String()
		got, err := l.Check(t.Context(), src, CheckOptions{Filename: "evict_entries.sql"})
		require.NoError(t, err)

		want, err := cold.Check(t.Context(), src, CheckOptions{Filename: "evict_entries.sql"})
		require.NoError(t, err)
		assert.Equal(t, want, got)

		entries, totalBytes, _, _ := l.stmtLint.stats()
		assert.LessOrEqual(t, entries, 4)
		assert.LessOrEqual(t, totalBytes, defaultStmtLintCacheMaxBytes)
	})

	t.Run("max_bytes_bound", func(t *testing.T) {
		t.Parallel()

		const byteCap int64 = 4096
		l, err := New(WithResolve(bqconfig.ResolveModeFalse))
		require.NoError(t, err)
		l.stmtLint.maxEntries = 1000
		l.stmtLint.maxBytes = byteCap

		cold, err := New(WithResolve(bqconfig.ResolveModeFalse))
		require.NoError(t, err)

		var sb strings.Builder
		for i := range 30 {
			fmt.Fprintf(&sb, "SELECT col_%d AS col_%d, x_%d AS x_%d FROM tbl_%d;\n", i, i, i, i, i)
		}

		src := sb.String()
		got, err := l.Check(t.Context(), src, CheckOptions{Filename: "evict_bytes.sql"})
		require.NoError(t, err)

		want, err := cold.Check(t.Context(), src, CheckOptions{Filename: "evict_bytes.sql"})
		require.NoError(t, err)
		assert.Equal(t, want, got)

		entries, totalBytes, _, _ := l.stmtLint.stats()
		assert.LessOrEqual(t, totalBytes, byteCap)
		assert.Positive(t, entries)
		assert.Less(t, entries, 30, "byte cap must evict older entries")
	})

	t.Run("weak_pointer_does_not_pin_flat_resolved", func(t *testing.T) {
		t.Parallel()

		var cache stmtLintCache
		wp := func() weak.Pointer[sqlir.FlatResolved] {
			fr := &sqlir.FlatResolved{SQL: "SELECT 1"}
			w := weak.Make(fr)
			key := stmtLintCacheKey{
				digest:    [32]byte{1, 2, 3},
				resolved0: w,
			}
			cache.put(key, []*sqlir.FlatResolved{fr}, []rules.Finding{{Code: "AL09", Message: "test"}})

			// Live object must hit.
			got, ok := cache.get(key, []*sqlir.FlatResolved{fr})
			require.True(t, ok)
			require.Len(t, got, 1)

			return w
		}()

		// After fr leaves scope, weak.Pointer in cache must not prevent GC.
		for range 10 {
			runtime.GC()
			if wp.Value() == nil {
				break
			}
		}

		assert.Nil(t, wp.Value(), "stmtLintCache must not strongly retain FlatResolved")
	})
}

func TestStmtLintCacheConcurrentAccess(t *testing.T) {
	t.Parallel()

	l, err := New(WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	l.stmtLint.maxEntries = 8
	l.stmtLint.maxBytes = 4096

	ctx := t.Context()
	inputs := make([]PreparedInput, 6)
	want := make([][]Diagnostic, 6)

	for i := range inputs {
		src := fmt.Sprintf("SELECT a_%d AS a_%d FROM t_%d;\nSELECT b AS b FROM shared;\n", i, i, i)
		p, pErr := l.ParseInput(ctx, src, CheckOptions{Filename: "race.sql"})
		require.NoError(t, pErr)
		in, aErr := l.AnalyzeParsed(ctx, p, nil)
		require.NoError(t, aErr)
		inputs[i] = in

		cold, cErr := New(WithResolve(bqconfig.ResolveModeFalse))
		require.NoError(t, cErr)
		want[i], cErr = cold.CheckPrepared(ctx, in)
		require.NoError(t, cErr)
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()

			for iter := range 25 {
				idx := (worker + iter) % len(inputs)
				got, cErr := l.CheckPrepared(ctx, inputs[idx])
				assert.NoError(t, cErr)
				assert.Equal(t, want[idx], got)

				if worker == 0 && iter%7 == 0 {
					l.ClearStatementCache()
				}
			}
		}(g)
	}

	wg.Wait()
}
