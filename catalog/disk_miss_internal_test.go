package catalog

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestDiskCacheMissIsQueriedOncePerTTL(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	s := newDiskOnlyStore(t, t.TempDir(), clock.Now)
	seedDiskTable(t, s, "present", clock.Now())

	missing := TableRef{Project: "proj", Dataset: "ds", Table: "missing"}
	for range 100 {
		_, ok := s.GetTable(missing)
		require.False(t, ok)
	}

	assert.Equal(t, uint64(100), s.Stats().GetTableCalls)
	assert.Equal(t, uint64(1), s.Stats().DiskTableQueries)

	clock.Advance(diskMissTTL + time.Second)
	_, ok := s.GetTable(missing)
	require.False(t, ok)
	assert.Equal(t, uint64(2), s.Stats().DiskTableQueries, "an expired miss is queried again")
}

func TestDiskCacheMissSeesOtherProcessWriteAfterTTL(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	reader := newDiskOnlyStore(t, dir, clock.Now)
	writer := newDiskOnlyStore(t, dir, clock.Now)
	seedDiskTable(t, writer, "present", clock.Now())

	late := TableRef{Project: "proj", Dataset: "ds", Table: "late"}
	_, ok := reader.GetTable(late)
	require.False(t, ok)

	seedDiskTable(t, writer, "late", clock.Now())

	_, ok = reader.GetTable(late)
	assert.False(t, ok, "a row written by another Store stays hidden within the TTL")

	clock.Advance(diskMissTTL + time.Second)
	meta, ok := reader.GetTable(late)
	require.True(t, ok, "the row appears once the miss expires")
	assert.Equal(t, "late", meta.Ref.Table)
}

func TestDiskCacheMissClearedByInvalidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		invalidate func(s, writer *Store, now time.Time)
	}{
		{
			name: "ClearNegativeCache",
			invalidate: func(s, writer *Store, now time.Time) {
				seedDiskTable(t, writer, "late", now)
				s.ClearNegativeCache()
			},
		},
		{
			name: "RefreshAll",
			invalidate: func(s, writer *Store, now time.Time) {
				seedDiskTable(t, writer, "late", now)
				s.RefreshAll()
			},
		},
		{
			name: "RefreshTable",
			invalidate: func(s, writer *Store, now time.Time) {
				seedDiskTable(t, writer, "late", now)
				_, err := s.RefreshTable(TableRef{Project: "proj", Dataset: "ds", Table: "late"})
				require.NoError(t, err)
			},
		},
		{
			name: "writeDiskCache of the table",
			invalidate: func(s, _ *Store, now time.Time) {
				s.writeDiskCache(&TableMeta{
					Ref:    TableRef{Project: "proj", Dataset: "ds", Table: "late"},
					Type:   TableTypeTable,
					Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
				}, now)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
			reader := newDiskOnlyStore(t, dir, clock.Now)
			writer := newDiskOnlyStore(t, dir, clock.Now)
			seedDiskTable(t, writer, "present", clock.Now())

			late := TableRef{Project: "proj", Dataset: "ds", Table: "late"}
			_, ok := reader.GetTable(late)
			require.False(t, ok)

			tc.invalidate(reader, writer, clock.Now())

			_, ok = reader.GetTable(late)
			assert.True(t, ok, "invalidation makes the new row visible immediately")
		})
	}
}

// TestDiskCacheMissKeptByWriteOfAnotherTable is the control for
// TestDiskCacheMissClearedByInvalidation: a local write of an unrelated
// table cannot answer the miss, so another process's row for the missed
// table appears only when the miss expires.
func TestDiskCacheMissKeptByWriteOfAnotherTable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	reader := newDiskOnlyStore(t, dir, clock.Now)
	writer := newDiskOnlyStore(t, dir, clock.Now)
	seedDiskTable(t, writer, "present", clock.Now())

	late := TableRef{Project: "proj", Dataset: "ds", Table: "late"}
	_, ok := reader.GetTable(late)
	require.False(t, ok)

	seedDiskTable(t, writer, "late", clock.Now())
	reader.writeDiskCache(&TableMeta{
		Ref:    TableRef{Project: "proj", Dataset: "ds", Table: "other"},
		Type:   TableTypeTable,
		Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
	}, clock.Now())

	_, ok = reader.GetTable(late)
	assert.False(t, ok, "the miss outlives a write of another table")

	clock.Advance(diskMissTTL + time.Second)
	_, ok = reader.GetTable(late)
	assert.True(t, ok, "the row appears once the miss expires")
}

func TestPutTableClearsDiskMiss(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	s := newDiskOnlyStore(t, t.TempDir(), clock.Now)
	seedDiskTable(t, s, "present", clock.Now())

	missing := TableRef{Project: "proj", Dataset: "ds", Table: "missing"}
	_, ok := s.GetTable(missing)
	require.False(t, ok)

	s.PutTable(&TableMeta{Ref: missing, Schema: []ColumnMeta{{Name: "id", Type: "INT64"}}})
	_, ok = s.GetTable(missing)
	assert.True(t, ok)
}

func TestDiskCaseMiss(t *testing.T) {
	ref := TableRef{Project: "proj", Dataset: "ds", Table: "Item_fact"}
	wrong := TableRef{Project: "proj", Dataset: "ds", Table: "item_fact"}
	for _, mode := range []string{"exact", "folded", "expiry", "write"} {
		t.Run(mode, func(t *testing.T) {
			clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
			s := newDiskOnlyStore(t, t.TempDir(), clock.Now)
			seedDiskTable(t, s, ref.Table, clock.Now())
			for _, r := range []TableRef{wrong, wrong, {Project: "PROJ", Dataset: "DS", Table: ref.Table}} {
				_, ok := s.BorrowTable(r)
				require.False(t, ok)
			}
			require.EqualValues(t, 1, s.Stats().DiskTableQueries)
			require.Empty(t, s.ListCachedTables())
			switch mode {
			case "exact":
				got, ok := s.BorrowTable(ref)
				require.True(t, ok)
				require.Equal(t, ref, got.Ref)
			case "folded":
				got, ok := s.GetTable(wrong)
				require.True(t, ok)
				require.Equal(t, ref, got.Ref)
			case "expiry":
				clock.Advance(diskMissTTL)
				_, ok := s.BorrowTable(wrong)
				require.False(t, ok)
			case "write":
				s.writeDiskCache(&TableMeta{Ref: TableRef{Project: "proj", Dataset: "ds", Table: "other_fact"}}, clock.Now())
				_, ok := s.BorrowTable(wrong)
				require.False(t, ok)
				require.EqualValues(t, 1, s.Stats().DiskTableQueries)
				gen := s.diskGeneration()
				s.writeDiskCache(&TableMeta{Ref: wrong}, clock.Now())
				s.recordDiskMiss(diskMissKey(wrong), gen, clock.Now(), ref)
				got, ok := s.BorrowTable(wrong)
				require.True(t, ok)
				require.Equal(t, wrong, got.Ref)
			}
			require.EqualValues(t, 2, s.Stats().DiskTableQueries)
		})
	}
}
