package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

// Reserve separate budgets so large schemas cannot crowd out references.
// JSON escapes each input byte to at most six bytes. Reserve 3 MiB for
// JSON structure (under 96 bytes per column and 512 per table), leaving
// another MiB for the RPC envelope in a 64 MiB frame. Count clustering
// punctuation too, since its array can contain arbitrarily many empty strings.
const (
	maxTableMetaColumns  = 1000
	maxReplyColumns      = 20000
	maxReplyColumnText   = 8 << 20
	maxReplyEncodedBytes = 63 << 20
	maxReplyMetaText     = 1 << 20
	maxReplyRefText      = 1 << 20

	// The unsigned conversion fails at compile time if the budgets overflow.
	_ = uint(maxReplyEncodedBytes - (3 << 20) - 6*(maxReplyColumnText+maxReplyMetaText+maxReplyRefText))
)

// columnBudget tracks what is left of the column bounds while a reply is
// built, in entry order: tables first, then extra.
type columnBudget struct {
	reply    int // columns left in the reply
	text     int // column string bytes left
	meta     int // other metadata bytes left
	refs     int // reference and role bytes left
	omit     bool
	table    int  // columns left in the current table
	cut      bool // current table was cut
	replyCut bool // reply-wide bound was reached; all later tables take zero columns
}

func newColumnBudget() *columnBudget {
	return &columnBudget{reply: maxReplyColumns, text: maxReplyColumnText, meta: maxReplyMetaText, refs: maxReplyRefText}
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

	n := len(c.Name) + len(c.Description) + len(c.Type) + len(c.Mode)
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
		budget.omit = params.OmitColumns

		for _, t := range res.Tables {
			ref, meta, cut := budget.project(t.Ref, string(t.Role), t.Meta)
			out.Truncated = out.Truncated || cut
			out.Tables = append(out.Tables, DocumentTableEntry{
				Ref: ref, Role: string(t.Role), Statement: t.Statement, Meta: meta,
			})
		}

		for _, t := range res.Extra {
			ref, meta, cut := budget.project(t.Ref, "", t.Meta)
			out.Truncated = out.Truncated || cut
			out.Extra = append(out.Extra, ExtraTableEntry{Ref: ref, Meta: meta})
		}

		return out, nil
	}, nil
}

// project keeps an entry even if its reference cannot fit. Check lengths
// before joining components, since large defaults can repeat across refs.
func (b *columnBudget) project(ref catalog.TableRef, role string, meta *catalog.TableMeta) (string, *TableMetaInfo, bool) {
	if len(ref.Project)+len(ref.Dataset)+len(ref.Table)+len(role) > b.refs {
		return "", nil, true
	}
	name := ref.FullName()
	if len(name)+len(role) > b.refs {
		return "", nil, true
	}
	b.refs -= len(name) + len(role)
	info, cut := tableMetaInfo(meta, b)
	return name, info, cut
}

func tableMetaInfo(meta *catalog.TableMeta, budget *columnBudget) (*TableMetaInfo, bool) {
	if meta == nil {
		return nil, false
	}

	partition := partitioningInfo(meta)
	n := len(meta.Type)
	if partition != nil {
		n += len(partition.Kind) + len(partition.Type) + len(partition.Field)
	}
	if meta.Clustering != nil {
		if len(meta.Clustering.Fields) > (budget.meta-n)/3 {
			return nil, true
		}
		for _, field := range meta.Clustering.Fields {
			n += len(field) + 3
			if n > budget.meta {
				return nil, true
			}
		}
	}
	if n > budget.meta {
		return nil, true
	}
	budget.meta -= n
	info := &TableMetaInfo{
		Type:                   string(meta.Type),
		Clustering:             clusteringFields(meta),
		RequirePartitionFilter: meta.RequirePartitionFilter || (meta.TimePartitioning != nil && meta.TimePartitioning.RequirePartitionFilter),
		Partitioning:           partition,
		NumRows:                flexInt(meta.NumRows),
		NumBytes:               flexInt(meta.NumBytes),
	}
	if budget.omit {
		return info, false
	}

	budget.table, budget.cut = maxTableMetaColumns, false
	info.Columns = tableColumns(meta.Schema, budget)
	info.ColumnsTruncated = budget.cut
	return info, info.ColumnsTruncated
}

// Measure the accepted prefix before allocating. Every nonempty child
// list has a parent column, so one counter per accepted column plus the
// root suffices. Reserving the remaining budget at every depth would
// charge the same space many times on wide, nested schemas.
func tableColumns(cols []catalog.ColumnMeta, budget *columnBudget) []TableColumnInfo {
	var sizes [maxTableMetaColumns + 1]int
	counts := countColumnLists(cols, budget, sizes[:0])
	return projectColumnList(cols, &counts)
}

func countColumnLists(cols []catalog.ColumnMeta, budget *columnBudget, counts []int) []int {
	level := len(counts)
	counts = append(counts, 0)
	for _, c := range cols {
		if !budget.take(c) {
			break
		}
		counts[level]++
		if len(c.Fields) > 0 {
			counts = countColumnLists(c.Fields, budget, counts)
			if budget.cut {
				break
			}
		}
	}
	return counts
}

func projectColumnList(cols []catalog.ColumnMeta, counts *[]int) []TableColumnInfo {
	n := (*counts)[0]
	*counts = (*counts)[1:]
	out := make([]TableColumnInfo, n)
	for i, c := range cols[:n] {
		out[i] = TableColumnInfo{Name: c.Name, Type: c.Type, Mode: string(c.Mode), Description: c.Description}
		if len(c.Fields) > 0 {
			out[i].Fields = projectColumnList(c.Fields, counts)
		}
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
