package rules

import (
	"cmp"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// jinjaExprMarker prefixes identifiers substituted for {{ expr }} by
// syntax.ProjectSQL; names containing it are template-defined and never
// checked against naming conventions.
const jinjaExprMarker = "__bqpls_expr_"

// namePart is one segment of a DDL target path with the byte span of the
// identifier it came from (statement-local).
type namePart struct {
	name string
	span syntax.ByteSpan
}

func (p namePart) templated() bool { return strings.Contains(p.name, jinjaExprMarker) }

// ddlTarget is the persistent object a DDL statement creates or alters.
type ddlTarget struct {
	kind    googlesql.ASTNodeKind
	dataset namePart // zero when the path omits the dataset
	object  namePart // table/view name; zero for CREATE SCHEMA
}

// ddlColumn is a column defined by a persistent DDL statement together with
// the BigQuery type family evident from the AST ("" when unknown).
type ddlColumn struct {
	name     string
	span     syntax.ByteSpan
	typ      string
	declared bool   // typ comes from a DDL column definition
	ref      string // single-identifier column the expression references, if any
	// renamed is the column this one renames (o.order_ts AS created_dt,
	// |> RENAME, or a CREATE VIEW column list) when typ is unknown. Its
	// class word is the AST's only evidence of the column's type.
	renamed string
}

var namingDDLKinds = []googlesql.ASTNodeKind{
	googlesql.ASTNodeKindAstCreateTableStatement,
	googlesql.ASTNodeKindAstCreateViewStatement,
	googlesql.ASTNodeKindAstCreateMaterializedViewStatement,
	googlesql.ASTNodeKindAstCreateExternalTableStatement,
	googlesql.ASTNodeKindAstCreateSnapshotTableStatement,
	googlesql.ASTNodeKindAstCreateSchemaStatement,
	googlesql.ASTNodeKindAstAlterTableStatement,
}

// persistentDDLTarget extracts the target of a persistent DDL statement.
// TEMP objects and _SESSION paths are rejected.
func persistentDDLTarget(a *sqlir.FlatAST, stmtID uint32) (ddlTarget, bool) {
	kind := a.Kind(stmtID)
	if (a.Nodes[stmtID].Flags & sqlir.FlagTemp) != 0 {
		return ddlTarget{}, false
	}

	pathID := a.ChildByKind(stmtID, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return ddlTarget{}, false
	}

	parts := splitPathParts(a, pathID)
	if len(parts) == 0 || strings.EqualFold(parts[0].name, "_session") {
		return ddlTarget{}, false
	}

	t := ddlTarget{kind: kind}
	if kind == googlesql.ASTNodeKindAstCreateSchemaStatement {
		t.dataset = parts[len(parts)-1]

		return t, true
	}

	t.object = parts[len(parts)-1]
	if len(parts) >= 2 {
		t.dataset = parts[len(parts)-2]
	}

	return t, true
}

// splitPathParts splits a path into dotted segments, including segments of a
// single backticked identifier such as `proj.ds.tbl`, which share its span.
func splitPathParts(a *sqlir.FlatAST, pathID uint32) []namePart {
	var out []namePart
	for cid := range a.Children(pathID) {
		if a.Kind(cid) != googlesql.ASTNodeKindAstIdentifier {
			continue
		}

		span := nodeSpan(a, cid)
		for seg := range strings.SplitSeq(identValue(a, cid), ".") {
			if seg = strings.TrimSpace(seg); seg != "" {
				out = append(out, namePart{name: seg, span: span})
			}
		}
	}

	return out
}

// isNamedTable reports whether the target names a table, view, or snapshot
// (as opposed to a schema or an ALTER TABLE).
func (t ddlTarget) isNamedTable() bool {
	switch t.kind {
	case googlesql.ASTNodeKindAstCreateSchemaStatement, googlesql.ASTNodeKindAstAlterTableStatement:
		return false
	default:
		return t.object.name != ""
	}
}

// persistentDDLColumns returns the columns a persistent DDL statement defines:
// explicit column definitions, ALTER TABLE ADD COLUMN definitions, or the
// output columns of a CTAS / view query.
func persistentDDLColumns(a *sqlir.FlatAST, stmtID uint32) []ddlColumn {
	switch a.Kind(stmtID) {
	case googlesql.ASTNodeKindAstCreateTableStatement, googlesql.ASTNodeKindAstCreateExternalTableStatement:
		if list := a.ChildByKind(stmtID, googlesql.ASTNodeKindAstTableElementList); list != sqlir.InvalidNode {
			return columnDefinitions(a, list)
		}

		return queryOutputColumns(a, a.ChildByKind(stmtID, googlesql.ASTNodeKindAstQuery))

	case googlesql.ASTNodeKindAstCreateViewStatement, googlesql.ASTNodeKindAstCreateMaterializedViewStatement:
		out := queryOutputColumns(a, a.ChildByKind(stmtID, googlesql.ASTNodeKindAstQuery))
		if list := a.ChildByKind(stmtID, googlesql.ASTNodeKindAstColumnWithOptionsList); list != sqlir.InvalidNode {
			return viewColumnList(a, list, out)
		}

		return out

	case googlesql.ASTNodeKindAstAlterTableStatement:
		var out []ddlColumn
		actions := a.ChildByKind(stmtID, googlesql.ASTNodeKindAstAlterActionList)
		for act := range a.Children(actions) {
			if a.Kind(act) == googlesql.ASTNodeKindAstAddColumnAction {
				out = append(out, columnDefinitions(a, act)...)
			}
		}

		return out

	default:
		return nil
	}
}

func columnDefinitions(a *sqlir.FlatAST, parent uint32) []ddlColumn {
	var out []ddlColumn
	for cid := range a.Children(parent) {
		if a.Kind(cid) != googlesql.ASTNodeKindAstColumnDefinition {
			continue
		}

		nameID := a.ChildByKind(cid, googlesql.ASTNodeKindAstIdentifier)
		if nameID == sqlir.InvalidNode {
			continue
		}

		col := ddlColumn{name: identValue(a, nameID), span: nodeSpan(a, nameID), declared: true}
		for sch := range a.Children(cid) {
			if typ := columnSchemaType(a, sch); typ != "" {
				col.typ = typ

				break
			}
		}

		out = append(out, col)
	}

	return out
}

// viewColumnList applies CREATE VIEW v (c1, c2) names over the query outputs,
// keeping AST types positionally when the arities match.
func viewColumnList(a *sqlir.FlatAST, list uint32, outputs []ddlColumn) []ddlColumn {
	var out []ddlColumn
	for cid := range a.Children(list) {
		nameID := a.ChildByKind(cid, googlesql.ASTNodeKindAstIdentifier)
		if nameID == sqlir.InvalidNode {
			continue
		}

		out = append(out, ddlColumn{name: identValue(a, nameID), span: nodeSpan(a, nameID)})
	}

	if len(out) == len(outputs) {
		for i := range out {
			out[i].typ = outputs[i].typ
			if out[i].typ == "" {
				out[i].renamed = cmp.Or(outputs[i].renamed, outputs[i].name)
			}
		}
	}

	return out
}

// queryOutputColumns returns the statically named output columns of a query,
// following set operations (first branch names the output) and simulating
// pipe operators that change the column list. Columns without a static name
// (stars, unaliased expressions) are omitted.
func queryOutputColumns(a *sqlir.FlatAST, queryID uint32) []ddlColumn {
	if queryID == sqlir.InvalidNode || int(queryID) >= len(a.Nodes) {
		return nil
	}

	var cols []ddlColumn
	for cid := range a.Children(queryID) {
		switch a.Kind(cid) {
		case googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstSetOperation, googlesql.ASTNodeKindAstQuery:
			cols = queryExprColumns(a, cid)
		case googlesql.ASTNodeKindAstFromQuery:
			cols = nil
		case googlesql.ASTNodeKindAstPipeSelect:
			cols = inheritTypes(selectListColumns(a, a.ChildByKind(cid, googlesql.ASTNodeKindAstSelect)), cols)
		case googlesql.ASTNodeKindAstPipeExtend:
			cols = append(cols, inheritTypes(selectListColumns(a, a.ChildByKind(cid, googlesql.ASTNodeKindAstSelect)), cols)...)
		case googlesql.ASTNodeKindAstPipeAggregate:
			cols = inheritTypes(pipeAggregateColumns(a, a.ChildByKind(cid, googlesql.ASTNodeKindAstSelect)), cols)
		case googlesql.ASTNodeKindAstPipeRename:
			cols = applyPipeRename(a, cid, cols)
		case googlesql.ASTNodeKindAstPipeDrop:
			cols = applyPipeDrop(a, cid, cols)
		default:
			// WITH clauses and row-filtering pipe operators keep the column list.
		}
	}

	return cols
}

// inheritTypes carries AST types from the previous pipe stage to columns that
// merely reference a previous column by name (|> SELECT signup_dt). An
// untyped previous column passes on the column it renamed, so a chain of
// renames keeps the original source as evidence.
func inheritTypes(next, prev []ddlColumn) []ddlColumn {
	for i := range next {
		if next[i].typ != "" || next[i].ref == "" {
			continue
		}

		for _, p := range prev {
			if strings.EqualFold(p.name, next[i].ref) {
				next[i].typ = p.typ
				if p.typ == "" && p.renamed != "" {
					next[i].renamed = p.renamed
				}
			}
		}
	}

	return next
}

func queryExprColumns(a *sqlir.FlatAST, id uint32) []ddlColumn {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstSelect:
		return selectListColumns(a, id)
	case googlesql.ASTNodeKindAstQuery:
		return queryOutputColumns(a, id)
	case googlesql.ASTNodeKindAstSetOperation:
		for cid := range a.Children(id) {
			switch a.Kind(cid) {
			case googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSetOperation:
				return queryExprColumns(a, cid)
			default:
			}
		}
	default:
	}

	return nil
}

