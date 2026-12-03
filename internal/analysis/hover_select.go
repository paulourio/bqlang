package analysis

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
)

// maxSelectHoverFields bounds the column table of a SELECT hover. A
// SELECT * over a wide table lists the first ones and says how many more.
const maxSelectHoverFields = 50

// selectHoverField is one column of a SELECT's result, or one field of the
// STRUCT it produces.
type selectHoverField struct {
	name string
	typ  string
}

// hoverSelectKeywordFlat describes what the SELECT whose keyword is at localOff
// produces: its columns, the STRUCT of SELECT AS STRUCT, the value type of
// SELECT AS VALUE, and, when the SELECT is the whole query of a subquery
// expression, the type of that expression, such as ARRAY<...> for
// ARRAY(SELECT ...). A SELECT that is one input of a set operation shows
// its own columns. It returns nil when the cursor is not on a SELECT
// keyword or the statement did not resolve.
func hoverSelectKeywordFlat(snap *DocumentSnapshot, st *AnalyzedStatement, fr *sqlir.FlatResolved, localOff int) *Hover {
	if fr == nil || st.FlatAST == nil {
		return nil
	}

	selID, s, e, ok := selectAtKeywordFlat(st.FlatAST, st.SQL, localOff)
	if !ok {
		return nil
	}

	ctx := selectContextOfFlat(st.FlatAST, selID)

	var (
		colIDs []int32
		sub    *sqlir.SubqueryInfo
	)

	switch {
	case ctx.setOp != sqlir.InvalidNode:
		// The scans of set operation branches carry no source range, so
		// the branch is found by its position among the inputs.
		colIDs, ok = setOperationBranchColumnsFlat(st.FlatAST, fr, ctx.setOp, ctx.branch)
	case ctx.subquery != sqlir.InvalidNode:
		sub = subqueryExprAtFlat(st.FlatAST, fr, ctx.query)
		if sub == nil {
			return nil
		}

		// IN and LIKE compare with the SELECT's column, so the card shows
		// it next to the BOOL the expression yields.
		if cols, found := smallestScanCoveringFlat(fr, s, e); found {
			colIDs = cols
		}
	default:
		colIDs, ok = smallestScanCoveringFlat(fr, s, e)
	}

	if !ok {
		return nil
	}

	md := renderSelectHoverFlat(fr, selectAsModeFlat(st.FlatAST, selID), colIDs, sub)
	if md == "" {
		return nil
	}

	return makeHoverAtLocalSpan(snap, st, md, s, s+len("SELECT"))
}

// selectContextFlat places a SELECT within its FlatAST query: as one input of a
// set operation, as the whole query of a subquery expression, or neither.
type selectContextFlat struct {
	setOp    uint32
	branch   int
	subquery uint32
	query    uint32
}

func emptySelectContextFlat() selectContextFlat {
	return selectContextFlat{
		setOp:    sqlir.InvalidNode,
		subquery: sqlir.InvalidNode,
		query:    sqlir.InvalidNode,
	}
}

// selectContextOfFlat climbs from selID through the queries that consist of it,
// as parentheses and a trailing ORDER BY or LIMIT add, to the node that
// gives it a context.
func selectContextOfFlat(flat *sqlir.FlatAST, selID uint32) selectContextFlat {
	cur := selID
	for range 64 {
		parent := flat.Nodes[cur].Parent
		if parent == sqlir.InvalidNode {
			return emptySelectContextFlat()
		}

		switch flat.Kind(parent) {
		case googlesql.ASTNodeKindAstQuery:
			if !isQueryExprChild(flat, parent, cur) {
				return emptySelectContextFlat()
			}

			cur = parent
		case googlesql.ASTNodeKindAstSetOperation:
			if i, ok := setOperationInputIndexFlat(flat, parent, cur); ok {
				return selectContextFlat{
					setOp:    parent,
					branch:   i,
					subquery: sqlir.InvalidNode,
					query:    sqlir.InvalidNode,
				}
			}

			return emptySelectContextFlat()
		case googlesql.ASTNodeKindAstExpressionSubquery, googlesql.ASTNodeKindAstInExpression:
			return selectContextFlat{
				setOp:    sqlir.InvalidNode,
				subquery: parent,
				query:    cur,
			}
		default:
			return emptySelectContextFlat()
		}
	}

	return emptySelectContextFlat()
}

func isQueryExprChild(flat *sqlir.FlatAST, queryID, childID uint32) bool {
	// The query_expr of an ASTQuery is its first child that is not ASTWithClause.
	for c := flat.Nodes[queryID].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if flat.Kind(c) == googlesql.ASTNodeKindAstWithClause {
			continue
		}

		return c == childID
	}

	return false
}

