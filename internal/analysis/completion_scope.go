package analysis

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/funcdocs"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/tokscan"
)

func completeFromPhantomFlatAST(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	cursorID uint32,
	stmtSQL string,
	localOff int,
	origOff int,
	pipeCols []pipeColumnInfo,
	forLoopScopes []forLoopScope,
) ([]CompletionItem, bool) {
	parent := flat.Nodes[cursorID].Parent
	if parent != sqlir.InvalidNode && flat.Kind(parent) == googlesql.ASTNodeKindAstPathExpression {
		peParent := flat.Nodes[parent].Parent
		segs := flatPathSegmentsBeforeCursor(flat, parent)
		if peParent != sqlir.InvalidNode && flat.Kind(peParent) == googlesql.ASTNodeKindAstTablePathExpression {
			return completeTablePathsFlat(snap, flat, segs, origOff), false
		}

		if len(segs) > 0 {
			quoted := flat.IsQuoted(cursorID) || hasQuotedSegmentBeforeCursorFlat(flat, parent, cursorID)

			return completeQualifiedPathFlat(snap, flat, cursorID, segs, origOff, quoted, pipeCols, forLoopScopes), true
		}
	}

	if parent != sqlir.InvalidNode && flat.Kind(parent) == googlesql.ASTNodeKindAstDotIdentifier {
		ex := flat.Nodes[parent].FirstChild
		if ex != sqlir.InvalidNode && flat.Kind(ex) == googlesql.ASTNodeKindAstPathExpression {
			if segs := flat.PathParts(ex); len(segs) > 0 {
				quoted := flat.IsQuoted(cursorID) || hasQuotedSegmentBeforeCursorFlat(flat, ex, sqlir.InvalidNode)

				return completeQualifiedPathFlat(snap, flat, cursorID, segs, origOff, quoted, pipeCols, forLoopScopes), true
			}
		}
	}

	if ptCtx, ok := detectPostTableFromFlatAST(flat, cursorID, stmtSQL, localOff); ok {
		return completePostTableContext(ptCtx), false
	}

	return completeGeneralScopeFlat(snap, flat, cursorID, origOff, pipeCols), true
}