func selectListColumns(a *sqlir.FlatAST, selectID uint32) []ddlColumn {
	if selectID == sqlir.InvalidNode {
		return nil
	}

	var out []ddlColumn
	list := a.ChildByKind(selectID, googlesql.ASTNodeKindAstSelectList)
	for cid := range a.Children(list) {
		if a.Kind(cid) == googlesql.ASTNodeKindAstSelectColumn {
			if col, ok := namedExprColumn(a, cid); ok {
				out = append(out, col)
			}
		}
	}

	return out
}

// pipeAggregateColumns lists |> AGGREGATE outputs: grouping keys, then
// aggregate expressions.
func pipeAggregateColumns(a *sqlir.FlatAST, selectID uint32) []ddlColumn {
	if selectID == sqlir.InvalidNode {
		return nil
	}

	var out []ddlColumn
	groupBy := a.ChildByKind(selectID, googlesql.ASTNodeKindAstGroupBy)
	for item := range a.Children(groupBy) {
		if a.Kind(item) == googlesql.ASTNodeKindAstGroupingItem {
			if col, ok := namedExprColumn(a, item); ok {
				out = append(out, col)
			}
		}
	}

	return append(out, selectListColumns(a, selectID)...)
}

// namedExprColumn names a SELECT column or grouping item by its alias or, for
// a bare path, its last identifier.
func namedExprColumn(a *sqlir.FlatAST, itemID uint32) (ddlColumn, bool) {
	exprID := a.Nodes[itemID].FirstChild
	if exprID == sqlir.InvalidNode {
		return ddlColumn{}, false
	}

	ref := ""
	parts := a.PathParts(exprID)
	if len(parts) == 1 {
		ref = parts[0]
	}

	if alias := a.ChildByKind(itemID, googlesql.ASTNodeKindAstAlias); alias != sqlir.InvalidNode {
		nameID := a.ChildByKind(alias, googlesql.ASTNodeKindAstIdentifier)
		if nameID == sqlir.InvalidNode {
			return ddlColumn{}, false
		}

		col := ddlColumn{name: identValue(a, nameID), span: nodeSpan(a, nameID), typ: exprStaticType(a, exprID), ref: ref}
		if col.typ == "" && len(parts) > 0 {
			col.renamed = parts[len(parts)-1]
		}

		return col, true
	}

	if a.Kind(exprID) != googlesql.ASTNodeKindAstPathExpression {
		return ddlColumn{}, false
	}

	last := sqlir.InvalidNode
	for cid := range a.Children(exprID) {
		if a.Kind(cid) == googlesql.ASTNodeKindAstIdentifier {
			last = cid
		}
	}

	if last == sqlir.InvalidNode {
		return ddlColumn{}, false
	}

	return ddlColumn{name: identValue(a, last), span: nodeSpan(a, last), ref: ref}, true
}

