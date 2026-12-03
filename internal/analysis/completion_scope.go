package analysis

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/funcdocs"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

func completeFromPhantomFlatAST(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	cursorID uint32,
	origOff int,
	pipeCols []pipeColumnInfo,
) []CompletionItem {
	parent := flat.Nodes[cursorID].Parent
	if parent != sqlir.InvalidNode && flat.Kind(parent) == googlesql.ASTNodeKindAstPathExpression {
		peParent := flat.Nodes[parent].Parent
		segs := flatPathSegmentsBeforeCursor(flat, parent)
		if peParent != sqlir.InvalidNode && flat.Kind(peParent) == googlesql.ASTNodeKindAstTablePathExpression {
			return completeTablePathsFlat(snap, flat, segs)
		}

		if len(segs) > 0 {
			return completeQualifiedPathFlat(snap, flat, cursorID, segs, origOff)
		}
	}

	if parent != sqlir.InvalidNode && flat.Kind(parent) == googlesql.ASTNodeKindAstDotIdentifier {
		ex := flat.Nodes[parent].FirstChild
		if ex != sqlir.InvalidNode && flat.Kind(ex) == googlesql.ASTNodeKindAstPathExpression {
			if segs := flat.PathParts(ex); len(segs) > 0 {
				return completeQualifiedPathFlat(snap, flat, cursorID, segs, origOff)
			}
		}
	}

	return completeGeneralScopeFlat(snap, flat, cursorID, origOff, pipeCols)
}

func flatPathSegmentsBeforeCursor(flat *sqlir.FlatAST, pe uint32) []string {
	parts := flat.PathParts(pe)
	var segs []string
	for _, p := range parts {
		if p == phantomCursorIdent {
			break
		}
		segs = append(segs, p)
	}

	return segs
}

func completeTablePathsFlat(snap *DocumentSnapshot, flat *sqlir.FlatAST, segs []string) []CompletionItem {
	var items []CompletionItem
	if len(segs) == 0 {
		for _, cte := range collectAllCTENamesFlat(flat) {
			items = append(items, CompletionItem{
				Label:    cte,
				Kind:     CompletionKindStruct,
				Detail:   "CTE",
				SortText: "0_" + cte,
			})
		}

		for _, tt := range snap.TempTables {
			items = append(items, CompletionItem{
				Label:    tt.Ref.Table,
				Kind:     CompletionKindClass,
				Detail:   "TEMP TABLE",
				SortText: "0_" + tt.Ref.Table,
			})
		}
	}

	if snap.Store == nil {
		return items
	}

	items = append(items, storeTablePathCompletions(snap, segs)...)

	return items
}

func storeTablePathCompletions(snap *DocumentSnapshot, segs []string) []CompletionItem {
	var items []CompletionItem
	defProj := ""
	defDS := ""
	if snap.Options != nil {
		defProj = snap.Options.DefaultProject
		defDS = snap.Options.DefaultDataset
	}

	switch len(segs) {
	case 0:
		for _, ds := range snap.Store.ListDatasets(defProj) {
			items = append(items, CompletionItem{
				Label:    ds,
				Kind:     CompletionKindModule,
				Detail:   "Dataset",
				SortText: "1_" + ds,
			})
		}

		for _, tbl := range snap.Store.ListCachedTables() {
			items = append(items, tableMetaCompletionItem(tbl, tbl.Ref.Table, "1_"))
			if tbl.Ref.Dataset != "" {
				items = append(items, tableMetaCompletionItem(tbl, tbl.Ref.Dataset+"."+tbl.Ref.Table, "2_"))
			}
		}
	case 1:
		for _, ds := range snap.Store.ListDatasets(segs[0]) {
			items = append(items, CompletionItem{
				Label:    ds,
				Kind:     CompletionKindModule,
				Detail:   "Dataset",
				SortText: "0_" + ds,
			})
		}

		for _, tbl := range snap.Store.ListTables(defProj, segs[0]) {
			items = append(items, tableMetaCompletionItem(tbl, tbl.Ref.Table, "0_"))
		}
	case 2:
		for _, tbl := range snap.Store.ListTables(segs[0], segs[1]) {
			items = append(items, tableMetaCompletionItem(tbl, tbl.Ref.Table, "0_"))
		}
	default:
	}

	_ = defDS

	return items
}

func tableMetaCompletionItem(meta *catalog.TableMeta, label, sortPrefix string) CompletionItem {
	var doc *MarkupContent
	if meta.Description != "" {
		doc = &MarkupContent{Kind: "markdown", Value: meta.Description}
	}

	kindLabel := string(meta.Type)
	if kindLabel == "" {
		kindLabel = "TABLE"
	}

	return CompletionItem{
		Label:         label,
		LabelDetails:  &CompletionItemLabelDetails{Description: kindLabel},
		Kind:          CompletionKindClass,
		Detail:        meta.Ref.FullName(),
		Documentation: doc,
		SortText:      sortPrefix + label,
	}
}

func completeQualifiedPathFlat(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	cursorID uint32,
	segs []string,
	origOff int,
) []CompletionItem {
	if fnItems := completeFunctionPath(segs); len(fnItems) > 0 {
		return fnItems
	}

	if items := resolveAliasOrSubqueryCompletionFlat(snap, flat, cursorID, segs, origOff); len(items) > 0 {
		return items
	}

	return resolveStructColumnFallbackFlat(snap, flat, cursorID, segs)
}

