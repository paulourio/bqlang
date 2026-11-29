package analysis

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"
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

// hoverSelectKeyword describes what the SELECT whose keyword is at localOff
// produces: its columns, the STRUCT of SELECT AS STRUCT, the value type of
// SELECT AS VALUE, and, when the SELECT is the whole query of a subquery
// expression, the type of that expression, such as ARRAY<...> for
// ARRAY(SELECT ...). A SELECT that is one input of a set operation shows
// its own columns. It returns nil when the cursor is not on a SELECT
// keyword or the statement did not resolve.
func hoverSelectKeyword(snap *DocumentSnapshot, st *AnalyzedStatement, rs googlesql.ResolvedStatementNode, localOff int) *Hover {
	if isNilNode(rs) || isNilNode(st.ASTStmt) {
		return nil
	}

	sel, s, e, ok := selectAtKeyword(st.ASTStmt, st.SQL, localOff)
	if !ok {
		return nil
	}

	ctx := selectContextOf(sel)

	var (
		cols []*googlesql.ResolvedColumn
		sub  *googlesql.ResolvedSubqueryExpr
	)

	switch {
	case ctx.setOp != nil:
		// The scans of set operation branches carry no source range, so
		// the branch is found by its position among the inputs.
		cols, ok = setOperationBranchColumns(rs, ctx.setOp, ctx.branch)
	case ctx.subquery != nil:
		if sub = subqueryExprAt(rs, ctx.query); sub == nil {
			return nil
		}

		// IN and LIKE compare with the SELECT's column, so the card shows
		// it next to the BOOL the expression yields.
		if scan, found := smallestScanCovering(rs, s, e); found {
			cols = scanColumnList(scan)
		}
	default:
		var scan googlesql.ResolvedScanNode
		if scan, ok = smallestScanCovering(rs, s, e); ok {
			cols = scanColumnList(scan)
		}
	}

	if !ok {
		return nil
	}

	md := renderSelectHover(selectAsMode(sel), cols, sub)
	if md == "" {
		return nil
	}

	return makeHoverAtLocalSpan(snap, st, md, s, s+len("SELECT"))
}

// selectContext places a SELECT within its query: as one input of a set
// operation, as the whole query of a subquery expression, or neither.
type selectContext struct {
	setOp  *googlesql.ASTSetOperation
	branch int
	// subquery is the subquery expression, or IN expression, whose query
	// is the SELECT with any ORDER BY or LIMIT of its own; query is that
	// query.
	subquery googlesql.ASTNode
	query    googlesql.ASTNode
}

// selectContextOf climbs from sel through the queries that consist of it,
// as parentheses and a trailing ORDER BY or LIMIT add, to the node that
// gives it a context.
func selectContextOf(sel *googlesql.ASTSelect) selectContext {
	var cur googlesql.ASTNode = sel
	for range 64 {
		parent, err := cur.Parent()
		if err != nil || isNilNode(parent) {
			return selectContext{}
		}

		switch p := parent.(type) {
		case *googlesql.ASTQuery:
			expr, err := p.QueryExpr()
			if err != nil || !sameASTRange(expr, cur) {
				return selectContext{}
			}

			cur = p
		case *googlesql.ASTSetOperation:
			if i, ok := setOperationInputIndex(p, cur); ok {
				return selectContext{setOp: p, branch: i}
			}

			return selectContext{}
		case *googlesql.ASTExpressionSubquery, *googlesql.ASTInExpression:
			return selectContext{subquery: p, query: cur}
		default:
			return selectContext{}
		}
	}

	return selectContext{}
}

func sameASTRange(a, b googlesql.ASTNode) bool {
	as, ae, aok := astNodeByteRange(a)
	bs, be, bok := astNodeByteRange(b)

	return aok && bok && as == bs && ae == be
}

