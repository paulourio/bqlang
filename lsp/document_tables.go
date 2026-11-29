package lsp

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

// maxTableMetaColumns caps the columns, nested fields included, that one
// table's metadata carries in bqpls/documentTables.
const maxTableMetaColumns = 1000

func (s *Server) handleDocumentTables(ctx context.Context, raw json.RawMessage) (any, *ResponseError) {
	params, rpcErr := decodeParams[DocumentTablesParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	res, err := s.engine.DocumentTables(ctx, params.TextDocument.URI, params.ExtraRefs)
	if errors.Is(err, analysis.ErrTooManyExtraRefs) {
		return nil, &ResponseError{Code: ErrCodeInvalidParams, Message: err.Error()}
	}

	if err != nil {
		return nil, mapAnalysisError(err)
	}

	out := DocumentTablesResult{
		Tables:    make([]DocumentTableEntry, 0, len(res.Tables)),
		Extra:     make([]ExtraTableEntry, 0, len(res.Extra)),
		Truncated: res.Truncated,
	}

	for _, t := range res.Tables {
		meta, cut := tableMetaInfo(t.Meta)
		out.Truncated = out.Truncated || cut
		out.Tables = append(out.Tables, DocumentTableEntry{
			Ref: t.Ref.FullName(), Role: string(t.Role), Statement: t.Statement, Meta: meta,
		})
	}

	for _, t := range res.Extra {
		meta, cut := tableMetaInfo(t.Meta)
		out.Truncated = out.Truncated || cut
		out.Extra = append(out.Extra, ExtraTableEntry{Ref: t.Ref.FullName(), Meta: meta})
	}

	return out, nil
}

// tableMetaInfo projects cached metadata onto the protocol shape and reports
// whether the column cap cut it.
func tableMetaInfo(meta *catalog.TableMeta) (*TableMetaInfo, bool) {
	if meta == nil {
		return nil, false
	}

	budget := maxTableMetaColumns
	info := &TableMetaInfo{
		Type:                   string(meta.Type),
		Columns:                tableColumns(meta.Schema, &budget),
		Clustering:             clusteringFields(meta),
		RequirePartitionFilter: meta.RequirePartitionFilter || (meta.TimePartitioning != nil && meta.TimePartitioning.RequirePartitionFilter),
		Partitioning:           partitioningInfo(meta),
		NumRows:                flexInt(meta.NumRows),
		NumBytes:               flexInt(meta.NumBytes),
	}
	info.ColumnsTruncated = budget < 0

	return info, info.ColumnsTruncated
}

// tableColumns converts cols depth first until budget runs out; a negative
// budget afterwards means some columns were left out.
func tableColumns(cols []catalog.ColumnMeta, budget *int) []TableColumnInfo {
	out := make([]TableColumnInfo, 0, len(cols))

	for _, c := range cols {
		if *budget <= 0 {
			*budget = -1

			break
		}

		*budget--
		col := TableColumnInfo{Name: c.Name, Type: c.Type, Mode: string(c.Mode), Description: c.Description}
		if len(c.Fields) > 0 {
			col.Fields = tableColumns(c.Fields, budget)
		}

		out = append(out, col)
	}

	return out
}

func partitioningInfo(meta *catalog.TableMeta) *TablePartitioningInfo {
	switch {
	case meta.TimePartitioning != nil && meta.TimePartitioning.Field != "":
		return &TablePartitioningInfo{Kind: "time", Type: meta.TimePartitioning.Type, Field: meta.TimePartitioning.Field}
	case meta.TimePartitioning != nil:
		return &TablePartitioningInfo{Kind: "ingestion", Type: meta.TimePartitioning.Type}
	case meta.RangePartitioning != nil:
		return &TablePartitioningInfo{Kind: "range", Field: meta.RangePartitioning.Field}
	default:
		return nil
	}
}

func clusteringFields(meta *catalog.TableMeta) []string {
	if meta.Clustering == nil {
		return nil
	}

	return append([]string(nil), meta.Clustering.Fields...)
}

func flexInt(v *catalog.FlexInt64) *int64 {
	if v == nil {
		return nil
	}

	n := int64(*v)

	return &n
}