// completeFunctionPath lists the functions that can follow a qualifier: a
// namespace such as ML or NET, SAFE, or SAFE.<namespace>.
func completeFunctionPath(segs []string) []CompletionItem {
	switch {
	case len(segs) == 1 && strings.EqualFold(segs[0], "SAFE"):
		return completeSafeFunctions("")
	case len(segs) == 1:
		return completeFunctionNamespace(segs[0])
	case len(segs) == 2 && strings.EqualFold(segs[0], "SAFE"):
		return completeSafeFunctions(segs[1])
	default:
		return nil
	}
}

// safePrefixCategories are the documented function categories whose members
// are scalar functions. BigQuery accepts the SAFE. prefix only on scalar
// functions, never on aggregate, window or table functions.
var safePrefixCategories = map[string]bool{
	"array functions": true, "bit functions": true, "compression functions": true,
	"conversion functions": true, "date functions": true, "datetime functions": true,
	"geography functions": true, "hash functions": true, "interval functions": true,
	"json functions": true, "mathematical functions": true, "net functions": true,
	"range functions": true, "string functions": true, "text analysis functions": true,
	"time functions": true, "timestamp functions": true,
}

// acceptsSafePrefix reports whether doc is a scalar function that the SAFE.
// prefix applies to, judged by its documented category. The scalar
// categories also hold a few aggregates, window functions and table
// functions, which are excluded by name; of the time series functions only
// the *_BUCKET ones are scalar.
func acceptsSafePrefix(doc *funcdocs.FuncDoc) bool {
	name := doc.Name
	if strings.HasSuffix(name, "_BUCKET") {
		return true
	}

	if !safePrefixCategories[strings.ToLower(doc.Category)] {
		return false
	}

	switch name {
	case "ST_EXTENT", "ST_CLUSTERDBSCAN", "RANGE_SESSIONIZE":
		return false
	default:
		return !strings.HasSuffix(name, "_AGG")
	}
}

// completeSafeFunctions lists the functions that accept the SAFE. prefix:
// all of them after "SAFE.", or the members of ns after "SAFE.<ns>.". Each
// item is cased as the full SAFE.-qualified name.
func completeSafeFunctions(ns string) []CompletionItem {
	upperNS := strings.ToUpper(ns)
	nsPrefix := ""
	qualifier := "SAFE"
	if upperNS != "" {
		nsPrefix = upperNS + "."
		qualifier = "SAFE." + upperNS
	}

	var items []CompletionItem
	for _, doc := range funcdocs.All() {
		if !acceptsSafePrefix(doc) || !strings.HasPrefix(doc.Name, nsPrefix) {
			continue
		}

		item := funcDocCompletionItem(doc.Name[len(nsPrefix):], doc, "0_")
		item.qualifier = qualifier
		items = append(items, item)
	}

	return items
}

func completeFunctionNamespace(ns string) []CompletionItem {
	upperNS := strings.ToUpper(ns)
	prefix := upperNS + "."

	var items []CompletionItem
	seen := make(map[string]struct{})

	for _, doc := range funcdocs.ByNamespace(upperNS) {
		suffix := strings.TrimPrefix(doc.Name, prefix)
		seen[suffix] = struct{}{}
		item := funcDocCompletionItem(suffix, doc, "0_")
		item.qualifier = upperNS
		items = append(items, item)
	}

	for _, fn := range formatter.BigQueryBuiltinFunctions() {
		if strings.HasPrefix(strings.ToUpper(fn), prefix) {
			suffix := fn[len(prefix):]
			if _, exists := seen[strings.ToUpper(suffix)]; exists {
				continue
			}

			items = append(items, CompletionItem{
				Label:     suffix,
				Kind:      CompletionKindFunction,
				Detail:    fn,
				SortText:  "0_" + suffix,
				qualifier: upperNS,
			})
		}
	}

	return items
}

func resolveAliasOrSubqueryCompletionFlat(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	cursorID uint32,
	segs []string,
	origOff int,
) []CompletionItem {
	targetAlias := segs[0]

	// 1. Check enclosing SELECT FROM clauses (innermost first), then statement-wide fallback.
	if meta := findTableMetaForAliasFlat(snap, flat, cursorID, targetAlias); meta != nil {
		return completeColumnsOfTableMeta(meta, segs[1:])
	}

	// 2. Check CTEs matching alias or referenced via alias.
	if cteCols := findTypedCTEOrSubqueryColsForAliasFlat(snap, flat, targetAlias, origOff); len(cteCols) > 0 && len(segs) == 1 {
		return typedColsToCompletionItems(cteCols, "CTE / subquery column")
	}

	return nil
}

func resolveStructColumnFallbackFlat(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	cursorID uint32,
	segs []string,
) []CompletionItem {
	for _, meta := range collectInScopeTableMetasFlat(snap, flat, cursorID) {
		if field, ok := meta.FindField(segs...); ok && len(field.Fields) > 0 {
			return structFieldsToCompletionItems(meta, segs, field.Fields)
		}
	}

	return nil
}

