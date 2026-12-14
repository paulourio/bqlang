package lsp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

func TestDocumentTablesNestedCapacity(t *testing.T) {
	cols := make([]catalog.ColumnMeta, 10000)
	cols[0].Fields = make([]catalog.ColumnMeta, 10000)
	meta := &catalog.TableMeta{Schema: cols}
	budget := newColumnBudget()
	reserved := 0
	for i := range analysis.MaxDocumentExtraRefs {
		name, info, cut := budget.project(catalog.TableRef{Table: "wide"}, "", meta)
		require.Equal(t, "wide", name)
		require.True(t, cut)
		require.True(t, info.ColumnsTruncated)
		reserved += cap(info.Columns)
		if i < maxReplyColumns/maxTableMetaColumns {
			require.Len(t, info.Columns, 1)
			require.Len(t, info.Columns[0].Fields, maxTableMetaColumns-1)
			reserved += cap(info.Columns[0].Fields)
		} else {
			require.Empty(t, info.Columns)
		}
	}
	require.Equal(t, maxReplyColumns, reserved)
}

func TestDocumentTablesEncodedBounds(t *testing.T) {
	// Each NUL encodes as six bytes. Fill every string budget and then
	// exceed each by a byte. Measure the actual JSON of the accepted reply.
	budget := newColumnBudget()
	const entries = 64
	ref := catalog.TableRef{Table: strings.Repeat("\x00", maxReplyRefText/entries)}
	meta := &catalog.TableMeta{
		Type:   catalog.TableType(strings.Repeat("\x00", maxReplyMetaText/entries)),
		Schema: []catalog.ColumnMeta{{Name: "x", Type: strings.Repeat("\x00", maxReplyColumnText/entries-2), Mode: "y"}},
	}
	encoded := 0
	for range entries {
		name, info, cut := budget.project(ref, "", meta)
		require.False(t, cut)
		require.Equal(t, ref.Table, name)
		require.Len(t, info.Columns, 1)
		data, err := json.Marshal(ExtraTableEntry{Ref: name, Meta: info})
		require.NoError(t, err)
		encoded += len(data)
	}
	require.Less(t, encoded, maxReplyEncodedBytes)
	require.Greater(t, encoded, 59<<20)
	name, info, cut := budget.project(catalog.TableRef{Table: "a"}, "", nil)
	require.True(t, cut)
	require.Empty(t, name)
	require.Nil(t, info)
	info, cut = tableMetaInfo(&catalog.TableMeta{Type: "a"}, budget)
	require.True(t, cut)
	require.Nil(t, info)
	info, cut = tableMetaInfo(&catalog.TableMeta{Schema: []catalog.ColumnMeta{{Mode: "a"}}}, budget)
	require.True(t, cut)
	require.Empty(t, info.Columns)
}

func TestDocumentTablesOmittedMetadataLimit(t *testing.T) {
	budget := newColumnBudget()
	budget.omit = true
	meta := &catalog.TableMeta{
		TimePartitioning: &catalog.TimePartitioning{Type: "DAY", Field: "dt"},
		Clustering:       &catalog.ClusteringInfo{Fields: []string{strings.Repeat("k", maxReplyMetaText-len("timeDAYdt")-3)}},
	}
	info, cut := tableMetaInfo(meta, budget)
	require.False(t, cut)
	require.Len(t, info.Clustering, 1)
	require.Zero(t, budget.meta)
	meta.Clustering.Fields[0] += "k"
	budget = newColumnBudget()
	budget.omit = true
	info, cut = tableMetaInfo(meta, budget)
	require.True(t, cut)
	require.Nil(t, info)
}