func applyPipeRename(a *sqlir.FlatAST, renameID uint32, cols []ddlColumn) []ddlColumn {
	for item := range a.Children(renameID) {
		if a.Kind(item) != googlesql.ASTNodeKindAstPipeRenameItem {
			continue
		}

		var ids []uint32
		for cid := range a.Children(item) {
			if a.Kind(cid) == googlesql.ASTNodeKindAstIdentifier {
				ids = append(ids, cid)
			}
		}

		if len(ids) != 2 {
			continue
		}

		from := identValue(a, ids[0])
		for i := range cols {
			if strings.EqualFold(cols[i].name, from) {
				if cols[i].typ == "" {
					cols[i].renamed = cmp.Or(cols[i].renamed, cols[i].name)
				}
				cols[i].name, cols[i].span = identValue(a, ids[1]), nodeSpan(a, ids[1])
			}
		}
	}

	return cols
}

func applyPipeDrop(a *sqlir.FlatAST, dropID uint32, cols []ddlColumn) []ddlColumn {
	var dropped []string
	end := a.SkipSubtree(dropID)
	for id := dropID + 1; id < end && int(id) < len(a.Nodes); id++ {
		if a.Kind(id) == googlesql.ASTNodeKindAstIdentifier {
			dropped = append(dropped, strings.ToLower(identValue(a, id)))
		}
	}

	out := cols[:0:0]
	for _, c := range cols {
		if !matchesNameList(c.name, dropped) {
			out = append(out, c)
		}
	}

	return out
}

