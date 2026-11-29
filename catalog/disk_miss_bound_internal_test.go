package catalog

import (
	"bytes"
	"fmt"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func missingRefs(n int) []TableRef {
	refs := make([]TableRef, n)
	for i := range refs {
		refs[i] = TableRef{Project: "proj", Dataset: "ds", Table: fmt.Sprintf("missing_%d", i)}
	}

	return refs
}

// lookupPass looks up every ref once, as one analysis pass does, and returns
// the number of SQLite table queries it issued.
func lookupPass(t *testing.T, s *Store, refs []TableRef) uint64 {
	t.Helper()

	before := s.Stats().DiskTableQueries
	for _, ref := range refs {
		_, ok := s.GetTable(ref)
		require.False(t, ok, "%s is not in the disk cache", ref.FullName())
	}

	return s.Stats().DiskTableQueries - before
}

// TestDiskCacheMissRealClockQueriesOncePerTTLWindow runs on the real clock.
// Each missing table is queried once, then again only after diskMissTTL has
// passed since its miss was recorded, however many passes look it up. The
// upper bound uses the measured elapsed time, so a slow host widens it
// instead of failing the test.
func TestDiskCacheMissRealClockQueriesOncePerTTLWindow(t *testing.T) {
	t.Parallel()

	s := newDiskOnlyStore(t, t.TempDir(), time.Now)
	seedDiskTable(t, s, "present", time.Now())

	const passes = 20
	refs := missingRefs(50)

	start := time.Now()
	var queries uint64
	for range passes {
		queries += lookupPass(t, s, refs)
	}
	elapsed := time.Since(start)

	windows := 1 + uint64(elapsed/diskMissTTL)
	assert.GreaterOrEqual(t, queries, uint64(len(refs)))
	assert.LessOrEqual(t, queries, uint64(len(refs))*windows,
		"%d passes over %s issued more than one query per table per %s", passes, elapsed, diskMissTTL)
	assert.Equal(t, uint64(passes*len(refs)), s.Stats().GetTableCalls)
}

// TestDiskCacheMissMemoIsPerStore shows that two Stores sharing cache.db, as
// two processes do, each query a missing table once per TTL: one Store's
// misses and invalidations do not reach the other.
func TestDiskCacheMissMemoIsPerStore(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	a := newDiskOnlyStore(t, dir, clock.Now)
	b := newDiskOnlyStore(t, dir, clock.Now)
	seedDiskTable(t, a, "present", clock.Now())

	refs := missingRefs(10)
	assert.Equal(t, uint64(10), lookupPass(t, a, refs))
	assert.Equal(t, uint64(10), lookupPass(t, b, refs), "b keeps its own memo")
	assert.Zero(t, lookupPass(t, a, refs))
	assert.Zero(t, lookupPass(t, b, refs))

	a.ClearNegativeCache()
	assert.Equal(t, uint64(10), lookupPass(t, a, refs))
	assert.Zero(t, lookupPass(t, b, refs), "a's invalidation does not reach b")
}

// TestDiskCacheMissLocalWriteForgetsEveryMiss characterizes the cost of the
// generation scheme: a local disk write, such as a completed BigQuery fetch,
// forgets every remembered miss, so the next pass queries each missing table
// again. TestDiskCacheMissClearedByInvalidation relies on this to show rows
// from other processes at once.
// TestDiskCacheMissLocalWriteForgetsOnlyItsTable checks that a local disk
// write forgets the miss of the table it wrote, in any letter case, and keeps
// the other misses, so the next lookups query only that table.
func TestDiskCacheMissLocalWriteForgetsOnlyItsTable(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	s := newDiskOnlyStore(t, t.TempDir(), clock.Now)
	seedDiskTable(t, s, "present", clock.Now())

	refs := missingRefs(10)
	written := TableRef{Project: "proj", Dataset: "ds", Table: "written"}
	assert.Equal(t, uint64(10), lookupPass(t, s, refs))
	assert.Equal(t, uint64(1), lookupPass(t, s, []TableRef{written}))

	// The table is written in another letter case than it was looked up.
	s.writeDiskCache(&TableMeta{
		Ref:    TableRef{Project: "proj", Dataset: "ds", Table: "WRITTEN"},
		Type:   TableTypeTable,
		Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
	}, clock.Now())
	assert.Zero(t, lookupPass(t, s, refs), "a write of another table keeps every miss")

	before := s.Stats().DiskTableQueries
	_, ok := s.GetTable(written)
	assert.True(t, ok, "a write forgets the miss of its own table, whatever the letter case")
	assert.Equal(t, uint64(1), s.Stats().DiskTableQueries-before)
}

// TestDiskCacheMissMemoBound crosses maxDiskMisses within one pass. The
// control fills the memo exactly and stays quiet; one more distinct miss must
// neither forget the misses already recorded in the pass nor go unreported.
func TestDiskCacheMissMemoBound(t *testing.T) {
	t.Parallel()

	newStore := func(t *testing.T, clock *testClock) (*Store, *bytes.Buffer) {
		t.Helper()

		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
		s := newDiskOnlyStore(t, t.TempDir(), clock.Now, WithLogger(logger))
		seedDiskTable(t, s, "present", clock.Now())

		return s, &logs
	}

	t.Run("control at the limit", func(t *testing.T) {
		t.Parallel()

		clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
		s, logs := newStore(t, clock)
		refs := missingRefs(maxDiskMisses)

		assert.Equal(t, uint64(maxDiskMisses), lookupPass(t, s, refs))
		assert.Zero(t, lookupPass(t, s, refs), "every miss stays memoized")
		assert.Zero(t, s.Stats().DiskMissesNotMemoized)
		assert.Empty(t, logs.String())
	})

	t.Run("one past the limit", func(t *testing.T) {
		t.Parallel()

		clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
		s, logs := newStore(t, clock)
		refs := missingRefs(maxDiskMisses + 1)
		first, overflow := refs[:maxDiskMisses], refs[maxDiskMisses:]

		// One pass that references the first table again after the overflow.
		pass := append(append([]TableRef{}, refs...), refs[0])
		assert.Equal(t, uint64(maxDiskMisses+1), lookupPass(t, s, pass),
			"the first table is not queried twice in one pass")

		assert.Zero(t, lookupPass(t, s, first), "misses recorded before the limit stay memoized")
		assert.Equal(t, uint64(1), lookupPass(t, s, overflow), "a miss past the limit is queried again")
		assert.Equal(t, uint64(2), s.Stats().DiskMissesNotMemoized)
		assert.Contains(t, logs.String(), "limit="+strconv.Itoa(maxDiskMisses))
		assert.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("level=WARN")), "the warning is not repeated per lookup")

		// Once the recorded misses expire they make room, oldest first.
		clock.Advance(diskMissTTL)
		assert.Equal(t, uint64(1), lookupPass(t, s, overflow))
		assert.Zero(t, lookupPass(t, s, overflow), "the overflow miss is memoized once room is made")
		assert.Equal(t, uint64(2), s.Stats().DiskMissesNotMemoized)
	})
}