func findTableMetaForAliasFlat(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	cursorID uint32,
	alias string,
) *catalog.TableMeta {
	for cur := cursorID; cur != sqlir.InvalidNode; cur = flat.Nodes[cur].Parent {
		if flat.Kind(cur) == googlesql.ASTNodeKindAstSelect {
			if fc := flat.ChildByKind(cur, googlesql.ASTNodeKindAstFromClause); fc != sqlir.InvalidNode {
				if meta := matchAliasInFlatTableExpr(snap, flat, fc, alias); meta != nil {
					return meta
				}
			}
		}
	}

	// Statement-wide ASTTablePathExpression fallback (e.g., unclosed subquery parens).
	for i := uint32(0); int(i) < len(flat.Nodes); i++ {
		if flat.Kind(i) != googlesql.ASTNodeKindAstTablePathExpression {
			continue
		}
		if flatTablePathMatchesAlias(flat, i, alias) {
			if meta := tableMetaFromFlatTablePath(snap, flat, i); meta != nil {
				return meta
			}
		}
	}

	return nil
}

func matchAliasInFlatTableExpr(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	root uint32,
	alias string,
) *catalog.TableMeta {
	if root == sqlir.InvalidNode || int(root) >= len(flat.Nodes) {
		return nil
	}

	end := flat.Nodes[root].SubtreeEnd
	for i := root; i < end; {
		switch flat.Kind(i) {
		case googlesql.ASTNodeKindAstTablePathExpression:
			if flatTablePathMatchesAlias(flat, i, alias) {
				if meta := tableMetaFromFlatTablePath(snap, flat, i); meta != nil {
					return meta
				}
			}
		case googlesql.ASTNodeKindAstTableSubquery:
			if al := flat.ChildByKind(i, googlesql.ASTNodeKindAstAlias); al != sqlir.InvalidNode {
				if id := flat.ChildByKind(al, googlesql.ASTNodeKindAstIdentifier); id != sqlir.InvalidNode &&
					strings.EqualFold(flat.IdentName(id), alias) {
					return nil
				}
			}
		default:
		}
		i++
	}

	return nil
}

func flatTablePathMatchesAlias(flat *sqlir.FlatAST, tp uint32, alias string) bool {
	if al := flat.ChildByKind(tp, googlesql.ASTNodeKindAstAlias); al != sqlir.InvalidNode {
		if id := flat.ChildByKind(al, googlesql.ASTNodeKindAstIdentifier); id != sqlir.InvalidNode {
			if strings.EqualFold(flat.IdentName(id), alias) {
				return true
			}
		}
	}

	if pe := flat.ChildByKind(tp, googlesql.ASTNodeKindAstPathExpression); pe != sqlir.InvalidNode {
		norm := normalizeASTTableParts(flat.PathParts(pe))
		if len(norm) > 0 && strings.EqualFold(norm[len(norm)-1], alias) {
			return true
		}
	}

	return false
}

func tablePathMatchesAlias(tp *googlesql.ASTTablePathExpression, alias string) bool {
	if al, _ := tp.Alias(); !isNilNode(al) {
		if name, _ := al.GetAsString(); strings.EqualFold(name, alias) {
			return true
		}
	}

	if pe, _ := tp.PathExpr(); !isNilNode(pe) {
		parts, _ := pe.ToIdentifierVector()
		norm := normalizeASTTableParts(parts)
		if len(norm) > 0 && strings.EqualFold(norm[len(norm)-1], alias) {
			return true
		}
	}

	return false
}

func storeDefaultProjectDataset(snap *DocumentSnapshot) (project, dataset string) {
	if snap.Options != nil {
		project = snap.Options.DefaultProject
		dataset = snap.Options.DefaultDataset
	}

	if snap.Store != nil {
		if project == "" {
			project = snap.Store.DefaultProject()
		}
		if dataset == "" {
			dataset = snap.Store.DefaultDataset()
		}
	}

	return project, dataset
}

func tableMetaFromFlatTablePath(snap *DocumentSnapshot, flat *sqlir.FlatAST, tp uint32) *catalog.TableMeta {
	pe := flat.ChildByKind(tp, googlesql.ASTNodeKindAstPathExpression)
	if pe == sqlir.InvalidNode {
		return nil
	}

	parts := flat.PathParts(pe)
	if len(parts) == 0 {
		return nil
	}

	return lookupTableMetaByParts(snap, parts)
}

func tableMetaFromTablePath(snap *DocumentSnapshot, tp *googlesql.ASTTablePathExpression) *catalog.TableMeta {
	pe, err := tp.PathExpr()
	if err != nil || isNilNode(pe) {
		return nil
	}

	parts, _ := pe.ToIdentifierVector()
	if len(parts) == 0 {
		return nil
	}

	return lookupTableMetaByParts(snap, parts)
}

func findCTEOrSubqueryColsForAliasFlat(flat *sqlir.FlatAST, alias string) []string {
	if flat == nil {
		return nil
	}

	for i := uint32(0); int(i) < len(flat.Nodes); i++ {
		if cols := matchFlatNodeColsForAlias(flat, i, alias); len(cols) > 0 {
			return cols
		}
	}

	return nil
}

