package catalog

import (
	"fmt"
	"strings"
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

func TestCachedTableKeys(t *testing.T) {
	s := newDiskOnlyStore(t, "", time.Now)
	for _, ref := range []TableRef{
		{Project: "PrOj", Dataset: "ds", Table: strings.Repeat("X", 25)},
		{Project: "PrOj", Dataset: "ds", Table: strings.Repeat("X", 248)},
		{Project: "PrOj", Dataset: "ds", Table: strings.Repeat("X", 249)},
		{Project: "PRÖJ", Dataset: "Däta", Table: "Äbc"},
	} {
		s.PutTable(&TableMeta{Ref: ref})
		got, ok := s.BorrowCachedTable(ref)
		require.True(t, ok)
		folded := ref
		folded.Table = strings.ToLower(ref.Table)
		peek, ok := s.PeekTable(folded)
		require.True(t, ok)
		require.Same(t, got, peek)
		if fullNameLen(ref) <= tableRefStackBufLen && isASCIIString(ref.Project) {
			miss := ref
			miss.Table = "Z" + miss.Table[1:]
			require.Zero(t, testing.AllocsPerRun(10, func() { s.BorrowCachedTable(ref) }))
			require.Zero(t, testing.AllocsPerRun(10, func() { s.PeekTable(miss) }))
			require.Zero(t, testing.AllocsPerRun(10, func() { s.IsAnyPending(ref) }))
		}
	}
	for _, ref := range []TableRef{{Project: "PrOj", Table: "Item"}, {Project: "PrOj", Dataset: "Data"}, {Dataset: "Data", Table: "Item"}} {
		var buf [tableRefStackBufLen]byte
		require.Equal(t, ref.IdentityKey(), string(stackTableKey(buf[:0], ref, false)))
		require.Equal(t, ref.NormalizedKey(), string(stackTableKey(buf[:0], ref, true)))
	}
	s.mu.Lock()
	s.pending["proj.ds.Item"] = struct{}{}
	s.models.pending["proj.ds.model"] = struct{}{}
	s.routines.pending["proj.ds.routine"] = struct{}{}
	s.mu.Unlock()
	require.True(t, s.IsTableFetchPending(TableRef{Table: "Item"}))
	require.False(t, s.IsAnyPending(TableRef{Table: "item"}))
	require.True(t, s.IsAnyPending(TableRef{Table: "Model"}))
	require.True(t, s.IsAnyPending(TableRef{Table: "Routine"}))
}

func TestSearchMemoryLabelOwnership(t *testing.T) {
	plain, labeled := newDiskOnlyStore(t, "", time.Now), newDiskOnlyStore(t, "", time.Now)
	for i := range 500 {
		m := &TableMeta{Ref: TableRef{Table: fmt.Sprintf("sample_blue_%04d_fact", i)}}
		plain.PutTable(m)
		m.Labels = map[string]string{"shade": "blue"}
		labeled.PutTable(m)
	}
	for _, q := range []string{"sample", "sb"} {
		req := SearchRequest{Query: q, Limit: 10, Kinds: []SearchObjectKind{SearchKindTable}}
		page := labeled.SearchCached(req)
		require.Len(t, page.Hits, 10)
		hit := page.Hits[0]
		require.Equal(t, "blue", hit.Labels["shade"])
		hit.Labels["shade"] = "red"
		got, ok := labeled.BorrowCachedTable(TableRef{Table: hit.Name})
		require.True(t, ok)
		require.Equal(t, "blue", got.Labels["shade"])
		require.Equal(t, "blue", labeled.SearchCached(req).Hits[0].Labels["shade"])
		allocs := func(s *Store) float64 {
			return testing.AllocsPerRun(5, func() { s.SearchCached(req) })
		}
		require.Less(t, allocs(labeled), allocs(plain)+100)
	}
}

func TestDynamicMixedCaseCachedTable(t *testing.T) {
	s := newDiskOnlyStore(t, t.TempDir(), time.Now)
	ref := TableRef{Project: "PrOj", Dataset: "ds", Table: strings.Repeat("T", 60)}
	s.writeDiskCache(&TableMeta{Ref: ref}, time.Now())
	got, ok := s.BorrowTable(ref)
	require.True(t, ok)
	require.Equal(t, ref, got.Ref)
	require.Zero(t, testing.AllocsPerRun(10, func() {
		if cached, ok := s.PeekTable(ref); !ok || cached != got {
			t.Fatal("expected a borrowed dynamic table")
		}
	}))
	p := cacheTTLPolicy{baseTTL: time.Hour, projectTTLs: map[string]time.Duration{"proj": 2 * time.Hour}}
	require.Equal(t, 2*time.Hour, p.ttlForProject(" PrOj "))
	require.Equal(t, time.Hour, p.ttlForProject("Other"))
}
