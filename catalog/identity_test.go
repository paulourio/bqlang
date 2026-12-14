package catalog

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDistinctTableFetchAndWildcardKeys(t *testing.T) {
	ref := TableRef{Project: "proj", Dataset: "Demo", Table: "Item_01"}
	other := ref
	other.Table = "item_01"
	s := newDiskOnlyStore(t, t.TempDir(), time.Now)
	s.disk.putTable(&TableMeta{Ref: ref, Type: TableTypeTable}, time.Now())
	s.disk.deleteTable(other)
	_, ok := s.MatchWildcardTable("proj", "demo", "Item_")
	require.False(t, ok)
	_, ok = s.MatchWildcardTable("proj", "Demo", "item_")
	require.False(t, ok)
	meta, ok := s.MatchWildcardTable("proj", "Demo", "Item_")
	require.True(t, ok)
	require.Equal(t, ref, meta.Ref)
	_, ok = s.MatchWildcardTable("proj", "Demo", "item_")
	require.False(t, ok)
	_, ok = s.MatchWildcardTable("proj", "demo", "Item_")
	require.False(t, ok)
	s.mu.Lock()
	s.pending[ref.IdentityKey()] = struct{}{}
	s.mu.Unlock()
	require.True(t, s.IsTableFetchPending(ref))
	require.False(t, s.IsTableFetchPending(other))
}

func TestOverlayKeepsDistinctPersistentNames(t *testing.T) {
	o := &ScriptOverlay{tables: make(map[string]overlayTableEntry)}
	for _, name := range []string{"Item", "item"} {
		require.NoError(t, o.AddTableMeta(&TableMeta{Ref: TableRef{Project: "proj", Dataset: "demo", Table: name}}))
	}
	for _, name := range []string{"Item", "item"} {
		got, ok := o.lookup([]string{"demo", name}, "proj", "demo")
		require.True(t, ok)
		require.Equal(t, name, got.ref.Table)
	}
	require.True(t, o.RemoveTable([]string{"demo", "Item"}, "proj", "demo"))
	_, ok := o.lookup([]string{"Item"}, "proj", "demo")
	require.False(t, ok)
	_, ok = o.lookup([]string{"item"}, "proj", "demo")
	require.True(t, ok)
}

func TestWildcardRecheckOnlyEvictsExactShards(t *testing.T) {
	t.Parallel()
	clock := newTimesClock()
	s := newDiskOnlyStore(t, "", clock.now)
	refs := []TableRef{
		{Project: "proj", Dataset: "Demo", Table: "Item_01"},
		{Project: "proj", Dataset: "Demo", Table: "item_01"},
		{Project: "proj", Dataset: "demo", Table: "Item_01"},
	}
	s.mu.Lock()
	for _, ref := range refs {
		s.putLocked(&TableMeta{Ref: ref, Type: TableTypeTable}, clock.now(), false)
	}
	s.mu.Unlock()
	clock.advance(2 * time.Minute)
	ref := TableRef{Project: "PROJ", Dataset: "demo", Table: "item_*"}
	require.False(t, s.CanRecheckTable(ref, time.Minute))
	stats, err := s.RecheckTable(ref, time.Minute)
	require.NoError(t, err)
	require.Empty(t, stats)
	ref.Dataset = "Demo"
	require.True(t, s.CanRecheckTable(ref, time.Minute))
	stats, err = s.RecheckTable(ref, time.Minute)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Evicted)
	for i, shard := range refs {
		_, ok := s.BorrowTable(shard)
		require.Equal(t, i != 1, ok)
	}
}

// A lookup can observe a stale entry just before another fetch publishes
// its result and clears pending. No workers run here so the queue records
// exactly which follow-up requests the lookup would send.
func TestRefreshOvertakesStaleLookup(t *testing.T) {
	ref := TableRef{Project: "proj", Dataset: "demo", Table: "Item"}
	key := ref.IdentityKey()
	now := time.Now()
	for _, completed := range []bool{false, true} {
		s := &Store{
			now:     func() time.Time { return now },
			pending: make(map[string]struct{}),
			fetchCh: make(chan TableRef, 1),
			mem:     map[string]cacheEntry{key: {key: key, meta: &TableMeta{Ref: ref}, fetchedAt: now.Add(-time.Minute)}},
		}
		s.opts.BigQueryAPIEnabled = true
		s.refreshAt.Store(now.UnixNano())
		observed, ok := s.cachedTable(ref, false)
		require.True(t, ok)
		require.True(t, s.isStaleFetch(observed.fetchedAt))
		if completed {
			s.mem[key] = cacheEntry{key: key, meta: &TableMeta{Ref: ref}, fetchedAt: now}
		}
		s.enqueueFetchIfNeeded(ref)
		require.Equal(t, !completed, s.IsTableFetchPending(ref))
		require.Equal(t, !completed, len(s.fetchCh) > 0)
		if completed {
			stats, err := s.RefreshTable(ref)
			require.NoError(t, err)
			require.Equal(t, 1, stats.Queued, "an explicit refresh must still force a fetch")
		}
	}
}