// columnSchemaType maps a DDL column schema node to its type family.
func columnSchemaType(a *sqlir.FlatAST, id uint32) string {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstSimpleColumnSchema:
		return normalizeTypeFamily(strings.Join(a.PathParts(a.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)), "."))
	case googlesql.ASTNodeKindAstStructColumnSchema:
		return "STRUCT"
	case googlesql.ASTNodeKindAstArrayColumnSchema:
		return "ARRAY"
	case googlesql.ASTNodeKindAstRangeColumnSchema:
		return "RANGE"
	default:
		return ""
	}
}

// staticFunctionTypes lists functions whose result type family does not
// depend on their arguments.
var staticFunctionTypes = map[string]string{
	"CURRENT_DATE":          "DATE",
	"CURRENT_DATETIME":      "DATETIME",
	"CURRENT_TIME":          "TIME",
	"CURRENT_TIMESTAMP":     "TIMESTAMP",
	"DATE":                  "DATE",
	"DATETIME":              "DATETIME",
	"TIME":                  "TIME",
	"TIMESTAMP":             "TIMESTAMP",
	"PARSE_DATE":            "DATE",
	"PARSE_DATETIME":        "DATETIME",
	"PARSE_TIME":            "TIME",
	"PARSE_TIMESTAMP":       "TIMESTAMP",
	"TIMESTAMP_TRUNC":       "TIMESTAMP",
	"DATETIME_TRUNC":        "DATETIME",
	"TIME_TRUNC":            "TIME",
	"TIMESTAMP_SECONDS":     "TIMESTAMP",
	"TIMESTAMP_MILLIS":      "TIMESTAMP",
	"TIMESTAMP_MICROS":      "TIMESTAMP",
	"UNIX_SECONDS":          "INT64",
	"UNIX_MILLIS":           "INT64",
	"UNIX_MICROS":           "INT64",
	"DATE_DIFF":             "INT64",
	"DATETIME_DIFF":         "INT64",
	"TIMESTAMP_DIFF":        "INT64",
	"COUNT":                 "INT64",
	"COUNTIF":               "INT64",
	"APPROX_COUNT_DISTINCT": "INT64",
	"FARM_FINGERPRINT":      "INT64",
	"LOGICAL_AND":           "BOOL",
	"LOGICAL_OR":            "BOOL",
	"FORMAT_DATE":           "STRING",
	"FORMAT_DATETIME":       "STRING",
	"FORMAT_TIMESTAMP":      "STRING",
	"GENERATE_UUID":         "STRING",
	"TO_JSON_STRING":        "STRING",
	"TO_JSON":               "JSON",
	"PARSE_JSON":            "JSON",
	"MD5":                   "BYTES",
	"SHA1":                  "BYTES",
	"SHA256":                "BYTES",
	"SHA512":                "BYTES",
	"ST_GEOGPOINT":          "GEOGRAPHY",
	"ST_GEOGFROMTEXT":       "GEOGRAPHY",
}

