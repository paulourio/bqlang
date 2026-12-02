package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

// Bounds on the columns bqpls/documentTables returns, nested fields
// included. A table appears once per statement that names it, so the reply
// bounds hold for the whole reply. Each column's name and description bytes
// count against maxReplyColumnText, which keeps a reply of long schema-file
// descriptions under a client's frame limit (bqui's is 64 MiB): even if JSON
// escaping grew that text sixfold, it would stay under 48 MiB.
const (
	maxTableMetaColumns = 1000
	maxReplyColumns     = 20000
	maxReplyColumnText  = 8 << 20
)

// columnBudget tracks what is left of the column bounds while a reply is
// built, in entry order: tables first, then extra.
type columnBudget struct {
	reply    int  // columns left in the reply
	text     int  // name and description bytes left in the reply
	table    int  // columns left in the current table
	cut      bool // current table was cut
	replyCut bool // reply-wide bound was reached; all later tables take zero columns
}

func newColumnBudget() *columnBudget {
	return &columnBudget{reply: maxReplyColumns, text: maxReplyColumnText}
}

// take charges c to the budget, or reports false and marks the table cut
// when a bound would be crossed. Once a table is cut it takes no more;
// once a reply-wide bound is crossed, no later table takes any column either.
func (b *columnBudget) take(c catalog.ColumnMeta) bool {
	if b.replyCut {
		b.cut = true

		return false
	}

	if b.cut || b.table <= 0 {
		b.cut = true

		return false
	}

	n := len(c.Name) + len(c.Description)
	if b.reply <= 0 || b.text < n {
		b.cut = true
		b.replyCut = true

		return false
	}

	b.table--
	b.reply--
	b.text -= n

	return true
}

func (s *Server) prepareDocumentTables(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[DocumentTablesParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	if len(params.ExtraRefs) > analysis.MaxDocumentExtraRefs {
		return nil, &ResponseError{
			Code: ErrCodeInvalidParams,
			Message: fmt.Sprintf("%v: %d extra refs, the limit is %d",
				analysis.ErrTooManyExtraRefs, len(params.ExtraRefs), analysis.MaxDocumentExtraRefs),
		}
	}

	snap, err := s.engine.Snapshot(params.TextDocument.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		res, err := snap.DocumentTables(ctx, params.ExtraRefs)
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

		budget := newColumnBudget()
		if params.OmitColumns {
			budget = nil
		}

		for _, t := range res.Tables {
			meta, cut := tableMetaInfo(t.Meta, budget)
			out.Truncated = out.Truncated || cut
			out.Tables = append(out.Tables, DocumentTableEntry{
				Ref: t.Ref.FullName(), Role: string(t.Role), Statement: t.Statement, Meta: meta,
			})
		}

		for _, t := range res.Extra {
			meta, cut := tableMetaInfo(t.Meta, budget)
			out.Truncated = out.Truncated || cut
			out.Extra = append(out.Extra, ExtraTableEntry{Ref: t.Ref.FullName(), Meta: meta})
		}

		return out, nil
	}, nil
}

// tableMetaInfo projects cached metadata onto the protocol shape and reports
// whether a column bound cut it. A nil budget leaves the columns out, as
// omitColumns asks.
func tableMetaInfo(meta *catalog.TableMeta, budget *columnBudget) (*TableMetaInfo, bool) {
	if meta == nil {
		return nil, false
	}

	info := &TableMetaInfo{
		Type:                   string(meta.Type),
		Clustering:             clusteringFields(meta),
		RequirePartitionFilter: meta.RequirePartitionFilter || (meta.TimePartitioning != nil && meta.TimePartitioning.RequirePartitionFilter),
		Partitioning:           partitioningInfo(meta),
		NumRows:                flexInt(meta.NumRows),
		NumBytes:               flexInt(meta.NumBytes),
	}
	if budget == nil {
		return info, false
	}

	budget.table, budget.cut = maxTableMetaColumns, false
	info.Columns = tableColumns(meta.Schema, budget)
	info.ColumnsTruncated = budget.cut

	return info, info.ColumnsTruncated
}

// tableColumns converts cols depth first until a bound stops it, which
// budget.cut then reports.
func tableColumns(cols []catalog.ColumnMeta, budget *columnBudget) []TableColumnInfo {
	out := make([]TableColumnInfo, 0, len(cols))

	for _, c := range cols {
		if !budget.take(c) {
			break
		}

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
