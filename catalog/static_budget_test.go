package catalog

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestStaticBudgetReplacementAndExpiry(t *testing.T) {
	var log bytes.Buffer
	s := newDiskOnlyStore(t, "", time.Now, WithLogger(slog.New(slog.NewTextHandler(&log, nil))))
	s.maxMemTables = 2
	table := &TableMeta{Ref: TableRef{Project: "proj", Dataset: "ds", Table: "sample_fact"}, Schema: []ColumnMeta{{Name: "item_id", Type: "INT64"}}}
	s.PutTable(table)
	size := s.staticBytes
	require.Positive(t, size)
	require.NoError(t, s.StaticLimitError())
	s.maxStaticBytes = size * 2
	other := table.Clone()
	other.Ref.Table = "second_fact"
	s.PutTable(other)
	require.Equal(t, size*2, s.staticBytes)
	table.Schema[0].Description = "x"
	s.PutTable(table)
	require.Contains(t, log.String(), "max_bytes")
	require.ErrorContains(t, s.StaticLimitError(), "max_bytes")
	got, ok := s.PeekTable(table.Ref)
	require.True(t, ok)
	require.Empty(t, got.Schema[0].Description)
	s.maxStaticBytes++
	s.PutTable(table)
	require.Equal(t, size*2+1, s.staticBytes)
	s.maxStaticBytes = defaultMaxStaticBytes
	other.Ref.Table = "last_fact"
	s.PutTable(other)
	s.PruneExpired()
	require.Len(t, s.ListCachedTables(), 2)
	_, ok = s.GetTable(other.Ref)
	require.False(t, ok)
	s.mu.Lock()
	s.deleteMemEntryLocked(table.Ref.IdentityKey())
	s.mu.Unlock()
	require.Equal(t, size, s.staticBytes)
	s.PutTable(other)
	require.Len(t, s.ListCachedTables(), 2)
}

func TestSchemaRootBudgetAcrossDirectories(t *testing.T) {
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	root := t.TempDir()
	for i := range maxSchemaRoots + 1 {
		dir := filepath.Join(root, strconv.Itoa(i))
		require.NoError(t, os.Mkdir(dir, 0o750))
		if i >= maxSchemaRoots-1 {
			p := filepath.Join(dir, fmt.Sprintf("proj.ds.sample%d_fact.json", i))
			require.NoError(t, os.WriteFile(p, []byte(`[{"name":"item_id","type":"INT64"}]`), 0o600))
		}
		opts.SchemaDirs = append(opts.SchemaDirs, dir, dir)
	}
	var log bytes.Buffer
	s, err := NewStore(opts, WithLogger(slog.New(slog.NewTextHandler(&log, nil))))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	tables := s.ListCachedTables()
	require.Len(t, tables, 1)
	require.Equal(t, fmt.Sprintf("sample%d_fact", maxSchemaRoots-1), tables[0].Ref.Table)
	require.Contains(t, log.String(), "schema directory limit")
	require.ErrorContains(t, s.StaticLimitError(), "max_roots")
}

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

func TestLabeledSearchOnlyCopiesKeptCandidates(t *testing.T) {
	s := newDiskOnlyStore(t, "", time.Now)
	rows := make([]TableSummary, 1000)
	for i := range rows {
		rows[i] = TableSummary{Ref: TableRef{Project: "proj", Dataset: "ds", Table: fmt.Sprintf("sample_blue_%04d_fact", i)}, Labels: map[string]string{"shade": "blue"}}
	}
	req := SearchRequest{Query: "sb", Limit: 10, Kinds: []SearchObjectKind{SearchKindTable}}
	allocs := func(n int) float64 {
		s.PutTableList("proj", "ds", rows[:n])
		page := s.SearchCached(req)
		require.Len(t, page.Hits, 10)
		require.Equal(t, n > 10, page.Truncated)
		require.Equal(t, rows[0].Ref.Table, page.Hits[0].Name)
		page.Hits[0].Labels["shade"] = "red"
		result, _ := s.DiscoverTables(t.Context(), "proj", "ds", 0)
		require.Equal(t, "blue", result[0].Labels["shade"])
		result[0].Labels["shade"] = "green"
		require.Equal(t, "blue", s.SearchCached(req).Hits[0].Labels["shade"])
		return testing.AllocsPerRun(3, func() { _ = s.SearchCached(req) })
	}
	small, large := allocs(10), allocs(1000)
	t.Logf("10 labeled rows %.0f allocations, 1000 rows %.0f", small, large)
	require.Less(t, large, small+100)
}

func TestStaticStringsOwned(t *testing.T) {
	s := newDiskOnlyStore(t, "", time.Now)
	padded := "INT64" + strings.Repeat(" ", 1<<20)
	short := padded[:5]
	leaf := ColumnMeta{Name: short, Type: padded, PolicyTags: &PolicyTags{Names: []string{short}}, RangeElementType: &RangeElementType{Type: padded}}
	m := &TableMeta{
		Ref:         TableRef{Project: short, Dataset: short, Table: short},
		Description: short, Labels: map[string]string{short: short},
		Schema:             []ColumnMeta{{Name: short, Type: "STRUCT", Fields: []ColumnMeta{leaf}}},
		ExternalDataConfig: &ExternalDataConfiguration{SourceUris: []string{short}, Schema: &TableSchema{Fields: []ColumnMeta{{Name: short, Type: short}}}},
	}
	s.PutTable(m)
	require.NoError(t, s.StaticLimitError())
	got, ok := s.BorrowTable(m.Ref)
	require.True(t, ok)
	require.Less(t, s.staticBytes, int64(1<<20))
	check := func(value string) {
		t.Helper()
		require.Equal(t, short, value)
		require.NotSame(t, unsafe.StringData(short), unsafe.StringData(value))
	}
	check(got.Ref.Project)
	check(got.Description)
	for k, v := range got.Labels {
		check(k)
		check(v)
	}
	child := got.Schema[0].Fields[0]
	check(child.Name)
	check(child.Type)
	check(child.RangeElementType.Type)
	check(child.PolicyTags.Names[0])
	check(got.ExternalDataConfig.SourceUris[0])
	check(got.ExternalDataConfig.Schema.Fields[0].Type)
	require.Equal(t, padded, m.Schema[0].Fields[0].Type)
}

func TestStaticDepthBeforeClone(t *testing.T) {
	s := newDiskOnlyStore(t, "", time.Now)
	m := &TableMeta{Ref: TableRef{Table: "sample_fact"}}
	for range maxStaticDepth {
		m.Schema = []ColumnMeta{{Type: "STRUCT", Fields: m.Schema}}
	}
	s.PutTable(m)
	require.NoError(t, s.StaticLimitError())
	m.Schema = []ColumnMeta{{Type: "STRUCT", Fields: m.Schema}}
	s.PutTable(m)
	require.ErrorContains(t, s.StaticLimitError(), "max_depth")
}