func matchFlatNodeColsForAlias(flat *sqlir.FlatAST, id uint32, alias string) []string {
	switch flat.Kind(id) {
	case googlesql.ASTNodeKindAstTablePathExpression:
		if !flatTablePathMatchesAlias(flat, id, alias) {
			return nil
		}

		if pe := flat.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression); pe != sqlir.InvalidNode {
			if name, ok := flat.SinglePathPart(pe); ok {
				return findCTEColumnsInFlatAST(flat, name)
			}
		}
	case googlesql.ASTNodeKindAstTableSubquery:
		if al := flat.ChildByKind(id, googlesql.ASTNodeKindAstAlias); al != sqlir.InvalidNode {
			if ident := flat.ChildByKind(al, googlesql.ASTNodeKindAstIdentifier); ident != sqlir.InvalidNode &&
				strings.EqualFold(flat.IdentName(ident), alias) {
				if q := flat.ChildByKind(id, googlesql.ASTNodeKindAstQuery); q != sqlir.InvalidNode {
					return extractSelectAliasesFromFlatQuery(flat, q)
				}
			}
		}
	default:
	}

	return nil
}

func findCTEColumnsInFlatAST(flat *sqlir.FlatAST, cteName string) []string {
	if flat == nil {
		return nil
	}

	for _, cte := range flat.Scope().CTEs() {
		if strings.EqualFold(cte.Name, cteName) {
			return extractSelectAliasesFromFlatQuery(flat, cte.QueryNode)
		}
	}

	return nil
}

func findCTEOrSubqueryColsForAlias(astStmt googlesql.ASTNode, alias string) []string {
	var cols []string
	walkASTNodes(astStmt, func(n googlesql.ASTNode) bool {
		if len(cols) > 0 {
			return false
		}

		cols = matchNodeColsForAlias(astStmt, n, alias)

		return len(cols) == 0
	})

	return cols
}

func matchNodeColsForAlias(astStmt, n googlesql.ASTNode, alias string) []string {
	switch node := n.(type) {
	case *googlesql.ASTTablePathExpression:
		if !tablePathMatchesAlias(node, alias) {
			return nil
		}

		if pe, _ := node.PathExpr(); !isNilNode(pe) {
			if parts, _ := pe.ToIdentifierVector(); len(parts) == 1 {
				return findCTEColumnsInAST(astStmt, parts[0])
			}
		}
	case *googlesql.ASTTableSubquery:
		if al, _ := node.Alias(); !isNilNode(al) {
			if name, _ := al.GetAsString(); strings.EqualFold(name, alias) {
				q, _ := node.Subquery()
				return extractSelectAliasesFromQuery(q)
			}
		}
	default:
	}

	return nil
}

func completeColumnsOfTableMeta(meta *catalog.TableMeta, subPath []string) []CompletionItem {
	if len(subPath) > 0 {
		field, ok := meta.FindField(subPath...)
		if !ok {
			return nil
		}

		return structFieldsToCompletionItems(meta, subPath, field.Fields)
	}

	items := make([]CompletionItem, 0, len(meta.Schema)+2)
	for i := range meta.Schema {
		col := &meta.Schema[i]
		items = append(items, columnCompletionItem(meta, col.Name, col))
	}

	if meta.IsIngestionTimePartitioned() {
		items = append(items,
			CompletionItem{
				Label:        "_PARTITIONTIME",
				LabelDetails: &CompletionItemLabelDetails{Description: "TIMESTAMP [PSEUDO] [PARTITION]"},
				Kind:         CompletionKindField,
				Detail:       "TIMESTAMP [PSEUDO] [PARTITION]",
				SortText:     "00__PARTITIONTIME",
			},
			CompletionItem{
				Label:        "_PARTITIONDATE",
				LabelDetails: &CompletionItemLabelDetails{Description: "DATE [PSEUDO] [PARTITION]"},
				Kind:         CompletionKindField,
				Detail:       "DATE [PSEUDO] [PARTITION]",
				SortText:     "00__PARTITIONDATE",
			},
		)
	}

	if strings.HasSuffix(meta.Ref.Table, "*") {
		items = append(items, CompletionItem{
			Label:        "_TABLE_SUFFIX",
			LabelDetails: &CompletionItemLabelDetails{Description: "STRING [PSEUDO]"},
			Kind:         CompletionKindField,
			Detail:       "STRING [PSEUDO]",
			SortText:     "01__TABLE_SUFFIX",
		})
	}

	return items
}

func structFieldsToCompletionItems(meta *catalog.TableMeta, prefix []string, fields []catalog.ColumnMeta) []CompletionItem {
	items := make([]CompletionItem, 0, len(fields))
	for i := range fields {
		f := &fields[i]
		fullPath := strings.Join(append(append([]string(nil), prefix...), f.Name), ".")
		items = append(items, columnCompletionItem(meta, fullPath, f))
	}

	return items
}

func columnCompletionItem(meta *catalog.TableMeta, fullPath string, col *catalog.ColumnMeta) CompletionItem {
	sortPrefix := "2_"
	var badges []string
	if meta.IsPartitionColumn(fullPath) {
		sortPrefix = "0_"
		badges = append(badges, "[PARTITION]")
	}

	if rank, ok := meta.ClusterRank(fullPath); ok {
		if sortPrefix == "2_" {
			sortPrefix = fmt.Sprintf("1_%02d_", rank)
		}
		badges = append(badges, fmt.Sprintf("[CLUSTER #%d]", rank))
	}

	sqlType := col.SQLType()
	detail := sqlType
	inlineDesc := compactInlineType(col)
	if len(badges) > 0 {
		badgeStr := strings.Join(badges, " ")
		detail += " " + badgeStr
		inlineDesc += " " + badgeStr
	}

	docMD := formatColumnCompletionDoc(fullPath, sqlType, col)

	return CompletionItem{
		Label:         col.Name,
		LabelDetails:  &CompletionItemLabelDetails{Description: inlineDesc},
		Kind:          CompletionKindField,
		Detail:        detail,
		Documentation: &MarkupContent{Kind: "markdown", Value: docMD},
		SortText:      sortPrefix + col.Name,
	}
}