func hasQuotedSegmentBeforeCursorFlat(flat *sqlir.FlatAST, pathID, stopID uint32) bool {
	if flat == nil || pathID == sqlir.InvalidNode {
		return false
	}

	for c := flat.Nodes[pathID].FirstChild; c != sqlir.InvalidNode && c != stopID; c = flat.Nodes[c].NextSibling {
		if flat.Kind(c) == googlesql.ASTNodeKindAstIdentifier && flat.IsQuoted(c) {
			return true
		}
	}

	return false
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

func completeTablePathsFlat(snap *DocumentSnapshot, flat *sqlir.FlatAST, segs []string, origOff int) []CompletionItem {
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

		for _, tt := range activeTempTablesAt(snap, origOff) {
			if !tt.IsTemp && (tt.Meta == nil || !tt.Meta.IsTemp) {
				continue
			}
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
	defProj, defDS := storeDefaultProjectDataset(snap)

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

		for _, tbl := range snap.Store.ListTables("", "") {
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
	quotedPath bool,
	pipeCols []pipeColumnInfo,
	forLoopScopes []forLoopScope,
) []CompletionItem {
	if !quotedPath {
		if fnItems := completeFunctionPath(segs); len(fnItems) > 0 {
			return fnItems
		}
	}

	if items, handled := completeForLoopOrDeclaredVarFields(snap, segs, origOff, forLoopScopes); handled {
		return items
	}

	if items := resolveAliasOrSubqueryCompletionFlat(snap, flat, cursorID, segs, origOff, pipeCols); len(items) > 0 {
		return items
	}

	return resolveStructColumnFallbackFlat(snap, flat, cursorID, segs, origOff)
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
	pipeCols []pipeColumnInfo,
) []CompletionItem {
	targetAlias := segs[0]

	// 0. Check enclosing SELECT FROM / pipe JOIN clauses first so nested queries or
	// JOIN ON expressions resolve their local table aliases cleanly.
	if meta := findTableMetaInAncestorsFlat(snap, flat, cursorID, targetAlias, origOff); meta != nil {
		return completeColumnsOfTableMeta(meta, segs[1:])
	}

	// 1. Check pipe-stream aliases (|> AS aliased or transformed FROM alias) when inside a pipe query.
	if len(pipeCols) > 0 {
		if matchedPipeCols, pipeShadowed := resolvePipeAliasStateFlat(flat, cursorID, targetAlias, pipeCols); len(matchedPipeCols) > 0 {
			return completePipeAliasSegments(matchedPipeCols, segs[1:])
		} else if pipeShadowed {
			return nil
		}
	}

	// 2. Statement-wide ASTTablePathExpression fallback (e.g., unclosed subquery parens).
	if meta := findTableMetaStatementFallbackFlat(snap, flat, targetAlias, origOff); meta != nil {
		return completeColumnsOfTableMeta(meta, segs[1:])
	}

	// 3. Check CTEs matching alias or referenced via alias.
	if cteCols := findTypedCTEOrSubqueryColsForAliasFlat(snap, flat, targetAlias, origOff); len(cteCols) > 0 && len(segs) == 1 {
		return typedColsToCompletionItems(cteCols, "CTE / subquery column")
	}

	return nil
}

func completePipeAliasSegments(cols []pipeColumnInfo, fieldSegs []string) []CompletionItem {
	if len(fieldSegs) == 0 {
		return pipeColsToCompletionItems(cols)
	}

	meta := pipeColsToTableMeta(cols)
	if field, ok := meta.FindField(fieldSegs...); ok && len(field.Fields) > 0 {
		return structFieldsToCompletionItems(meta, fieldSegs, field.Fields)
	}

	return nil
}

func pipeColsToTableMeta(cols []pipeColumnInfo) *catalog.TableMeta {
	schema := make([]catalog.ColumnMeta, len(cols))
	for i, c := range cols {
		schema[i] = catalog.ColumnMeta{
			Name:   c.name,
			Type:   c.typ,
			Fields: c.fields,
		}
	}

	return &catalog.TableMeta{Schema: schema}
}

func resolveStructColumnFallbackFlat(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	cursorID uint32,
	segs []string,
	origOff int,
) []CompletionItem {
	for _, meta := range collectInScopeTableMetasFlat(snap, flat, cursorID, origOff) {
		if field, ok := meta.FindField(segs...); ok && len(field.Fields) > 0 {
			return structFieldsToCompletionItems(meta, segs, field.Fields)
		}
	}

	return nil
}

func findTableMetaStatementFallbackFlat(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	alias string,
	origOff int,
) *catalog.TableMeta {
	// Statement-wide ASTTablePathExpression fallback (e.g., unclosed subquery parens).
	for i := uint32(0); int(i) < len(flat.Nodes); i++ {
		if flat.Kind(i) == googlesql.ASTNodeKindAstTablePathExpression && flatTablePathMatchesAlias(flat, i, alias) {
			if meta := tableMetaFromFlatTablePath(snap, flat, i, origOff); meta != nil {
				return meta
			}
		}
	}

	return nil
}

func findTableMetaInAncestorsFlat(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	cursorID uint32,
	alias string,
	origOff int,
) *catalog.TableMeta {
	for cur := cursorID; cur != sqlir.InvalidNode; cur = flat.Nodes[cur].Parent {
		var searchRoot uint32
		switch flat.Kind(cur) {
		case googlesql.ASTNodeKindAstSelect:
			searchRoot = flat.ChildByKind(cur, googlesql.ASTNodeKindAstFromClause)
		case googlesql.ASTNodeKindAstPipeJoin:
			searchRoot = cur
		default:
			continue
		}

		if searchRoot != sqlir.InvalidNode {
			if meta := matchAliasInFlatTableExpr(snap, flat, searchRoot, alias, origOff); meta != nil {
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
	origOff int,
) *catalog.TableMeta {
	if root == sqlir.InvalidNode || int(root) >= len(flat.Nodes) {
		return nil
	}

	end := flat.Nodes[root].SubtreeEnd
	for i := root; i < end; {
		switch flat.Kind(i) {
		case googlesql.ASTNodeKindAstTablePathExpression:
			if flatTablePathMatchesAlias(flat, i, alias) {
				if meta := tableMetaFromFlatTablePath(snap, flat, i, origOff); meta != nil {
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

func tableMetaFromFlatTablePath(snap *DocumentSnapshot, flat *sqlir.FlatAST, tp uint32, origOff int) *catalog.TableMeta {
	pe := flat.ChildByKind(tp, googlesql.ASTNodeKindAstPathExpression)
	if pe == sqlir.InvalidNode {
		return nil
	}

	parts := flat.PathParts(pe)
	if len(parts) == 0 {
		return nil
	}

	return lookupTableMetaByPartsAt(snap, parts, origOff)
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

	return lookupTableMetaByPartsAt(snap, parts, -1)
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

	inferCTETypesFromFlatASTTables(snap, flat, alias, types, origOff)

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

func inferCTETypesFromFlatASTTables(snap *DocumentSnapshot, flat *sqlir.FlatAST, cteName string, out map[string]string, origOff int) {
	for _, cte := range flat.Scope().CTEs() {
		if !strings.EqualFold(cte.Name, cteName) {
			continue
		}

		inferFlatQuerySelectColumnTypes(snap, flat, cte.QueryNode, out, origOff)

		return
	}
}

func inferFlatQuerySelectColumnTypes(snap *DocumentSnapshot, flat *sqlir.FlatAST, qID uint32, out map[string]string, origOff int) {
	if qID == sqlir.InvalidNode {
		return
	}

	sel := flat.ChildByKind(qID, googlesql.ASTNodeKindAstSelect)
	if sel == sqlir.InvalidNode {
		return
	}

	metas := collectFlatFromClauseTableMetas(snap, flat, sel, origOff)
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

func collectFlatFromClauseTableMetas(snap *DocumentSnapshot, flat *sqlir.FlatAST, sel uint32, origOff int) []*catalog.TableMeta {
	fc := flat.ChildByKind(sel, googlesql.ASTNodeKindAstFromClause)
	if fc == sqlir.InvalidNode {
		return nil
	}

	var metas []*catalog.TableMeta
	end := flat.Nodes[fc].SubtreeEnd
	for i := fc; i < end; i++ {
		if flat.Kind(i) == googlesql.ASTNodeKindAstTablePathExpression {
			if m := tableMetaFromFlatTablePath(snap, flat, i, origOff); m != nil {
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

	if len(pipeCols) > 0 {
		for _, meta := range collectPipeJoinTableMetasFlat(snap, flat, cursorID, origOff) {
			items = append(items, completeColumnsOfTableMeta(meta, nil)...)
		}
	}

	if len(pipeCols) == 0 {
		for _, meta := range collectInScopeTableMetasFlat(snap, flat, cursorID, origOff) {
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

	for _, v := range collectWithExprVarsFlat(flat, cursorID) {
		items = append(items, CompletionItem{
			Label:    v.name,
			Kind:     CompletionKindVariable,
			Detail:   "WITH expression variable",
			SortText: "0_" + v.name,
		})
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
	origOff int,
) []*catalog.TableMeta {
	seen := make(map[string]struct{})
	var metas []*catalog.TableMeta

	for cur := cursorID; cur != sqlir.InvalidNode; cur = flat.Nodes[cur].Parent {
		switch flat.Kind(cur) {
		case googlesql.ASTNodeKindAstSelect:
			if fc := flat.ChildByKind(cur, googlesql.ASTNodeKindAstFromClause); fc != sqlir.InvalidNode {
				metas = appendSubtreeTableMetasFlat(snap, flat, fc, seen, metas, origOff)
			}
		case googlesql.ASTNodeKindAstPipeJoin:
			metas = appendSubtreeTableMetasFlat(snap, flat, cur, seen, metas, origOff)
		default:
		}
	}

	if len(metas) == 0 && flat != nil && len(flat.Nodes) > 0 {
		metas = appendSubtreeTableMetasFlat(snap, flat, 0, seen, metas, origOff)
	}

	return metas
}

func collectPipeJoinTableMetasFlat(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	cursorID uint32,
	origOff int,
) []*catalog.TableMeta {
	seen := make(map[string]struct{})
	var metas []*catalog.TableMeta
	for cur := cursorID; cur != sqlir.InvalidNode; cur = flat.Nodes[cur].Parent {
		if flat.Kind(cur) == googlesql.ASTNodeKindAstPipeJoin {
			metas = appendSubtreeTableMetasFlat(snap, flat, cur, seen, metas, origOff)
		}
	}

	return metas
}

func appendSubtreeTableMetasFlat(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	root uint32,
	seen map[string]struct{},
	metas []*catalog.TableMeta,
	origOff int,
) []*catalog.TableMeta {
	end := flat.Nodes[root].SubtreeEnd
	for i := root; i < end; i++ {
		if flat.Kind(i) != googlesql.ASTNodeKindAstTablePathExpression {
			continue
		}

		meta := tableMetaFromFlatTablePath(snap, flat, i, origOff)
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

func completeQualifiedFromTokens(
	snap *DocumentSnapshot,
	stmtSQL, prefix string,
	origOff int,
	forLoopScopes []forLoopScope,
) ([]CompletionItem, bool) {
	toks := syntax.Scan(prefix)
	i := len(toks) - 1
	quoted := false
	if i >= 0 && toks[i].Kind == syntax.TokenIdent {
		i--
	}

	if i < 1 || toks[i].Kind != syntax.TokenPunct || toks[i].Text(prefix) != "." {
		return nil, false
	}

	segs, firstIdx := tokscan.ReadDottedPathBackward(prefix, toks, i-1)
	if len(segs) == 0 {
		return nil, false
	}
	if firstIdx >= 0 && toks[firstIdx].Kind == syntax.TokenBacktickIdent {
		quoted = true
	}

	items := completeQualifiedSegmentsFromTokens(snap, stmtSQL, prefix, segs, origOff, quoted, forLoopScopes)

	return items, true
}

func readTrailingDottedSegments(before string) ([]string, bool) {
	toks := syntax.Scan(before)
	dotIdx := tokscan.PrevNonTrivia(toks, len(toks)-1)
	if dotIdx < 1 || toks[dotIdx].Kind != syntax.TokenPunct || toks[dotIdx].Text(before) != "." {
		return nil, false
	}

	segs, _ := tokscan.ReadDottedPathBackward(before, toks, dotIdx-1)
	if len(segs) == 0 {
		return nil, false
	}

	return segs, true
}

func completeQualifiedSegmentsFromTokens(
	snap *DocumentSnapshot,
	stmtSQL string,
	prefix string,
	segs []string,
	origOff int,
	quotedPath bool,
	forLoopScopes []forLoopScope,
) []CompletionItem {
	if !quotedPath {
		if fnItems := completeFunctionPath(segs); len(fnItems) > 0 {
			return fnItems
		}
	}

	if items, handled := completeForLoopOrDeclaredVarFields(snap, segs, origOff, forLoopScopes); handled {
		return items
	}

	alias := segs[0]
	prefixToks := syntax.Scan(prefix)
	tableParts := findTablePartsForAliasInTokens(prefix, prefixToks, alias)
	if len(tableParts) == 0 && len(stmtSQL) > 0 {
		allToks := syntax.Scan(stmtSQL)
		tableParts = findTablePartsForAliasInTokens(stmtSQL, allToks, alias)
	}

	if len(tableParts) > 0 {
		if meta := lookupTableMetaByPartsAt(snap, tableParts, origOff); meta != nil {
			return completeColumnsOfTableMeta(meta, segs[1:])
		}
	}

	return nil
}

func completeForLoopOrDeclaredVarFields(
	snap *DocumentSnapshot,
	segs []string,
	origOff int,
	forLoopScopes []forLoopScope,
) ([]CompletionItem, bool) {
	if len(segs) == 0 {
		return nil, false
	}

	for _, scope := range forLoopScopes {
		if scope.varName != "" && strings.EqualFold(segs[0], scope.varName) {
			if len(scope.cols) == 0 {
				return nil, false
			}

			return completePipeAliasSegments(scope.cols, segs[1:]), true
		}
	}

	return completeDeclaredVarStructFields(snap, segs, origOff)
}

func completeDeclaredVarStructFields(snap *DocumentSnapshot, segs []string, origOff int) ([]CompletionItem, bool) {
	if snap == nil {
		return nil, false
	}

	dv, ok := lookupDeclaredVarAt(snap.DeclaredVars, segs[0], origOff)
	if !ok || len(dv.Fields) == 0 {
		return nil, false
	}

	meta := &catalog.TableMeta{Schema: dv.Fields}
	if len(segs) == 1 {
		items := make([]CompletionItem, 0, len(dv.Fields))
		for i := range dv.Fields {
			f := &dv.Fields[i]
			items = append(items, columnCompletionItem(&catalog.TableMeta{}, f.Name, f))
		}

		return items, true
	}

	if field, found := meta.FindField(segs[1:]...); found && len(field.Fields) > 0 {
		return structFieldsToCompletionItems(meta, segs[1:], field.Fields), true
	}

	return nil, true
}

func pipeColsToCompletionItems(cols []pipeColumnInfo) []CompletionItem {
	items := make([]CompletionItem, 0, len(cols))
	for i, c := range cols {
		var ld *CompletionItemLabelDetails
		if c.typ != "" {
			ld = &CompletionItemLabelDetails{Description: c.typ}
		}

		items = append(items, CompletionItem{
			Label:        c.name,
			LabelDetails: ld,
			Kind:         CompletionKindField,
			Detail:       c.typ,
			SortText:     fmt.Sprintf("0_%03d_%s", i, c.name),
		})
	}

	return items
}

func resolvePipeAliasStateFlat(
	flat *sqlir.FlatAST,
	cursorID uint32,
	targetAlias string,
	pipeCols []pipeColumnInfo,
) (cols []pipeColumnInfo, shadowed bool) {
	if flat == nil || len(pipeCols) == 0 || targetAlias == "" || cursorID == sqlir.InvalidNode {
		return nil, false
	}

	cursorOp, pipeOwner := findEnclosingPipeOpAndOwner(flat, cursorID)
	if pipeOwner == sqlir.InvalidNode {
		return nil, false
	}

	var priorOps []uint32
	for c := flat.Nodes[pipeOwner].FirstChild; c != sqlir.InvalidNode && c != cursorOp; c = flat.Nodes[c].NextSibling {
		if isPipeOperatorKind(flat.Kind(c)) {
			priorOps = append(priorOps, c)
		}
	}

	for _, op := range slices.Backward(priorOps) {
		switch flat.Kind(op) {
		case googlesql.ASTNodeKindAstPipeAs:
			if pipeAsMatchesAlias(flat, op, targetAlias) {
				return pipeCols, false
			}

			return nil, true
		case googlesql.ASTNodeKindAstPipeSelect,
			googlesql.ASTNodeKindAstPipeAggregate,
			googlesql.ASTNodeKindAstPipeSetOperation,
			googlesql.ASTNodeKindAstPipeCall,
			googlesql.ASTNodeKindAstPipeMatchRecognize,
			googlesql.ASTNodeKindAstPipePivot,
			googlesql.ASTNodeKindAstPipeUnpivot,
			googlesql.ASTNodeKindAstPipeJoin:
			return nil, true
		default:
		}
	}

	// Reached the base query expression of pipeOwner without hitting |> AS or a stream-replacing operator.
	return baseQueryMatchesPipeAlias(flat, pipeOwner, targetAlias, pipeCols), false
}

func findEnclosingPipeOpAndOwner(flat *sqlir.FlatAST, cursorID uint32) (cursorOp, pipeOwner uint32) {
	for cur := cursorID; cur != sqlir.InvalidNode; cur = flat.Nodes[cur].Parent {
		p := flat.Nodes[cur].Parent
		if p == sqlir.InvalidNode {
			break
		}
		pk := flat.Kind(p)
		if (pk == googlesql.ASTNodeKindAstQuery || pk == googlesql.ASTNodeKindAstSubpipeline) && isPipeOperatorKind(flat.Kind(cur)) {
			return cur, p
		}
	}

	return sqlir.InvalidNode, sqlir.InvalidNode
}

func pipeAsMatchesAlias(flat *sqlir.FlatAST, op uint32, targetAlias string) bool {
	al := flat.ChildByKind(op, googlesql.ASTNodeKindAstAlias)
	if al == sqlir.InvalidNode {
		return false
	}
	id := flat.ChildByKind(al, googlesql.ASTNodeKindAstIdentifier)

	return id != sqlir.InvalidNode && strings.EqualFold(flat.IdentName(id), targetAlias)
}

func baseQueryMatchesPipeAlias(
	flat *sqlir.FlatAST,
	pipeOwner uint32,
	targetAlias string,
	pipeCols []pipeColumnInfo,
) []pipeColumnInfo {
	fq := flat.ChildByKind(pipeOwner, googlesql.ASTNodeKindAstFromQuery)
	if fq == sqlir.InvalidNode {
		return nil
	}

	fc := flat.ChildByKind(fq, googlesql.ASTNodeKindAstFromClause)
	if fc == sqlir.InvalidNode {
		return nil
	}

	end := flat.Nodes[fc].SubtreeEnd
	for i := fc; i < end; i++ {
		switch flat.Kind(i) {
		case googlesql.ASTNodeKindAstTablePathExpression:
			if flatTablePathMatchesAlias(flat, i, targetAlias) {
				return pipeCols
			}
		case googlesql.ASTNodeKindAstTableSubquery:
			if al := flat.ChildByKind(i, googlesql.ASTNodeKindAstAlias); al != sqlir.InvalidNode {
				if id := flat.ChildByKind(al, googlesql.ASTNodeKindAstIdentifier); id != sqlir.InvalidNode &&
					strings.EqualFold(flat.IdentName(id), targetAlias) {
					return pipeCols
				}
			}
		default:
		}
	}

	return nil
}

func isPipeOperatorKind(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstPipeSelect,
		googlesql.ASTNodeKindAstPipeExtend,
		googlesql.ASTNodeKindAstPipeRename,
		googlesql.ASTNodeKindAstPipeDrop,
		googlesql.ASTNodeKindAstPipeSet,
		googlesql.ASTNodeKindAstPipeWhere,
		googlesql.ASTNodeKindAstPipeLimitOffset,
		googlesql.ASTNodeKindAstPipeOrderBy,
		googlesql.ASTNodeKindAstPipeAggregate,
		googlesql.ASTNodeKindAstPipeDistinct,
		googlesql.ASTNodeKindAstPipeTablesample,
		googlesql.ASTNodeKindAstPipeJoin,
		googlesql.ASTNodeKindAstPipeCall,
		googlesql.ASTNodeKindAstPipeWindow,
		googlesql.ASTNodeKindAstPipeAs,
		googlesql.ASTNodeKindAstPipePivot,
		googlesql.ASTNodeKindAstPipeUnpivot,
		googlesql.ASTNodeKindAstPipeMatchRecognize,
		googlesql.ASTNodeKindAstPipeSetOperation,
		googlesql.ASTNodeKindAstPipeWith,
		googlesql.ASTNodeKindAstPipeAssert,
		googlesql.ASTNodeKindAstPipeLog,
		googlesql.ASTNodeKindAstPipeDescribe,
		googlesql.ASTNodeKindAstPipeStaticDescribe,
		googlesql.ASTNodeKindAstPipeTee,
		googlesql.ASTNodeKindAstPipeFork,
		googlesql.ASTNodeKindAstPipeIf,
		googlesql.ASTNodeKindAstPipeRecursiveUnion,
		googlesql.ASTNodeKindAstPipeCreateTable,
		googlesql.ASTNodeKindAstPipeExportData,
		googlesql.ASTNodeKindAstPipeInsert:
		return true
	default:
		return false
	}
}

func lookupTableMetaByParts(snap *DocumentSnapshot, tableParts []string) *catalog.TableMeta {
	return lookupTableMetaByPartsAt(snap, tableParts, -1)
}

func lookupTableMetaByPartsAt(snap *DocumentSnapshot, tableParts []string, origOff int) *catalog.TableMeta {
	norm := normalizeASTTableParts(tableParts)
	if len(norm) == 0 {
		return nil
	}

	isTempPath := len(norm) == 1 || (len(norm) == 2 && strings.EqualFold(norm[0], "_SESSION"))
	defProj, defDS := storeDefaultProjectDataset(snap)
	targetRef := tableRefFromPath(norm, defProj, defDS)
	targetKey := targetRef.NormalizedKey()
	tableName := norm[len(norm)-1]

	for _, tt := range slices.Backward(snap.TempTables) {
		if origOff >= 0 && tempTableEffectiveEnd(tt) > origOff {
			continue
		}

		if tt.Dropped {
			if matchesOverlayTableEntry(tt, tt.IsTemp, isTempPath, tableName, targetKey) {
				break
			}

			continue
		}

		if tt.Meta != nil && matchesOverlayTableEntry(tt, tt.Meta.IsTemp, isTempPath, tableName, targetKey) {
			return tt.Meta
		}
	}

	if snap.Store != nil {
		if meta, ok := snap.Store.BorrowTableFolded(targetRef); ok {
			return meta
		}
	}

	return nil
}

func tempTableEffectiveEnd(tt TempTableInfo) int {
	if tt.StmtOrigSpan.End != 0 {
		return tt.StmtOrigSpan.End
	}

	return tt.OrigSpan.End
}

func matchesOverlayTableEntry(tt TempTableInfo, entryIsTemp, isTempPath bool, tableName, targetKey string) bool {
	if entryIsTemp {
		return isTempPath && strings.EqualFold(tt.Ref.Table, tableName)
	}

	return tt.Ref.NormalizedKey() == targetKey
}

func activeTempTablesAt(snap *DocumentSnapshot, origOff int) []TempTableInfo {
	if snap == nil || len(snap.TempTables) == 0 {
		return nil
	}

	order := make([]string, 0, len(snap.TempTables))
	byKey := make(map[string]TempTableInfo, len(snap.TempTables))
	for _, tt := range snap.TempTables {
		if origOff >= 0 && tempTableEffectiveEnd(tt) > origOff {
			continue
		}

		key := tempTableStateKey(tt)
		if tt.Dropped {
			delete(byKey, key)

			continue
		}

		if tt.Meta == nil {
			continue
		}

		if _, exists := byKey[key]; !exists {
			order = append(order, key)
		}
		byKey[key] = tt
	}

	out := make([]TempTableInfo, 0, len(byKey))
	for _, k := range order {
		if tt, ok := byKey[k]; ok {
			out = append(out, tt)
		}
	}

	return out
}

func tempTableStateKey(tt TempTableInfo) string {
	if tt.IsTemp || (tt.Meta != nil && tt.Meta.IsTemp) {
		return "T:" + strings.ToLower(tt.Ref.Table)
	}

	return "O:" + tt.Ref.NormalizedKey()
}

func reverseStrings(s []string) {
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
}

func findTablePartsForAliasInTokens(src string, toks []syntax.Token, alias string) []string {
	nonTrivia := tokscan.NonTrivia(toks)

	return tokscan.FindTablePartsForAlias(src, nonTrivia, alias, func(word string) bool {
		_, isKW := sqlKeywordSet[strings.ToUpper(word)]

		return isKW
	})
}

func isAfterTableKeyword(prefix string) bool {
	toks := syntax.Scan(prefix)
	i := len(toks) - 1
	if i >= 0 && toks[i].Kind == syntax.TokenIdent {
		i--
	}

	i = tokscan.PrevNonTrivia(toks, i)
	if i < 0 {
		return false
	}

	kw := strings.ToUpper(toks[i].Text(prefix))
	switch kw {
	case "JOIN", "INTO", "TABLE", "UPDATE":
		return true
	case "FROM":
		return !isExpressionFromKeyword(prefix, toks, i)
	default:
		return false
	}
}