// TestDiskMissMemoRingWrapsAndDropsStaleSlots checks the ring bookkeeping:
// a key recorded again after it expired keeps one live entry, and expiring
// the older half of a full memo makes exactly that much room as the ring
// wraps around.
func TestDiskMissMemoRingWrapsAndDropsStaleSlots(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	var m diskMissMemo

	added, _ := m.add("a", t0)
	require.True(t, added)
	added, _ = m.add("a", t0.Add(diskMissTTL))
	require.True(t, added)
	assert.Equal(t, 1, m.n, "the expired slot for a was evicted")
	assert.Len(t, m.at, 1)
	m.reset()

	// Grow a wrapped ring: 10 slots expire, 10 new keys reuse them, then one
	// more key doubles the ring while head is not at index 0.
	for i := range minDiskMissRing {
		at := t0.Add(diskMissTTL / 2)
		if i < 10 {
			at = t0
		}

		added, _ = m.add("w_"+strconv.Itoa(i), at)
		require.True(t, added)
	}
	for i := range 11 {
		added, _ = m.add("x_"+strconv.Itoa(i), t0.Add(diskMissTTL))
		require.True(t, added)
	}
	require.Len(t, m.ring, 2*minDiskMissRing)
	assert.Equal(t, minDiskMissRing+1, m.n)
	for i := 10; i < minDiskMissRing; i++ {
		assert.True(t, m.fresh("w_"+strconv.Itoa(i), t0.Add(diskMissTTL)))
	}
	m.evictExpired(t0.Add(diskMissTTL / 2).Add(diskMissTTL))
	assert.Equal(t, 11, m.n, "eviction after growth follows record order")
	m.reset()

	const half = maxDiskMisses / 2
	for i := range maxDiskMisses {
		at := t0
		if i >= half {
			at = t0.Add(diskMissTTL / 2)
		}

		added, _ = m.add("old_"+strconv.Itoa(i), at)
		require.True(t, added)
	}

	t1 := t0.Add(diskMissTTL)
	for i := range half {
		added, _ = m.add("new_"+strconv.Itoa(i), t1)
		require.True(t, added, "slot %d freed by the expired half", i)
	}

	added, first := m.add("one_more", t1)
	assert.False(t, added)
	assert.True(t, first)
	assert.Equal(t, maxDiskMisses, m.n)
	assert.Len(t, m.at, maxDiskMisses)
	assert.False(t, m.fresh("old_0", t1))
	assert.True(t, m.fresh("old_"+strconv.Itoa(half), t1))
	assert.True(t, m.fresh("new_"+strconv.Itoa(half-1), t1))
}