func setOperationInputIndexFlat(flat *sqlir.FlatAST, opID, inputID uint32) (int, bool) {
	idx := 0
	for c := flat.Nodes[opID].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if flat.Kind(c) == googlesql.ASTNodeKindAstSetOperationMetadataList {
			continue
		}

		if c == inputID {
			return idx, true
		}

		idx++
	}

	return 0, false
}

// setOperationBranchColumnsFlat returns the column IDs of input branch of the
// resolved set operation that opID parsed to, matched by source range.
func setOperationBranchColumnsFlat(flat *sqlir.FlatAST, fr *sqlir.FlatResolved, opID uint32, branch int) ([]int32, bool) {
	s, e, ok := flat.NodeSpan(opID)
	if !ok {
		return nil, false
	}

	for i := range fr.SetOps {
		so := &fr.SetOps[i]
		if int(so.NodeIdx) >= len(fr.Exprs) {
			continue
		}

		expr := fr.Exprs[so.NodeIdx]
		if int(expr.Start) != s || int(expr.End) != e {
			continue
		}

		if branch < 0 || branch >= len(so.InputColIDLists) || len(so.InputColIDLists[branch]) == 0 {
			return nil, false
		}

		return so.InputColIDLists[branch], true
	}

	return nil, false
}

// selectAsModeFlat returns "STRUCT" for SELECT AS STRUCT, "VALUE" for SELECT AS
// VALUE, "TYPE" for SELECT AS <type name>, and "" otherwise.
func selectAsModeFlat(flat *sqlir.FlatAST, selID uint32) string {
	asID := flat.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs)
	if asID == sqlir.InvalidNode {
		return ""
	}

	payload := strings.ToUpper(flat.Payload(asID))
	switch {
	case strings.Contains(payload, "STRUCT"):
		return "STRUCT"
	case strings.Contains(payload, "VALUE"):
		return "VALUE"
	case payload != "":
		return "TYPE"
	}

	if flat.ChildByKind(asID, googlesql.ASTNodeKindAstPathExpression) != sqlir.InvalidNode {
		return "TYPE"
	}

	upper := strings.ToUpper(strings.TrimSpace(flat.Text(asID)))
	switch {
	case strings.HasSuffix(upper, "STRUCT"):
		return "STRUCT"
	case strings.HasSuffix(upper, "VALUE"):
		return "VALUE"
	default:
		return "TYPE"
	}
}

// smallestScanCoveringFlat returns the output column IDs of the innermost
// resolved scan whose parse range covers [s, e).
func smallestScanCoveringFlat(fr *sqlir.FlatResolved, s, e int) ([]int32, bool) {
	var (
		best    []int32
		bestLen = int(^uint(0) >> 1)
		found   bool
	)

	for i := range fr.ScanOutputs {
		so := fr.ScanOutputs[i]
		if int(so.NodeIdx) >= len(fr.Exprs) {
			continue
		}

		expr := fr.Exprs[so.NodeIdx]
		if expr.Start >= expr.End {
			continue
		}

		ns, ne := int(expr.Start), int(expr.End)
		if ns <= s && ne >= e && ne-ns < bestLen {
			end := uint64(so.ColStart) + uint64(so.ColLen)
			if end <= uint64(len(fr.ScanColIDs)) {
				best = fr.ScanColIDs[so.ColStart:end]
				bestLen = ne - ns
				found = true
			}
		}
	}

	return best, found
}

// subqueryExprAtFlat returns the resolved subquery expression whose query is
// the FlatAST query qID, matched by source range, or nil.
func subqueryExprAtFlat(flat *sqlir.FlatAST, fr *sqlir.FlatResolved, qID uint32) *sqlir.SubqueryInfo {
	s, e, ok := flat.NodeSpan(qID)
	if !ok {
		return nil
	}

	for i := range fr.Subqueries {
		sq := &fr.Subqueries[i]
		if int(sq.Start) == s && int(sq.End) == e {
			return sq
		}
	}

	return nil
}