func compactInlineType(col *catalog.ColumnMeta) string {
	sqlType := col.SQLType()
	if len(sqlType) <= 42 {
		return sqlType
	}

	if col.EffectiveMode() == catalog.ModeRepeated {
		if strings.HasPrefix(sqlType, "ARRAY<STRUCT<") {
			return "ARRAY<STRUCT<...>>"
		}
	}

	if strings.HasPrefix(sqlType, "STRUCT<") {
		return "STRUCT<...>"
	}

	return sqlType
}

func formatColumnCompletionDoc(fullPath, sqlType string, col *catalog.ColumnMeta) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**`%s`** : `%s` (`%s`)", fullPath, sqlType, col.EffectiveMode())
	if col.Description != "" {
		fmt.Fprintf(&b, "\n\n%s", col.Description)
	}

	return b.String()
}

type typedColInfo struct {
	name string
	typ  string
}

func findTypedCTEOrSubqueryColsForAliasFlat(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	alias string,
	origOff int,
) []typedColInfo {
	names := findCTEOrSubqueryColsForAliasFlat(flat, alias)
	if len(names) == 0 {
		return nil
	}

	cteName := resolveCTENameForAliasFlat(flat, alias)
	typeByLower := collectResolvedCTETypesFlat(snap, flat, cteName, origOff)
	out := make([]typedColInfo, 0, len(names))
	for _, nm := range names {
		out = append(out, typedColInfo{
			name: nm,
			typ:  typeByLower[strings.ToLower(nm)],
		})
	}

	return out
}

func resolveCTENameForAliasFlat(flat *sqlir.FlatAST, alias string) string {
	if flat == nil {
		return alias
	}

	for i := uint32(0); int(i) < len(flat.Nodes); i++ {
		if flat.Kind(i) != googlesql.ASTNodeKindAstTablePathExpression || !flatTablePathMatchesAlias(flat, i, alias) {
			continue
		}

		if pe := flat.ChildByKind(i, googlesql.ASTNodeKindAstPathExpression); pe != sqlir.InvalidNode {
			if name, ok := flat.SinglePathPart(pe); ok && name != "" {
				return name
			}
		}
	}

	return alias
}

func collectResolvedCTETypesFlat(snap *DocumentSnapshot, flat *sqlir.FlatAST, alias string, origOff int) map[string]string {
	types := make(map[string]string)

	if st, ok := snap.StatementAtByte(origOff); ok && st != nil {
		for _, fr := range st.FlatResolved {
			collectCTETypesFromFlatResolved(fr, alias, types)
		}
	}

	if len(types) > 0 || flat == nil {
		return types
	}

	inferCTETypesFromFlatASTTables(snap, flat, alias, types)

	return types
}

func collectCTETypesFromFlatResolved(fr *sqlir.FlatResolved, alias string, out map[string]string) {
	if fr == nil {
		return
	}

	target := strings.ToLower(alias)
	for _, we := range fr.WithEntries {
		if we.LowerName != target {
			continue
		}

		for _, colID := range we.OutputColIDs {
			idx, ok := fr.ColByID[colID]
			if !ok || int(idx) >= len(fr.Columns) {
				continue
			}

			col := fr.Columns[idx]
			if col.Name == "" {
				continue
			}

			typeName := "UNKNOWN"
			if int(col.TypeID) < len(fr.Types) && fr.Types[col.TypeID].Name != "" {
				typeName = fr.Types[col.TypeID].Name
			}
			out[strings.ToLower(col.Name)] = typeName
		}

		return
	}
}

func inferCTETypesFromFlatASTTables(snap *DocumentSnapshot, flat *sqlir.FlatAST, cteName string, out map[string]string) {
	for _, cte := range flat.Scope().CTEs() {
		if !strings.EqualFold(cte.Name, cteName) {
			continue
		}

		inferFlatQuerySelectColumnTypes(snap, flat, cte.QueryNode, out)

		return
	}
}

func inferFlatQuerySelectColumnTypes(snap *DocumentSnapshot, flat *sqlir.FlatAST, qID uint32, out map[string]string) {
	if qID == sqlir.InvalidNode {
		return
	}

	sel := flat.ChildByKind(qID, googlesql.ASTNodeKindAstSelect)
	if sel == sqlir.InvalidNode {
		return
	}

	metas := collectFlatFromClauseTableMetas(snap, flat, sel)
	if len(metas) == 0 {
		return
	}

	sl := flat.ChildByKind(sel, googlesql.ASTNodeKindAstSelectList)
	if sl == sqlir.InvalidNode {
		return
	}

	for c := flat.Nodes[sl].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if flat.Kind(c) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		if outName, sqlType, found := inferFlatSelectColumnType(flat, c, metas); found {
			out[strings.ToLower(outName)] = sqlType
		}
	}
}

