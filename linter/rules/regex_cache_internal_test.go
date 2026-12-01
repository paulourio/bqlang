package rules

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

func (c *boundedRegexCache) len() int {
	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()

	return n
}

func (c *boundedRegexCache) reset() {
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

//nolint:paralleltest // mutates package-level regex caches to verify exact capacity bounds.
func TestBoundedRegexCaches_UnderAndOverLimit(t *testing.T) {
	t.Run("sfaRegexCache", func(t *testing.T) {
		sfaRegexCache.reset()
		t.Cleanup(sfaRegexCache.reset)

		// Under-limit control: up to maxRegexCacheEntries are retained with cache hits.
		first := sfaCompileRegex("^pat_0$")
		require.NotNil(t, first)
		for i := 1; i < maxRegexCacheEntries; i++ {
			re := sfaCompileRegex(fmt.Sprintf("^pat_%d$", i))
			require.NotNil(t, re)
		}

		assert.Equal(t, maxRegexCacheEntries, sfaRegexCache.len())
		assert.Same(t, first, sfaCompileRegex("^pat_0$"), "under-limit entry must stay cached")

		// Over-limit crossing: inserting beyond maxRegexCacheEntries clears and bounds cache size.
		overflow := sfaCompileRegex("^pat_overflow$")
		require.NotNil(t, overflow)
		assert.LessOrEqual(t, sfaRegexCache.len(), maxRegexCacheEntries)
		assert.Equal(t, 1, sfaRegexCache.len())

		for i := range maxRegexCacheEntries + 200 {
			_ = sfaCompileRegex(fmt.Sprintf("^burst_%d$", i))
			assert.LessOrEqual(t, sfaRegexCache.len(), maxRegexCacheEntries)
		}

		assert.Nil(t, sfaCompileRegex("[invalid"))
	})

	t.Run("namingPatternCache", func(t *testing.T) {
		namingPatternCache.reset()
		t.Cleanup(namingPatternCache.reset)

		// Under-limit control: up to maxRegexCacheEntries are retained with cache hits.
		first := compileNamingPattern("^ds_0$")
		require.NotNil(t, first)
		for i := 1; i < maxRegexCacheEntries; i++ {
			re := compileNamingPattern(fmt.Sprintf("^ds_%d$", i))
			require.NotNil(t, re)
		}

		assert.Equal(t, maxRegexCacheEntries, namingPatternCache.len())
		assert.Same(t, first, compileNamingPattern("^ds_0$"), "under-limit entry must stay cached")

		// Over-limit crossing: cache clears on overflow and never exceeds maxRegexCacheEntries.
		overflow := compileNamingPattern("^ds_overflow$")
		require.NotNil(t, overflow)
		assert.LessOrEqual(t, namingPatternCache.len(), maxRegexCacheEntries)
		assert.Equal(t, 1, namingPatternCache.len())

		for i := range maxRegexCacheEntries + 200 {
			_ = compileNamingPattern(fmt.Sprintf("^burst_ds_%d$", i))
			assert.LessOrEqual(t, namingPatternCache.len(), maxRegexCacheEntries)
		}

		invalid := compileNamingPattern("[invalid")
		require.NotNil(t, invalid)
		assert.False(t, invalid.MatchString("anything"))
	})

	t.Run("concurrent access stays race-free and bounded", func(t *testing.T) {
		cache := newBoundedRegexCache(32)
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()

				for i := range 200 {
					re := cache.getOrCompile(fmt.Sprintf("^g%d_p%d$", id, i), nil)
					assert.NotNil(t, re)
					assert.LessOrEqual(t, cache.len(), 32)
				}
			}(g)
		}

		wg.Wait()
		assert.LessOrEqual(t, cache.len(), 32)
	})
}

func TestResolveDeleteLineOrSpan_CRLF(t *testing.T) {
	t.Parallel()

	sql := "WITH sorted AS (\r\n  SELECT user_id\r\n  FROM users\r\n  ORDER BY user_id\r\n)\r\n"
	idx := len("WITH sorted AS (\r\n  SELECT user_id\r\n  FROM users\r\n  ")
	span := syntax.ByteSpan{Start: idx, End: idx + len("ORDER BY user_id")}
	del := resolveDeleteLineOrSpan(sql, span)
	got := sql[:del.Start] + sql[del.End:]
	assert.Equal(t, "WITH sorted AS (\r\n  SELECT user_id\r\n  FROM users\r\n)\r\n", got)
}