func setOperationInputIndex(op *googlesql.ASTSetOperation, input googlesql.ASTNode) (int, bool) {
	n := astNumChildren(op)
	for i := int32(0); int(i) < n; i++ {
		in, err := op.Inputs(i)
		if err != nil || isNilNode(in) {
			break
		}

		if sameASTRange(in, input) {
			return int(i), true
		}
	}

	return 0, false
}

// setOperationBranchColumns returns the columns of input branch of the
// resolved set operation that op parsed to, matched by source range.
func setOperationBranchColumns(rs googlesql.ResolvedNode, op *googlesql.ASTSetOperation, branch int) ([]*googlesql.ResolvedColumn, bool) {
	s, e, ok := astNodeByteRange(op)
	if !ok {
		return nil, false
	}

	var cols []*googlesql.ResolvedColumn

	walkResolvedNodes(rs, func(n googlesql.ResolvedNode) bool {
		if cols != nil {
			return false
		}

		scan, ok := n.(*googlesql.ResolvedSetOperationScan)
		if !ok || isNilNode(scan) {
			return true
		}

		if ns, ne, has := resolvedNodeByteRange(scan); !has || ns != s || ne != e {
			return true
		}

		items, err := scan.InputItemList()
		if err != nil || branch >= len(items) || isNilNode(items[branch]) {
			return false
		}

		if out, err := items[branch].OutputColumnList(); err == nil && len(out) > 0 {
			cols = out
		}

		return false
	})

	return cols, cols != nil
}

// selectAtKeyword returns the SELECT whose SELECT keyword covers off, with
// its statement-local span.
func selectAtKeyword(root googlesql.ASTNode, sql string, off int) (*googlesql.ASTSelect, int, int, bool) {
	var (
		found      *googlesql.ASTSelect
		start, end int
	)

	walkASTNodes(root, func(n googlesql.ASTNode) bool {
		if found != nil {
			return false
		}

		if s, e, has := astNodeByteRange(n); has && (off < s || off >= e) {
			return false
		}

		sel, ok := n.(*googlesql.ASTSelect)
		if !ok {
			return true
		}

		s, e, ok := astNodeByteRange(sel)
		if ok && s <= off && off < s+len("SELECT") && s+len("SELECT") <= len(sql) && strings.EqualFold(sql[s:s+len("SELECT")], "SELECT") {
			found, start, end = sel, s, e
		}

		return true
	})

	return found, start, end, found != nil
}

// selectAsMode returns "STRUCT" for SELECT AS STRUCT, "VALUE" for SELECT AS
// VALUE, "TYPE" for SELECT AS <type name>, and "" otherwise.
func selectAsMode(sel *googlesql.ASTSelect) string {
	as, err := sel.SelectAs()
	if err != nil || isNilNode(as) {
		return ""
	}

	if ok, err := as.IsSelectAsStruct(); err == nil && ok {
		return "STRUCT"
	}

	if ok, err := as.IsSelectAsValue(); err == nil && ok {
		return "VALUE"
	}

	return "TYPE"
}

// smallestScanCovering returns the innermost scan whose parse range covers
// [s, e): the scan that produces that SELECT's rows.
func smallestScanCovering(rs googlesql.ResolvedNode, s, e int) (googlesql.ResolvedScanNode, bool) {
	var (
		best    googlesql.ResolvedScanNode
		bestLen = int(^uint(0) >> 1)
	)

	walkResolvedNodes(rs, func(n googlesql.ResolvedNode) bool {
		scan, ok := n.(googlesql.ResolvedScanNode)
		if !ok || isNilNode(scan) {
			return true
		}

		ns, ne, has := resolvedNodeByteRange(scan)
		if has && ns <= s && ne >= e && ne-ns < bestLen {
			best, bestLen = scan, ne-ns
		}

		return true
	})

	return best, !isNilNode(best)
}

