package catalog

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBorrowCachedTable(t *testing.T) {
	ref := TableRef{Table: "Item_fact"}
	_, ok := (*Store)(nil).BorrowCachedTable(ref)
	require.False(t, ok)
	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	s := newDiskOnlyStore(t, t.TempDir(), clock.Now)
	seedDiskTable(t, s, ref.Table, clock.Now())
	before := s.Stats()
	_, ok = s.BorrowCachedTable(ref)
	require.False(t, ok)
	require.Equal(t, before.GetTableCalls, s.Stats().GetTableCalls)
	require.Equal(t, before.DiskTableQueries, s.Stats().DiskTableQueries)
	require.False(t, s.IsAnyPending(ref))
	got, ok := s.BorrowTable(ref)
	require.True(t, ok)
	cached, ok := s.BorrowCachedTable(ref)
	require.True(t, ok)
	require.Same(t, got, cached)
	wrong := TableRef{Project: "PROJ", Dataset: "ds", Table: "ITEM_FACT"}
	_, ok = s.BorrowCachedTable(wrong)
	require.False(t, ok)
	_, ok = s.PeekTable(wrong)
	require.True(t, ok)
	s.PutTable(&TableMeta{Ref: TableRef{Table: "item_fact"}})
	_, ok = s.PeekTable(wrong)
	require.False(t, ok)
	_, ok = s.BorrowCachedTable(ref)
	require.True(t, ok)
	clock.Advance(s.ttlForProject("proj") + time.Second)
	_, ok = s.BorrowCachedTable(ref)
	require.False(t, ok)
}