func collectFlatFromClauseTableMetas(snap *DocumentSnapshot, flat *sqlir.FlatAST, sel uint32) []*catalog.TableMeta {
	fc := flat.ChildByKind(sel, googlesql.ASTNodeKindAstFromClause)
	if fc == sqlir.InvalidNode {
		return nil
	}

	var metas []*catalog.TableMeta
	end := flat.Nodes[fc].SubtreeEnd
	for i := fc; i < end; i++ {
		if flat.Kind(i) == googlesql.ASTNodeKindAstTablePathExpression {
			if m := tableMetaFromFlatTablePath(snap, flat, i); m != nil {
				metas = append(metas, m)
			}
		}
	}

	return metas
}

func inferFlatSelectColumnType(flat *sqlir.FlatAST, sc uint32, metas []*catalog.TableMeta) (outName, sqlType string, ok bool) {
	outName = flatSelectColumnName(flat, sc)
	if outName == "" {
		return "", "", false
	}

	ex := flat.Nodes[sc].FirstChild
	if ex == sqlir.InvalidNode || flat.Kind(ex) != googlesql.ASTNodeKindAstPathExpression {
		return "", "", false
	}

	parts := flat.PathParts(ex)
	if len(parts) == 0 {
		return "", "", false
	}

	srcCol := parts[len(parts)-1]
	for _, m := range metas {
		if cm, found := m.FindColumn(srcCol); found {
			return outName, cm.SQLType(), true
		}
	}

	return "", "", false
}

func typedColsToCompletionItems(cols []typedColInfo, fallbackDetail string) []CompletionItem {
	items := make([]CompletionItem, 0, len(cols))
	for _, c := range cols {
		detail := fallbackDetail
		var ld *CompletionItemLabelDetails
		if c.typ != "" {
			detail = c.typ
			ld = &CompletionItemLabelDetails{Description: c.typ}
		}

		items = append(items, CompletionItem{
			Label:        c.name,
			LabelDetails: ld,
			Kind:         CompletionKindField,
			Detail:       detail,
			SortText:     "0_" + c.name,
		})
	}

	return items
}

func completeGeneralScopeFlat(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	cursorID uint32,
	origOff int,
	pipeCols []pipeColumnInfo,
) []CompletionItem {
	var items []CompletionItem

	if fnUnits := completeFunctionPositionalUnitsFlat(flat, cursorID); len(fnUnits) > 0 {
		items = append(items, fnUnits...)
	}

	for _, c := range pipeCols {
		var ld *CompletionItemLabelDetails
		if c.typ != "" {
			ld = &CompletionItemLabelDetails{Description: c.typ}
		}

		items = append(items, CompletionItem{
			Label:        c.name,
			LabelDetails: ld,
			Kind:         CompletionKindField,
			Detail:       c.typ,
			SortText:     "0_" + c.name,
		})
	}

	if len(pipeCols) == 0 {
		for _, meta := range collectInScopeTableMetasFlat(snap, flat, cursorID) {
			items = append(items, completeColumnsOfTableMeta(meta, nil)...)
		}

		for _, cte := range collectAllCTENamesFlat(flat) {
			typeByLower := collectResolvedCTETypesFlat(snap, flat, cte, origOff)
			for _, c := range findCTEColumnsInFlatAST(flat, cte) {
				typ := typeByLower[strings.ToLower(c)]
				detail := "CTE " + cte
				var ld *CompletionItemLabelDetails
				if typ != "" {
					detail = typ + " (CTE " + cte + ")"
					ld = &CompletionItemLabelDetails{Description: typ}
				}

				items = append(items, CompletionItem{
					Label:        c,
					LabelDetails: ld,
					Kind:         CompletionKindField,
					Detail:       detail,
					SortText:     "1_" + c,
				})
			}
		}
	}

	items = append(items, completeVariablesAndFunctions(snap, origOff)...)
	items = append(items, clauseKeywordCompletions()...)

	return items
}

func completeFunctionPositionalUnitsFlat(flat *sqlir.FlatAST, cursorID uint32) []CompletionItem {
	fnCall := findEnclosingFuncCallFlat(flat, cursorID)
	if fnCall == sqlir.InvalidNode {
		return nil
	}

	fnPath := flat.Nodes[fnCall].FirstChild
	if fnPath == sqlir.InvalidNode || flat.Kind(fnPath) != googlesql.ASTNodeKindAstPathExpression {
		return nil
	}

	parts := flat.PathParts(fnPath)
	fnName := strings.ToUpper(strings.Join(parts, "."))
	unitArg := positionalUnitArgIndex(fnName)
	if unitArg < 0 && !strings.HasPrefix(fnName, "DATE_") && !strings.HasPrefix(fnName, "DATETIME_") &&
		!strings.HasPrefix(fnName, "TIMESTAMP_") && !strings.HasPrefix(fnName, "TIME_") {
		return nil
	}

	units := []string{
		"MICROSECOND", "MILLISECOND", "SECOND", "MINUTE", "HOUR",
		"DAY", "WEEK", "ISOWEEK", "MONTH", "QUARTER", "YEAR", "ISOYEAR",
	}
	if fnName == "NORMALIZE" || fnName == "NORMALIZE_AND_CASEFOLD" {
		units = []string{"NFC", "NFD", "NFKC", "NFKD"}
	}

	items := make([]CompletionItem, 0, len(units))
	for i, u := range units {
		items = append(items, CompletionItem{
			Label:    u,
			Kind:     CompletionKindEnumMember,
			Detail:   "Date/time or normalization unit",
			SortText: fmt.Sprintf("0_%02d_%s", i, u),
		})
	}

	return items
}