// subqueryExprAt returns the resolved subquery expression whose query is
// the AST query q, matched by source range, or nil.
func subqueryExprAt(rs googlesql.ResolvedNode, q googlesql.ASTNode) *googlesql.ResolvedSubqueryExpr {
	s, e, ok := astNodeByteRange(q)
	if !ok {
		return nil
	}

	var found *googlesql.ResolvedSubqueryExpr

	walkResolvedNodes(rs, func(n googlesql.ResolvedNode) bool {
		if found != nil {
			return false
		}

		sq, ok := n.(*googlesql.ResolvedSubqueryExpr)
		if !ok || isNilNode(sq) {
			return true
		}

		if ns, ne, has := resolvedNodeByteRange(sq); has && ns == s && ne == e {
			found = sq
		}

		return true
	})

	return found
}

func renderSelectHover(asMode string, cols []*googlesql.ResolvedColumn, sub *googlesql.ResolvedSubqueryExpr) string {
	label := "SELECT"
	if asMode == "STRUCT" || asMode == "VALUE" {
		label = "SELECT AS " + asMode
	}

	var b strings.Builder

	if sub != nil {
		typ, err := sub.Type()
		if err != nil || isNilNode(typ) {
			return ""
		}

		kind, _ := sub.SubqueryType()
		fmt.Fprintf(&b, "**`%s`** → `%s`\n", subqueryLabel(kind, label), formatGoogleSQLType(typ))

		switch kind {
		case googlesql.ResolvedSubqueryExprEnums_SubqueryTypeScalar:
			writeSelectFields(&b, structFields(typ))
		case googlesql.ResolvedSubqueryExprEnums_SubqueryTypeArray:
			writeSelectFields(&b, structFields(arrayElementType(typ)))
		case googlesql.ResolvedSubqueryExprEnums_SubqueryTypeExists:
		default:
			writeSelectFields(&b, columnFields(cols))
		}

		return b.String()
	}

	if asMode == "STRUCT" || asMode == "VALUE" {
		if len(cols) != 1 || isNilNode(cols[0]) {
			return ""
		}

		typ, err := cols[0].Type()
		if err != nil || isNilNode(typ) {
			return ""
		}

		fmt.Fprintf(&b, "**`%s`** → one `%s` per row\n", label, formatGoogleSQLType(typ))
		writeSelectFields(&b, structFields(typ))

		return b.String()
	}

	fields := columnFields(cols)

	noun := "columns"
	if len(fields) == 1 {
		noun = "column"
	}

	fmt.Fprintf(&b, "**`%s`** → %d %s per row\n", label, len(fields), noun)
	writeSelectFields(&b, fields)

	return b.String()
}

func columnFields(cols []*googlesql.ResolvedColumn) []selectHoverField {
	fields := make([]selectHoverField, 0, len(cols))
	for _, c := range cols {
		if isNilNode(c) {
			continue
		}

		name, _ := c.Name()
		typ, _ := c.Type()
		fields = append(fields, selectHoverField{name: name, typ: formatGoogleSQLType(typ)})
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

func arrayElementType(t googlesql.Googlesql_TypeNode) googlesql.Googlesql_TypeNode {
	if ok, err := t.IsArray(); err != nil || !ok {
		return nil
	}

	at, err := t.AsArray()
	if err != nil || at == nil {
		return nil
	}

	elem, err := at.ElementType()
	if err != nil {
		return nil
	}

	return elem
}

// structFields returns the fields of a STRUCT type, or nil for any other.
func structFields(t googlesql.Googlesql_TypeNode) []selectHoverField {
	if isNilNode(t) {
		return nil
	}

	if ok, err := t.IsStruct(); err != nil || !ok {
		return nil
	}

	st, err := t.AsStruct()
	if err != nil || st == nil {
		return nil
	}

	fields, err := st.Fields()
	if err != nil {
		return nil
	}

	out := make([]selectHoverField, 0, len(fields))
	for _, f := range fields {
		out = append(out, selectHoverField{name: f.Name, typ: formatGoogleSQLType(f.Type_)})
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