// exprStaticType returns the type family of expressions whose type is evident
// without a catalog: CAST targets, typed literals, and staticFunctionTypes.
func exprStaticType(a *sqlir.FlatAST, id uint32) string {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstCastExpression:
		for cid := range a.Children(id) {
			switch a.Kind(cid) {
			case googlesql.ASTNodeKindAstSimpleType:
				return normalizeTypeFamily(strings.Join(a.PathParts(a.ChildByKind(cid, googlesql.ASTNodeKindAstPathExpression)), "."))
			case googlesql.ASTNodeKindAstArrayType:
				return "ARRAY"
			case googlesql.ASTNodeKindAstStructType:
				return "STRUCT"
			case googlesql.ASTNodeKindAstRangeType:
				return "RANGE"
			default:
			}
		}

		return ""
	case googlesql.ASTNodeKindAstDateOrTimeLiteral:
		return strings.TrimPrefix(a.Payload(id), "TYPE_")
	case googlesql.ASTNodeKindAstIntLiteral:
		return "INT64"
	case googlesql.ASTNodeKindAstFloatLiteral:
		return "FLOAT64"
	case googlesql.ASTNodeKindAstStringLiteral:
		return "STRING"
	case googlesql.ASTNodeKindAstBytesLiteral:
		return "BYTES"
	case googlesql.ASTNodeKindAstBooleanLiteral:
		return "BOOL"
	case googlesql.ASTNodeKindAstNumericLiteral:
		return "NUMERIC"
	case googlesql.ASTNodeKindAstBignumericLiteral:
		return "BIGNUMERIC"
	case googlesql.ASTNodeKindAstJsonLiteral:
		return "JSON"
	case googlesql.ASTNodeKindAstFunctionCall:
		if (a.Nodes[id].Flags & sqlir.FlagChainedCall) != 0 {
			return ""
		}

		parts := a.PathParts(a.Nodes[id].FirstChild)
		if len(parts) == 0 {
			return ""
		}

		return staticFunctionTypes[strings.ToUpper(parts[len(parts)-1])]
	default:
		return ""
	}
}

var typeFamilyAliases = map[string]string{
	"INT":        "INT64",
	"INTEGER":    "INT64",
	"BIGINT":     "INT64",
	"SMALLINT":   "INT64",
	"TINYINT":    "INT64",
	"BYTEINT":    "INT64",
	"FLOAT":      "FLOAT64",
	"DECIMAL":    "NUMERIC",
	"BIGDECIMAL": "BIGNUMERIC",
	"BOOLEAN":    "BOOL",
}

// normalizeTypeFamily maps a BigQuery type spelling ("decimal", "NUMERIC(10, 2)",
// "ARRAY<INT64>") to its canonical family name ("NUMERIC", "ARRAY").
func normalizeTypeFamily(name string) string {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if i := strings.IndexAny(upper, "<( "); i >= 0 {
		upper = upper[:i]
	}

	if alias, ok := typeFamilyAliases[upper]; ok {
		return alias
	}

	return upper
}