func findEnclosingFuncCallFlat(flat *sqlir.FlatAST, id uint32) uint32 {
	for cur := flat.Nodes[id].Parent; cur != sqlir.InvalidNode; cur = flat.Nodes[cur].Parent {
		if flat.Kind(cur) == googlesql.ASTNodeKindAstFunctionCall {
			return cur
		}
	}

	return sqlir.InvalidNode
}

func collectInScopeTableMetasFlat(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	cursorID uint32,
) []*catalog.TableMeta {
	seen := make(map[string]struct{})
	var metas []*catalog.TableMeta

	for cur := cursorID; cur != sqlir.InvalidNode; cur = flat.Nodes[cur].Parent {
		if flat.Kind(cur) != googlesql.ASTNodeKindAstSelect {
			continue
		}
		if fc := flat.ChildByKind(cur, googlesql.ASTNodeKindAstFromClause); fc != sqlir.InvalidNode {
			metas = appendSubtreeTableMetasFlat(snap, flat, fc, seen, metas)
		}
	}

	if len(metas) == 0 && flat != nil && len(flat.Nodes) > 0 {
		metas = appendSubtreeTableMetasFlat(snap, flat, 0, seen, metas)
	}

	return metas
}

func appendSubtreeTableMetasFlat(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	root uint32,
	seen map[string]struct{},
	metas []*catalog.TableMeta,
) []*catalog.TableMeta {
	end := flat.Nodes[root].SubtreeEnd
	for i := root; i < end; i++ {
		if flat.Kind(i) != googlesql.ASTNodeKindAstTablePathExpression {
			continue
		}

		meta := tableMetaFromFlatTablePath(snap, flat, i)
		if meta == nil {
			continue
		}

		key := strings.ToLower(meta.Ref.FullName())
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		metas = append(metas, meta)
	}

	return metas
}

func collectAllCTENamesFlat(flat *sqlir.FlatAST) []string {
	if flat == nil {
		return nil
	}

	ctes := flat.Scope().CTEs()
	if len(ctes) == 0 {
		return nil
	}

	names := make([]string, 0, len(ctes))
	for _, cte := range ctes {
		if cte.Name != "" {
			names = append(names, cte.Name)
		}
	}

	return names
}

func extractSelectAliasesFromFlatQuery(flat *sqlir.FlatAST, qID uint32) []string {
	if flat == nil || qID == sqlir.InvalidNode || int(qID) >= len(flat.Nodes) {
		return nil
	}

	sel := flat.ChildByKind(qID, googlesql.ASTNodeKindAstSelect)
	if sel == sqlir.InvalidNode {
		return nil
	}

	sl := flat.ChildByKind(sel, googlesql.ASTNodeKindAstSelectList)
	if sl == sqlir.InvalidNode {
		return nil
	}

	var cols []string
	for c := flat.Nodes[sl].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if flat.Kind(c) == googlesql.ASTNodeKindAstSelectColumn {
			if name := flatSelectColumnName(flat, c); name != "" {
				cols = append(cols, name)
			}
		}
	}

	return cols
}

func flatSelectColumnName(flat *sqlir.FlatAST, sc uint32) string {
	if al := flat.ChildByKind(sc, googlesql.ASTNodeKindAstAlias); al != sqlir.InvalidNode {
		if id := flat.ChildByKind(al, googlesql.ASTNodeKindAstIdentifier); id != sqlir.InvalidNode {
			if name := flat.IdentName(id); name != "" {
				return name
			}
		}
	}

	ex := flat.Nodes[sc].FirstChild
	if ex != sqlir.InvalidNode && flat.Kind(ex) == googlesql.ASTNodeKindAstPathExpression {
		if parts := flat.PathParts(ex); len(parts) > 0 && parts[len(parts)-1] != "" {
			return parts[len(parts)-1]
		}
	}

	return ""
}

func extractSelectAliasesFromQuery(q *googlesql.ASTQuery) []string {
	if isNilNode(q) {
		return nil
	}

	expr, _ := q.QueryExpr()
	sel, ok := expr.(*googlesql.ASTSelect)
	if !ok || isNilNode(sel) {
		return nil
	}

	sl, _ := sel.SelectList()
	if isNilNode(sl) {
		return nil
	}

	var cols []string
	n := astNumChildren(sl)
	for i := range n {
		if sc, isSC := astChild(sl, i).(*googlesql.ASTSelectColumn); isSC && !isNilNode(sc) {
			if name := selectColumnName(sc); name != "" {
				cols = append(cols, name)
			}
		}
	}

	return cols
}

func selectColumnName(sc *googlesql.ASTSelectColumn) string {
	if al, _ := sc.Alias(); !isNilNode(al) {
		if name, _ := al.GetAsString(); name != "" {
			return name
		}
	}

	ex, _ := sc.Expression()
	if pe, ok := ex.(*googlesql.ASTPathExpression); ok && !isNilNode(pe) {
		if last, _ := pe.LastName(); !isNilNode(last) {
			if name, _ := last.GetAsString(); name != "" {
				return name
			}
		}
	}

	return ""
}

