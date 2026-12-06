package catalog

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPickerReadsColdSchemaWithoutWarmingStore(t *testing.T) {
	dir := t.TempDir()
	ref := TableRef{Project: "p", Dataset: "data", Table: "customers"}
	writer := newDiskOnlyStore(t, dir, time.Now)
	writer.disk.putTable(&TableMeta{Ref: ref, Type: "TABLE", Description: "customers", Schema: []ColumnMeta{{Name: "postcode", Type: "STRING"}}}, time.Now())
	s := newDiskOnlyStore(t, dir, time.Now)
	r, err := s.OpenPickerReader(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	found := false
	partial, err := r.WalkMetadata(t.Context(), func(m *TableMeta) bool {
		found = m.Ref == ref && len(m.Schema) == 1 && m.Schema[0].Name == "postcode"
		return true
	})
	if err != nil || partial || !found || len(s.ListCachedTables()) != 0 {
		t.Fatalf("found %v, partial %v, err %v, memory %d", found, partial, err, len(s.ListCachedTables()))
	}
	got := r.Names(t.Context(), SearchRequest{Query: "customers", Limit: 10})
	if got.Err != nil || len(got.Hits) != 1 {
		t.Fatalf("names: %+v", got)
	}
	fuzzy := r.Names(t.Context(), SearchRequest{Query: "cstmr", Limit: 10})
	if fuzzy.Err != nil || len(fuzzy.Hits) != 1 || fuzzy.Hits[0].Name != ref.Table {
		t.Fatalf("picker abbreviation: %+v", fuzzy)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = r.WalkMetadata(ctx, func(*TableMeta) bool { t.Fatal("called after cancellation"); return true })
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
