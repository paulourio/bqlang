package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	require.Nil(t, s.disk.db, "a current schema only needs the picker connection")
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

func TestPickerFirstReadMigratesVersion3(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
	seedDiskTable(t, writer, "synthetic_table", now)
	path := writer.disk.path()
	require.NoError(t, writer.Close())
	db, err := sql.Open(sqliteDriverName, path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DROP TABLE object_list_cache; DROP TABLE routine_list_entry_cache; DROP TABLE model_list_entry_cache; PRAGMA user_version = 3`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	s := newDiskOnlyStore(t, dir, func() time.Time { return now })
	r, err := s.OpenPickerReader(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	u := r.Names(t.Context(), SearchRequest{Query: "syntbl", Limit: 10})
	require.NoError(t, u.Err)
	require.Len(t, u.Hits, 1)
	assert.Equal(t, "synthetic_table", u.Hits[0].Name)
	assert.NotSame(t, s.disk.db, r.db)
	var version int
	require.NoError(t, r.db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&version))
	assert.Equal(t, catalogIndexSchemaVersion, version)
}

type cancelPickerScan struct {
	context.Context
	cancel context.CancelFunc
	store  *Store
	checks int
	locked bool
}

// Cancel from a context checkpoint in the scan so the test also checks whether
// a writer can acquire the store lock at that point.
func (c *cancelPickerScan) Err() error {
	c.checks++
	if c.checks == 16 {
		if c.store.mu.TryLock() {
			c.store.mu.Unlock()
		} else {
			c.locked = true
		}
		c.cancel()
	}
	return c.Context.Err()
}

func TestPickerNamesChecksCancellationDuringMemoryScan(t *testing.T) {
	s := fuzzyTestStore(t, "", time.Now())
	rows := make([]TableSummary, 2048)
	for i := range rows {
		rows[i] = TableSummary{Ref: TableRef{Project: "synthetic", Dataset: "book", Table: fmt.Sprintf("synthetic_report_%04d", i)}}
	}
	s.PutTableList("synthetic", "book", rows)
	r, err := s.OpenPickerReader(t.Context())
	require.NoError(t, err)
	defer r.Close()
	q := SearchRequest{Query: "srpt", Limit: 4, Kinds: []SearchObjectKind{SearchKindTable}}
	good := r.Names(t.Context(), q)
	require.NoError(t, good.Err)
	require.Len(t, good.Hits, 4)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scan := &cancelPickerScan{Context: ctx, cancel: cancel, store: s}
	got := r.Names(scan, q)
	require.ErrorIs(t, got.Err, context.Canceled)
	assert.False(t, scan.locked, "the checkpoint must run outside the store lock")
	assert.Empty(t, got.Hits)
}

func TestPickerMetadataAllowsWriterBetweenPages(t *testing.T) {
	s := fuzzyTestStore(t, "", time.Now())
	for i := range 2*pickerMemoryPageSize + 1 {
		s.PutTable(&TableMeta{Ref: TableRef{Project: "synthetic", Dataset: "book", Table: fmt.Sprintf("entry_%04d", i)}})
	}
	r, err := s.OpenPickerReader(t.Context())
	require.NoError(t, err)
	defer r.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	visits := 0
	_, err = r.WalkMetadata(ctx, func(m *TableMeta) bool {
		visits++
		if visits == pickerMemoryPageSize {
			if !s.mu.TryLock() {
				t.Error("metadata callback holds the store lock")
				return false
			}
			s.mu.Unlock()
			s.PutTable(&TableMeta{Ref: m.Ref, Description: "updated"})
		}
		if visits == pickerMemoryPageSize+1 {
			cancel()
		}
		return true
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, pickerMemoryPageSize+1, visits)
}