func completeQualifiedFromTokens(snap *DocumentSnapshot, stmtSQL, prefix string) ([]CompletionItem, bool) {
	toks := syntax.Scan(prefix)
	i := len(toks) - 1
	if i >= 0 && toks[i].Kind == syntax.TokenIdent {
		i--
	}

	if i < 1 || toks[i].Kind != syntax.TokenPunct || toks[i].Text(prefix) != "." {
		return nil, false
	}

	var segs []string
	for i >= 1 && toks[i].Kind == syntax.TokenPunct && toks[i].Text(prefix) == "." {
		i--
		if i >= 0 && (toks[i].Kind == syntax.TokenIdent || toks[i].Kind == syntax.TokenBacktickIdent) {
			segs = append(segs, strings.Trim(toks[i].Text(prefix), "`"))
			i--
		} else {
			break
		}
	}

	if len(segs) == 0 {
		return nil, false
	}

	reverseStrings(segs)
	if fnItems := completeFunctionPath(segs); len(fnItems) > 0 {
		return fnItems, true
	}

	alias := segs[0]
	tableParts := findTablePartsForAliasInTokens(prefix, toks, alias)
	if len(tableParts) == 0 && len(stmtSQL) > len(prefix) {
		allToks := syntax.Scan(stmtSQL)
		tableParts = findTablePartsForAliasInTokens(stmtSQL, allToks, alias)
	}

	if len(tableParts) > 0 {
		if meta := lookupTableMetaByParts(snap, tableParts); meta != nil {
			return completeColumnsOfTableMeta(meta, segs[1:]), true
		}
	}

	return nil, false
}

func lookupTableMetaByParts(snap *DocumentSnapshot, tableParts []string) *catalog.TableMeta {
	norm := normalizeASTTableParts(tableParts)
	if len(norm) == 0 {
		return nil
	}

	for _, tt := range snap.TempTables {
		if strings.EqualFold(tt.Ref.Table, norm[len(norm)-1]) && tt.Meta != nil {
			return tt.Meta
		}
	}

	if snap.Store != nil {
		defProj, defDS := storeDefaultProjectDataset(snap)
		ref := tableRefFromPath(norm, defProj, defDS)
		if meta, ok := snap.Store.GetTable(ref); ok {
			return meta
		}
	}

	return nil
}

func reverseStrings(s []string) {
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
}

func findTablePartsForAliasInTokens(src string, toks []syntax.Token, alias string) []string {
	var nonTrivia []syntax.Token
	for _, t := range toks {
		if !t.IsTrivia() {
			nonTrivia = append(nonTrivia, t)
		}
	}

	for i := range nonTrivia {
		kw := strings.ToUpper(nonTrivia[i].Text(src))
		if kw != "FROM" && kw != "JOIN" {
			continue
		}

		parts, nextIdx := readDottedIdentFromTokens(src, nonTrivia, i+1)
		if len(parts) == 0 {
			continue
		}

		tblAlias := parts[len(parts)-1]
		if nextIdx < len(nonTrivia) && strings.EqualFold(nonTrivia[nextIdx].Text(src), "AS") && nextIdx+1 < len(nonTrivia) {
			tblAlias = strings.Trim(nonTrivia[nextIdx+1].Text(src), "`")
		} else if nextIdx < len(nonTrivia) && nonTrivia[nextIdx].Kind == syntax.TokenIdent {
			cand := strings.ToUpper(nonTrivia[nextIdx].Text(src))
			if _, isKW := sqlKeywordSet[cand]; !isKW {
				tblAlias = nonTrivia[nextIdx].Text(src)
			}
		}

		if strings.EqualFold(tblAlias, alias) {
			return parts
		}
	}

	return nil
}

func readDottedIdentFromTokens(src string, nonTrivia []syntax.Token, start int) ([]string, int) {
	if start >= len(nonTrivia) {
		return nil, start
	}

	tok := nonTrivia[start]
	if tok.Kind == syntax.TokenBacktickIdent {
		inner := strings.Trim(tok.Text(src), "`")
		return strings.Split(inner, "."), start + 1
	}

	if tok.Kind != syntax.TokenIdent {
		return nil, start
	}

	parts := []string{tok.Text(src)}
	idx := start + 1
	for idx+1 < len(nonTrivia) && nonTrivia[idx].Kind == syntax.TokenPunct && nonTrivia[idx].Text(src) == "." {
		if nonTrivia[idx+1].Kind == syntax.TokenIdent || nonTrivia[idx+1].Kind == syntax.TokenBacktickIdent {
			parts = append(parts, strings.Trim(nonTrivia[idx+1].Text(src), "`"))
			idx += 2
		} else {
			break
		}
	}

	return parts, idx
}

func isAfterTableKeyword(prefix string) bool {
	toks := syntax.Scan(prefix)
	i := len(toks) - 1
	if i >= 0 && toks[i].Kind == syntax.TokenIdent {
		i--
	}

	for i >= 0 && toks[i].IsTrivia() {
		i--
	}

	if i < 0 {
		return false
	}

	kw := strings.ToUpper(toks[i].Text(prefix))

	return kw == "FROM" || kw == "JOIN" || kw == "INTO" || kw == "TABLE" || kw == "UPDATE"
}
