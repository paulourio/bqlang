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
