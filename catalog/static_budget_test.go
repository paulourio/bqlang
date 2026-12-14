package catalog

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTableIdentityAndOwnership(t *testing.T) {
	s := newDiskOnlyStore(t, t.TempDir(), time.Now)
	ref := TableRef{Project: "proj", Dataset: "ds", Table: "Item_fact"}
	meta := &TableMeta{Ref: ref, Schema: []ColumnMeta{{Name: "item_id", Type: "INT64"}}}
	s.disk.putTable(meta, time.Now())
	wrong := ref
	wrong.Table = "ITEM_fact"
	_, ok := s.BorrowTable(wrong)
	require.False(t, ok, "a differently cased SQLite row cannot satisfy a lookup")
	got, ok := s.GetTable(ref)
	require.True(t, ok)
	got.Schema[0].Name = "changed_id"
	s.ListCachedTables()[0].Schema[0].Name = "other_id"
	cached, ok := s.BorrowTable(ref)
	require.True(t, ok)
	require.Equal(t, "item_id", cached.Schema[0].Name)
	ref.Project = strings.ToUpper(ref.Project)
	_, ok = s.PeekTable(ref)
	require.True(t, ok)
	meta.Ref.Table = "item_fact"
	s.PutTable(meta)
	_, ok = s.GetTable(wrong)
	require.False(t, ok, "ambiguous spelling must not select an arbitrary table")
}