func renderSelectHoverFlat(fr *sqlir.FlatResolved, asMode string, colIDs []int32, sub *sqlir.SubqueryInfo) string {
	label := "SELECT"
	if asMode == "STRUCT" || asMode == "VALUE" {
		label = "SELECT AS " + asMode
	}

	var b strings.Builder

	if sub != nil {
		if int(sub.ExprID) >= len(fr.Exprs) {
			return ""
		}

		typeID := fr.Exprs[sub.ExprID].TypeID
		ti, ok := fr.TypeByID(typeID)
		if !ok || ti.Name == "" {
			return ""
		}

		fmt.Fprintf(&b, "**`%s`** → `%s`\n", subqueryLabel(sub.SubqueryType, label), ti.Name)

		switch sub.SubqueryType {
		case googlesql.ResolvedSubqueryExprEnums_SubqueryTypeScalar:
			writeSelectFields(&b, flatStructFields(fr, typeID))
		case googlesql.ResolvedSubqueryExprEnums_SubqueryTypeArray:
			writeSelectFields(&b, flatStructFields(fr, ti.ElemTypeID))
		case googlesql.ResolvedSubqueryExprEnums_SubqueryTypeExists:
		default:
			writeSelectFields(&b, flatColumnFields(fr, colIDs))
		}

		return b.String()
	}

	if asMode == "STRUCT" || asMode == "VALUE" {
		if len(colIDs) != 1 {
			return ""
		}

		col, ok := fr.ColumnByID(colIDs[0])
		if !ok {
			return ""
		}

		typeName := fr.TypeName(col.TypeID)
		fmt.Fprintf(&b, "**`%s`** → one `%s` per row\n", label, typeName)
		writeSelectFields(&b, flatStructFields(fr, col.TypeID))

		return b.String()
	}

	fields := flatColumnFields(fr, colIDs)

	noun := "columns"
	if len(fields) == 1 {
		noun = "column"
	}

	fmt.Fprintf(&b, "**`%s`** → %d %s per row\n", label, len(fields), noun)
	writeSelectFields(&b, fields)

	return b.String()
}

func flatColumnFields(fr *sqlir.FlatResolved, colIDs []int32) []selectHoverField {
	fields := make([]selectHoverField, 0, len(colIDs))
	for _, id := range colIDs {
		col, ok := fr.ColumnByID(id)
		if !ok {
			continue
		}

		fields = append(fields, selectHoverField{
			name: col.Name,
			typ:  fr.TypeName(col.TypeID),
		})
	}

	return fields
}

func subqueryLabel(kind googlesql.ResolvedSubqueryExprEnums_SubqueryType, label string) string {
	switch kind {
	case googlesql.ResolvedSubqueryExprEnums_SubqueryTypeArray:
		return "ARRAY(" + label + " …)"
	case googlesql.ResolvedSubqueryExprEnums_SubqueryTypeExists:
		return "EXISTS(" + label + " …)"
	case googlesql.ResolvedSubqueryExprEnums_SubqueryTypeIn:
		return "IN (" + label + " …)"
	case googlesql.ResolvedSubqueryExprEnums_SubqueryTypeLikeAny,
		googlesql.ResolvedSubqueryExprEnums_SubqueryTypeNotLikeAny:
		return "LIKE ANY (" + label + " …)"
	case googlesql.ResolvedSubqueryExprEnums_SubqueryTypeLikeAll,
		googlesql.ResolvedSubqueryExprEnums_SubqueryTypeNotLikeAll:
		return "LIKE ALL (" + label + " …)"
	default:
		return "(" + label + " …)"
	}
}

func flatStructFields(fr *sqlir.FlatResolved, typeID uint32) []selectHoverField {
	ti, ok := fr.TypeByID(typeID)
	if !ok || ti.Kind != googlesql.TypeKindTypeStruct || len(ti.Fields) == 0 {
		return nil
	}

	out := make([]selectHoverField, 0, len(ti.Fields))
	for _, f := range ti.Fields {
		out = append(out, selectHoverField{
			name: f.Name,
			typ:  fr.TypeName(f.TypeID),
		})
	}

	return out
}

// writeSelectFields writes fields as a table, the first
// maxSelectHoverFields of them. GoogleSQL names an unnamed column after
// its position, such as $col2; the table shows it as unnamed.
func writeSelectFields(b *strings.Builder, fields []selectHoverField) {
	if len(fields) == 0 {
		return
	}

	b.WriteString("\n| Column | Type |\n|---|---|\n")
	for i, f := range fields {
		if i == maxSelectHoverFields {
			fmt.Fprintf(b, "\n… and %d more\n", len(fields)-maxSelectHoverFields)

			break
		}

		name := "*(unnamed)*"
		if f.name != "" && !strings.HasPrefix(f.name, "$") {
			name = "`" + f.name + "`"
		}

		fmt.Fprintf(b, "| %s | `%s` |\n", name, f.typ)
	}
}
