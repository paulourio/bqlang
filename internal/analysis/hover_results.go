package analysis

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/funcdocs"
	"github.com/paulourio/bqlang/internal/sqlir"
)

const (
	maxExprSnippetLines  = 6
	maxExprSnippetChars  = 320
	maxDisplayedDeps     = 12
	maxTransitiveSources = 4
	maxLineageDepth      = 32
)

var simpleBacktickTypeRe = regexp.MustCompile("^`([A-Z][A-Z0-9_]+)`$")

type setOpColInfo struct {
	opLabel   string
	branchIDs []int32
}

type flatWithEntryRecord struct {
	lowerName    string
	outputColIDs []int32
	start        int
	end          int
}

type flatResolvedLineage struct {
	fr        *sqlir.FlatResolved
	computed  map[int32]*sqlir.ComputedColInfo
	setOpCols map[int32]*setOpColInfo
	colLinks  map[int32][]int32
	cteOwner  map[int32]string
	withDefs  []flatWithEntryRecord
}

type aliasTargetKind int

const (
	aliasTargetSelectColumn aliasTargetKind = iota
	aliasTargetGroupingItem
	aliasTargetPipeRenameNew
	aliasTargetPipeRenameOld
	aliasTargetPipeSet
	aliasTargetStructField
	aliasTargetCTE
)

type flatAliasTarget struct {
	kind       aliasTargetKind
	name       string
	oldName    string
	aliasStart int
	aliasEnd   int
	exprNode   uint32
	exprStart  int
	exprEnd    int
	roleLabel  string
	selectIdx  int
	selectNode uint32
}

type depKind int

const (
	depColumn depKind = iota
	depDerived
	depWindowColumn
	depParam
	depVariable
	depSysVar
	depTable
)

type exprDependency struct {
	kind       depKind
	label      string
	sqlType    string
	badges     string
	viaSources []string
}

func flatColOrigin(fr *sqlir.FlatResolved, colID int32) (colOrigin, bool) {
	return flatColOriginDepth(fr, colID, 0)
}

func flatColOriginDepth(fr *sqlir.FlatResolved, colID int32, depth int) (colOrigin, bool) {
	if fr == nil || colID == 0 || depth > 8 {
		return colOrigin{}, false
	}

	origins := fr.OriginsForColumn(colID)
	if len(origins) == 0 {
		return flatArrayScanOrigin(fr, colID, depth)
	}

	orig := origins[0]
	for _, cand := range origins {
		if !cand.PartitionOnly && cand.ColPath != "" {
			orig = cand
			break
		}
	}

	sc, ok := fr.ScanByID(orig.ScanID)
	if !ok {
		return colOrigin{}, false
	}

	var path []string
	if orig.ColPath != "" && strings.IndexByte(orig.ColPath, '.') >= 0 {
		path = strings.Split(orig.ColPath, ".")
	}

	return colOrigin{
		meta:     sc.Meta,
		colName:  orig.ColPath,
		isPseudo: orig.IsPseudo,
		path:     path,
	}, true
}

func flatArrayScanOrigin(fr *sqlir.FlatResolved, colID int32, depth int) (colOrigin, bool) {
	for i := range fr.ArrayScans {
		as := &fr.ArrayScans[i]
		if as.ElemColID == colID && as.ArrayExprID != sqlir.InvalidNode {
			return flatExprOriginDepth(fr, as.ArrayExprID, depth+1)
		}
		limit := min(len(as.ElementColIDs), len(as.ArrayExprIDs))
		for k := range limit {
			if as.ElementColIDs[k] == colID && as.ArrayExprIDs[k] != sqlir.InvalidNode {
				return flatExprOriginDepth(fr, as.ArrayExprIDs[k], depth+1)
			}
		}
	}

	return colOrigin{}, false
}

func flatStructFieldOrigin(fr *sqlir.FlatResolved, sf *sqlir.StructFieldRef) (colOrigin, bool) {
	if sf == nil || sf.BaseColID == 0 {
		return colOrigin{}, false
	}

	if sf.ScanID != 0 && sf.FieldPath != "" {
		if sc, ok := fr.ScanByID(sf.ScanID); ok && sc.Meta != nil {
			isPseudo := false
			if origins := fr.OriginsForColumn(sf.BaseColID); len(origins) > 0 {
				isPseudo = origins[0].IsPseudo
			}

			return colOrigin{
				meta:     sc.Meta,
				colName:  sf.FieldPath,
				isPseudo: isPseudo,
				path:     strings.Split(sf.FieldPath, "."),
			}, true
		}
	}

	baseOrig, ok := flatColOrigin(fr, sf.BaseColID)
	if !ok || baseOrig.meta == nil {
		return colOrigin{}, false
	}

	fullPath := resolveFieldPathFromIndices(baseOrig, sf.FieldIdxs)
	if fullPath == "" {
		return colOrigin{}, false
	}

	return colOrigin{
		meta:     baseOrig.meta,
		colName:  fullPath,
		isPseudo: baseOrig.isPseudo,
		path:     strings.Split(fullPath, "."),
	}, true
}

func flatExprOrigin(fr *sqlir.FlatResolved, exprID uint32) (colOrigin, bool) {
	return flatExprOriginDepth(fr, exprID, 0)
}

func flatExprOriginDepth(fr *sqlir.FlatResolved, exprID uint32, depth int) (colOrigin, bool) {
	if fr == nil || exprID == sqlir.InvalidNode || int(exprID) >= len(fr.Exprs) || depth > 8 {
		return colOrigin{}, false
	}

	e := fr.Exprs[exprID]
	switch googlesql.ResolvedNodeKind(e.Kind) {
	case googlesql.ResolvedNodeKindResolvedColumnRef:
		return flatColOriginDepth(fr, e.ColID, depth)
	case googlesql.ResolvedNodeKindResolvedGetStructField:
		if int(e.AuxIdx) < len(fr.StructFields) {
			return flatStructFieldOrigin(fr, &fr.StructFields[e.AuxIdx])
		}
	default:
	}

	return colOrigin{}, false
}

func buildFlatResolvedLineage(fr *sqlir.FlatResolved) *flatResolvedLineage {
	lin := &flatResolvedLineage{fr: fr}
	if len(fr.ComputedCols) > 0 {
		lin.computed = make(map[int32]*sqlir.ComputedColInfo, len(fr.ComputedCols))
		for i := range fr.ComputedCols {
			cc := &fr.ComputedCols[i]
			if cc.ColID != 0 {
				lin.computed[cc.ColID] = cc
			}
		}
	}

	if len(fr.WithEntries) > 0 || len(fr.WithRefs) > 0 {
		lin.cteOwner = make(map[int32]string)
		if len(fr.WithRefs) > 0 {
			lin.colLinks = make(map[int32][]int32)
		}
		buildFlatWithLineage(fr, lin)
	}

	if len(fr.SetOps) > 0 {
		lin.setOpCols = make(map[int32]*setOpColInfo)
		if lin.colLinks == nil {
			lin.colLinks = make(map[int32][]int32)
		}
		buildFlatSetOpLineage(fr, lin)
	}

	if len(fr.RecursiveScans) > 0 {
		if lin.setOpCols == nil {
			lin.setOpCols = make(map[int32]*setOpColInfo)
		}
		if lin.colLinks == nil {
			lin.colLinks = make(map[int32][]int32)
		}
		buildFlatRecursiveLineage(fr, lin)
	}

	return lin
}

func buildFlatWithLineage(fr *sqlir.FlatResolved, lin *flatResolvedLineage) {
	fallbackByName := make(map[string]int, len(fr.WithEntries))
	for i := range fr.WithEntries {
		we := &fr.WithEntries[i]
		fallbackByName[we.LowerName] = i
		subStart, subEnd, _ := fr.SubtreeByteRange(we.SubqueryNode)
		lin.withDefs = append(lin.withDefs, flatWithEntryRecord{
			lowerName:    we.LowerName,
			outputColIDs: we.OutputColIDs,
			start:        subStart,
			end:          subEnd,
		})
		for _, id := range we.OutputColIDs {
			lin.cteOwner[id] = we.Name
		}
	}

	for i := range fr.WithRefs {
		wr := &fr.WithRefs[i]
		weIdx := resolveFlatWithEntryIdx(fr, wr, fallbackByName)
		if weIdx < 0 {
			continue
		}

		we := &fr.WithEntries[weIdx]
		limit := min(len(wr.ColIDs), len(we.OutputColIDs))
		for k := range limit {
			refID := wr.ColIDs[k]
			srcID := we.OutputColIDs[k]
			lin.cteOwner[refID] = wr.Name
			lin.colLinks[refID] = append(lin.colLinks[refID], srcID)
		}
	}
}

func resolveFlatWithEntryIdx(fr *sqlir.FlatResolved, wr *sqlir.WithRefInfo, fallbackByName map[string]int) int {
	if int(wr.NodeIdx) < len(fr.Exprs) {
		for cur := fr.Exprs[wr.NodeIdx].Parent; cur != sqlir.InvalidNode && int(cur) < len(fr.Exprs); cur = fr.Exprs[cur].Parent {
			if fr.ExprKind(cur) != googlesql.ResolvedNodeKindResolvedWithScan {
				continue
			}

			if idx := matchWithEntryInScan(fr, cur, wr); idx >= 0 {
				return idx
			}
		}
	}

	if idx, ok := fallbackByName[wr.LowerName]; ok {
		return idx
	}

	return -1
}

func matchWithEntryInScan(fr *sqlir.FlatResolved, withScanIdx uint32, wr *sqlir.WithRefInfo) int {
	isRecursive := fr.Exprs[withScanIdx].Flags&sqlir.ResolvedExprFlagRecursive != 0
	for i := range fr.WithEntries {
		we := &fr.WithEntries[i]
		if int(we.NodeIdx) >= len(fr.Exprs) || fr.Exprs[we.NodeIdx].Parent != withScanIdx || we.LowerName != wr.LowerName {
			continue
		}

		if isRecursive || wr.NodeIdx >= fr.Exprs[we.NodeIdx].SubtreeEnd {
			return i
		}
	}

	return -1
}

func buildFlatSetOpLineage(fr *sqlir.FlatResolved, lin *flatResolvedLineage) {
	for i := range fr.SetOps {
		so := &fr.SetOps[i]
		opLabel := formatFlatSetOpType(so.OpType)
		for _, inCols := range so.InputColIDLists {
			limit := min(len(so.OutputColIDs), len(inCols))
			for k := range limit {
				outID := so.OutputColIDs[k]
				inID := inCols[k]
				lin.colLinks[outID] = append(lin.colLinks[outID], inID)
				entry := lin.setOpCols[outID]
				if entry == nil {
					entry = &setOpColInfo{opLabel: opLabel}
					lin.setOpCols[outID] = entry
				}
				entry.branchIDs = append(entry.branchIDs, inID)
			}
		}
	}
}

func buildFlatRecursiveLineage(fr *sqlir.FlatResolved, lin *flatResolvedLineage) {
	if len(fr.RecursiveScans) == 0 {
		return
	}

	byNode := make(map[uint32]*sqlir.RecursiveScanInfo, len(fr.RecursiveScans))
	for i := range fr.RecursiveScans {
		rs := &fr.RecursiveScans[i]
		byNode[rs.NodeIdx] = rs
		opLabel := formatRecursiveOpType(rs.OpType)

		for k, outID := range rs.OutputColIDs {
			entry := lin.setOpCols[outID]
			if entry == nil {
				entry = &setOpColInfo{opLabel: opLabel}
				lin.setOpCols[outID] = entry
			}

			if k < len(rs.NonRecursiveColIDs) {
				nonRecID := rs.NonRecursiveColIDs[k]
				lin.colLinks[outID] = append(lin.colLinks[outID], nonRecID)
				entry.branchIDs = append(entry.branchIDs, nonRecID)
			}
			if k < len(rs.RecursiveColIDs) {
				recID := rs.RecursiveColIDs[k]
				lin.colLinks[outID] = append(lin.colLinks[outID], recID)
				entry.branchIDs = append(entry.branchIDs, recID)
			}
		}
	}

	for i := range fr.RecursiveRefs {
		rr := &fr.RecursiveRefs[i]
		rs := byNode[rr.RecursiveScanNode]
		if rs == nil {
			continue
		}

		limit := min(len(rr.ColIDs), len(rs.NonRecursiveColIDs))
		for k := range limit {
			lin.colLinks[rr.ColIDs[k]] = append(lin.colLinks[rr.ColIDs[k]], rs.NonRecursiveColIDs[k])
		}
	}
}

func formatFlatSetOpType(op googlesql.ResolvedSetOperationScanEnums_SetOperationType) string {
	switch op {
	case googlesql.ResolvedSetOperationScanEnums_SetOperationTypeUnionAll:
		return "UNION ALL"
	case googlesql.ResolvedSetOperationScanEnums_SetOperationTypeUnionDistinct:
		return "UNION DISTINCT"
	case googlesql.ResolvedSetOperationScanEnums_SetOperationTypeIntersectAll:
		return "INTERSECT ALL"
	case googlesql.ResolvedSetOperationScanEnums_SetOperationTypeIntersectDistinct:
		return "INTERSECT DISTINCT"
	case googlesql.ResolvedSetOperationScanEnums_SetOperationTypeExceptAll:
		return "EXCEPT ALL"
	case googlesql.ResolvedSetOperationScanEnums_SetOperationTypeExceptDistinct:
		return "EXCEPT DISTINCT"
	default:
		return "UNION"
	}
}

func formatRecursiveOpType(op googlesql.ResolvedRecursiveScanEnums_RecursiveSetOperationType) string {
	switch op {
	case googlesql.ResolvedRecursiveScanEnums_RecursiveSetOperationTypeUnionDistinct:
		return "UNION DISTINCT"
	default:
		return "UNION ALL"
	}
}

func (lin *flatResolvedLineage) resolveSetOp(colID int32) (*setOpColInfo, bool) {
	if len(lin.setOpCols) == 0 {
		return nil, false
	}
	if so, ok := lin.setOpCols[colID]; ok {
		return so, true
	}
	if len(lin.colLinks) == 0 {
		return nil, false
	}

	return lin.resolveSetOpDepth(colID, 0, make(map[int32]bool))
}

func (lin *flatResolvedLineage) resolveSetOpDepth(colID int32, depth int, seen map[int32]bool) (*setOpColInfo, bool) {
	if depth > maxLineageDepth || seen[colID] {
		return nil, false
	}
	seen[colID] = true

	if so, ok := lin.setOpCols[colID]; ok {
		return so, true
	}

	for _, nextID := range lin.colLinks[colID] {
		if so, ok := lin.resolveSetOpDepth(nextID, depth+1, seen); ok {
			return so, true
		}
	}

	return nil, false
}

func (lin *flatResolvedLineage) resolveComputed(colID int32) (*sqlir.ComputedColInfo, bool) {
	if len(lin.computed) == 0 {
		return nil, false
	}
	if info, ok := lin.computed[colID]; ok {
		return info, true
	}
	if len(lin.colLinks) == 0 {
		return nil, false
	}

	return lin.resolveComputedDepth(colID, 0, make(map[int32]bool))
}

func (lin *flatResolvedLineage) resolveComputedDepth(colID int32, depth int, seen map[int32]bool) (*sqlir.ComputedColInfo, bool) {
	if depth > maxLineageDepth || seen[colID] {
		return nil, false
	}
	seen[colID] = true

	if info, ok := lin.computed[colID]; ok {
		return info, true
	}

	for _, nextID := range lin.colLinks[colID] {
		if info, ok := lin.resolveComputedDepth(nextID, depth+1, seen); ok {
			return info, true
		}
	}

	return nil, false
}

func findFlatAliasTargetAtOffset(flat *sqlir.FlatAST, off int) (flatAliasTarget, bool) {
	if flat == nil || len(flat.Nodes) == 0 {
		return flatAliasTarget{}, false
	}

	var best flatAliasTarget
	bestLen := int(^uint(0) >> 1)
	found := false

	for i := uint32(0); int(i) < len(flat.Nodes); i++ {
		cand, ok := flatAliasTargetFromNode(flat, i, off)
		if !ok {
			continue
		}

		spanLen := cand.aliasEnd - cand.aliasStart
		if !found || spanLen < bestLen {
			best = cand
			bestLen = spanLen
			found = true
		}
	}

	return best, found
}

func flatAliasTargetFromNode(flat *sqlir.FlatAST, id uint32, off int) (flatAliasTarget, bool) {
	switch flat.Kind(id) {
	case googlesql.ASTNodeKindAstSelectColumn:
		return flatAliasTargetFromSelectCol(flat, id, off)
	case googlesql.ASTNodeKindAstGroupingItem:
		return flatAliasTargetFromGroupingItem(flat, id, off)
	case googlesql.ASTNodeKindAstPipeRenameItem:
		return flatAliasTargetFromPipeRename(flat, id, off)
	case googlesql.ASTNodeKindAstPipeSetItem:
		return flatAliasTargetFromPipeSet(flat, id, off)
	case googlesql.ASTNodeKindAstStructConstructorArg:
		return flatAliasTargetFromStructArg(flat, id, off)
	case googlesql.ASTNodeKindAstAliasedQuery:
		return flatAliasTargetFromCTE(flat, id, off)
	default:
		return flatAliasTarget{}, false
	}
}

func flatAliasTargetFromSelectCol(flat *sqlir.FlatAST, sc uint32, off int) (flatAliasTarget, bool) {
	al := flat.ChildByKind(sc, googlesql.ASTNodeKindAstAlias)
	name, s, e, ok := flatAliasIdentAtOffset(flat, al, off)
	if !ok {
		return flatAliasTarget{}, false
	}

	expr := flat.Nodes[sc].FirstChild
	es, ee, _ := flat.NodeSpan(expr)
	idx, sel := flatSelectColumnPosition(flat, sc)

	return flatAliasTarget{
		kind:       aliasTargetSelectColumn,
		name:       name,
		aliasStart: s,
		aliasEnd:   e,
		exprNode:   expr,
		exprStart:  es,
		exprEnd:    ee,
		roleLabel:  enclosingFlatColumnRole(flat, sc),
		selectIdx:  idx,
		selectNode: sel,
	}, true
}

func flatAliasTargetFromGroupingItem(flat *sqlir.FlatAST, gi uint32, off int) (flatAliasTarget, bool) {
	al := flat.ChildByKind(gi, googlesql.ASTNodeKindAstAlias)
	name, s, e, ok := flatAliasIdentAtOffset(flat, al, off)
	if !ok {
		return flatAliasTarget{}, false
	}

	expr := flat.Nodes[gi].FirstChild
	es, ee, _ := flat.NodeSpan(expr)

	return flatAliasTarget{
		kind:       aliasTargetGroupingItem,
		name:       name,
		aliasStart: s,
		aliasEnd:   e,
		exprNode:   expr,
		exprStart:  es,
		exprEnd:    ee,
		roleLabel:  "group key",
		selectIdx:  -1,
		selectNode: sqlir.InvalidNode,
	}, true
}

func flatAliasTargetFromPipeRename(flat *sqlir.FlatAST, ri uint32, off int) (flatAliasTarget, bool) {
	oldID := flat.Nodes[ri].FirstChild
	if oldID == sqlir.InvalidNode {
		return flatAliasTarget{}, false
	}

	newID := flat.Nodes[oldID].NextSibling
	oldName := flat.IdentName(oldID)
	newName := ""
	if newID != sqlir.InvalidNode {
		newName = flat.IdentName(newID)
	}

	if newID != sqlir.InvalidNode {
		if s, e, ok := flat.NodeSpan(newID); ok && off >= s && off < e && newName != "" {
			return flatAliasTarget{
				kind:       aliasTargetPipeRenameNew,
				name:       newName,
				oldName:    oldName,
				aliasStart: s,
				aliasEnd:   e,
				exprNode:   sqlir.InvalidNode,
				roleLabel:  enclosingFlatColumnRole(flat, ri),
				selectIdx:  -1,
				selectNode: sqlir.InvalidNode,
			}, true
		}
	}

	if s, e, ok := flat.NodeSpan(oldID); ok && off >= s && off < e && oldName != "" {
		return flatAliasTarget{
			kind:       aliasTargetPipeRenameOld,
			name:       oldName,
			oldName:    oldName,
			aliasStart: s,
			aliasEnd:   e,
			exprNode:   sqlir.InvalidNode,
			roleLabel:  enclosingFlatColumnRole(flat, ri),
			selectIdx:  -1,
			selectNode: sqlir.InvalidNode,
		}, true
	}

	return flatAliasTarget{}, false
}

func flatAliasTargetFromPipeSet(flat *sqlir.FlatAST, si uint32, off int) (flatAliasTarget, bool) {
	colID := flat.Nodes[si].FirstChild
	if colID == sqlir.InvalidNode {
		return flatAliasTarget{}, false
	}

	s, e, ok := flat.NodeSpan(colID)
	if !ok || off < s || off >= e {
		return flatAliasTarget{}, false
	}

	name := flat.IdentName(colID)
	if name == "" {
		return flatAliasTarget{}, false
	}

	expr := flat.Nodes[colID].NextSibling
	es, ee, _ := flat.NodeSpan(expr)

	return flatAliasTarget{
		kind:       aliasTargetPipeSet,
		name:       name,
		aliasStart: s,
		aliasEnd:   e,
		exprNode:   expr,
		exprStart:  es,
		exprEnd:    ee,
		roleLabel:  enclosingFlatColumnRole(flat, si),
		selectIdx:  -1,
		selectNode: sqlir.InvalidNode,
	}, true
}

func flatAliasTargetFromStructArg(flat *sqlir.FlatAST, arg uint32, off int) (flatAliasTarget, bool) {
	al := flat.ChildByKind(arg, googlesql.ASTNodeKindAstAlias)
	name, s, e, ok := flatAliasIdentAtOffset(flat, al, off)
	if !ok {
		return flatAliasTarget{}, false
	}

	expr := flat.Nodes[arg].FirstChild
	es, ee, _ := flat.NodeSpan(expr)

	return flatAliasTarget{
		kind:       aliasTargetStructField,
		name:       name,
		aliasStart: s,
		aliasEnd:   e,
		exprNode:   expr,
		exprStart:  es,
		exprEnd:    ee,
		roleLabel:  "struct field",
		selectIdx:  -1,
		selectNode: sqlir.InvalidNode,
	}, true
}

func flatAliasTargetFromCTE(flat *sqlir.FlatAST, aq uint32, off int) (flatAliasTarget, bool) {
	al := flat.ChildByKind(aq, googlesql.ASTNodeKindAstIdentifier)
	if al == sqlir.InvalidNode {
		return flatAliasTarget{}, false
	}

	s, e, ok := flat.NodeSpan(al)
	if !ok || off < s || off >= e {
		return flatAliasTarget{}, false
	}

	name := flat.IdentName(al)
	if name == "" {
		return flatAliasTarget{}, false
	}

	var es, ee int
	if q := flat.ChildByKind(aq, googlesql.ASTNodeKindAstQuery); q != sqlir.InvalidNode {
		es, ee, _ = flat.NodeSpan(q)
	}

	return flatAliasTarget{
		kind:       aliasTargetCTE,
		name:       name,
		aliasStart: s,
		aliasEnd:   e,
		exprNode:   aq,
		exprStart:  es,
		exprEnd:    ee,
		selectIdx:  -1,
		selectNode: sqlir.InvalidNode,
	}, true
}

func flatAliasIdentAtOffset(flat *sqlir.FlatAST, al uint32, off int) (name string, start, end int, ok bool) {
	if al == sqlir.InvalidNode {
		return "", 0, 0, false
	}

	ident := flat.ChildByKind(al, googlesql.ASTNodeKindAstIdentifier)
	if ident == sqlir.InvalidNode {
		return "", 0, 0, false
	}

	start, end, hasLoc := flat.NodeSpan(ident)
	if !hasLoc || off < start || off >= end {
		return "", 0, 0, false
	}

	name = flat.IdentName(ident)
	if name == "" {
		return "", 0, 0, false
	}

	return name, start, end, true
}

func flatSelectColumnPosition(flat *sqlir.FlatAST, sc uint32) (int, uint32) {
	sl := flat.Nodes[sc].Parent
	if sl == sqlir.InvalidNode || flat.Kind(sl) != googlesql.ASTNodeKindAstSelectList {
		return -1, sqlir.InvalidNode
	}

	sel := flat.Nodes[sl].Parent
	if sel != sqlir.InvalidNode && flat.Kind(sel) != googlesql.ASTNodeKindAstSelect {
		sel = sqlir.InvalidNode
	}

	idx := 0
	for c := flat.Nodes[sl].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if flat.Kind(c) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}
		if c == sc {
			return idx, sel
		}
		if isFlatStarExpr(flat, flat.Nodes[c].FirstChild) {
			return -1, sel
		}
		idx++
	}

	return -1, sel
}

func isFlatStarExpr(flat *sqlir.FlatAST, ex uint32) bool {
	if ex == sqlir.InvalidNode {
		return false
	}

	switch flat.Kind(ex) {
	case googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstDotStar,
		googlesql.ASTNodeKindAstStarWithModifiers:
		return true
	default:
		return false
	}
}

func enclosingFlatColumnRole(flat *sqlir.FlatAST, id uint32) string {
	for cur := flat.Nodes[id].Parent; cur != sqlir.InvalidNode; cur = flat.Nodes[cur].Parent {
		if role, ok := flatColumnRoleForAncestor(flat, cur); ok {
			return role
		}
	}

	return "output column"
}

func flatColumnRoleForAncestor(flat *sqlir.FlatAST, cur uint32) (string, bool) {
	switch flat.Kind(cur) {
	case googlesql.ASTNodeKindAstAliasedQuery:
		if al := flat.ChildByKind(cur, googlesql.ASTNodeKindAstIdentifier); al != sqlir.InvalidNode {
			if name := flat.IdentName(al); name != "" {
				return fmt.Sprintf("CTE `%s`", name), true
			}
		}
		return "CTE column", true
	case googlesql.ASTNodeKindAstTableSubquery:
		if name := flatChildAliasName(flat, cur); name != "" {
			return fmt.Sprintf("subquery `%s`", name), true
		}
		return "subquery column", true
	case googlesql.ASTNodeKindAstExpressionSubquery:
		return "subquery column", true
	default:
		return "", false
	}
}

func flatChildAliasName(flat *sqlir.FlatAST, id uint32) string {
	al := flat.ChildByKind(id, googlesql.ASTNodeKindAstAlias)
	if al == sqlir.InvalidNode {
		return ""
	}

	ident := flat.ChildByKind(al, googlesql.ASTNodeKindAstIdentifier)
	if ident == sqlir.InvalidNode {
		return ""
	}

	return flat.IdentName(ident)
}

func hoverResultAliasFromFlatResolved(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	lineage *lazyFlatLineage,
	localOff int,
) *Hover {
	if st.FlatAST == nil {
		return nil
	}

	target, ok := findFlatAliasTargetAtOffset(st.FlatAST, localOff)
	if !ok {
		return nil
	}

	lin := lineage.get()
	switch target.kind {
	case aliasTargetCTE:
		return hoverFlatCTEDefinition(snap, st, fr, lin, target)
	case aliasTargetStructField:
		return hoverFlatStructFieldAlias(snap, st, fr, lin, target)
	case aliasTargetPipeRenameNew, aliasTargetPipeRenameOld:
		return hoverFlatPipeRenameAlias(snap, st, fr, lin, target)
	case aliasTargetSelectColumn, aliasTargetGroupingItem, aliasTargetPipeSet:
		return hoverFlatComputedOrSelectAlias(snap, st, fr, lin, target)
	default:
		return nil
	}
}

func hoverFlatCTEDefinition(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	lineage *flatResolvedLineage,
	target flatAliasTarget,
) *Hover {
	cols := lineage.lookupWithDef(target.name, target.aliasEnd, target.exprStart, target.exprEnd)
	if cols == nil {
		return nil
	}

	return renderFlatCTEHoverCard(snap, st, fr, target.name, cols, target.aliasStart, target.aliasEnd)
}

func matchesCTEDefName(recName, key string) bool {
	if recName == key {
		return true
	}
	// GoogleSQL disambiguates shadowed CTE names by appending "_<N>".
	if len(recName) <= len(key)+1 || !strings.HasPrefix(recName, key) || recName[len(key)] != '_' {
		return false
	}
	for i := len(key) + 1; i < len(recName); i++ {
		if recName[i] < '0' || recName[i] > '9' {
			return false
		}
	}

	return true
}

func (lin *flatResolvedLineage) lookupWithDefBySpan(key string, exprStart, exprEnd int) []int32 {
	if exprStart >= exprEnd {
		return nil
	}

	var (
		spanBest []int32
		bestLen  = int(^uint(0) >> 1)
	)
	for _, rec := range lin.withDefs {
		if !matchesCTEDefName(rec.lowerName, key) || len(rec.outputColIDs) == 0 {
			continue
		}
		if rec.start >= exprStart && rec.end <= exprEnd && rec.end > rec.start {
			if spanLen := rec.end - rec.start; spanLen < bestLen {
				bestLen = spanLen
				spanBest = rec.outputColIDs
			}
		}
	}

	return spanBest
}

func (lin *flatResolvedLineage) lookupWithDef(name string, aliasEnd, exprStart, exprEnd int) []int32 {
	key := strings.ToLower(name)
	if cols := lin.lookupWithDefBySpan(key, exprStart, exprEnd); cols != nil {
		return cols
	}

	var (
		bestCols []int32
		bestDist = int(^uint(0) >> 1)
		fallback []int32
	)
	for _, rec := range lin.withDefs {
		if !matchesCTEDefName(rec.lowerName, key) || len(rec.outputColIDs) == 0 {
			continue
		}
		if fallback == nil && rec.lowerName == key {
			fallback = rec.outputColIDs
		}
		if rec.start >= aliasEnd && rec.start-aliasEnd < bestDist {
			bestDist = rec.start - aliasEnd
			bestCols = rec.outputColIDs
		}
	}
	if bestCols != nil {
		return bestCols
	}

	return fallback
}

func renderFlatCTEHoverCard(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	qname string,
	colIDs []int32,
	s, e int,
) *Hover {
	var b strings.Builder
	fmt.Fprintf(&b, "### CTE `%s`\n", qname)
	if len(colIDs) > 0 {
		b.WriteString("\n| Column | Type |\n|---|---|\n")
		shown := 0
		totalValid := 0
		for _, id := range colIDs {
			c, ok := fr.ColumnByID(id)
			if !ok {
				continue
			}
			totalValid++
			if shown >= maxHoverTableRows {
				continue
			}
			fmt.Fprintf(
				&b,
				"| `%s` | `%s` |\n",
				escapeMarkdownTableCell(c.Name),
				escapeMarkdownTableCell(fr.TypeName(c.TypeID)),
			)
			shown++
		}
		if rem := totalValid - shown; rem > 0 {
			fmt.Fprintf(&b, "\n*... +%d more columns*\n", rem)
		}
	}

	return makeHoverAtLocalSpan(snap, st, b.String(), s, e)
}

func hoverFlatComputedOrSelectAlias(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	lineage *flatResolvedLineage,
	target flatAliasTarget,
) *Hover {
	exprSQL := formatExprSnippet(st.SQL, target.exprStart, target.exprEnd)

	if info, matched := matchFlatComputedColForTarget(lineage, target); matched {
		return renderFlatComputedColHover(snap, st, fr, lineage, target.name, target.roleLabel, exprSQL, info, target.aliasStart, target.aliasEnd)
	}

	if exprID, matched := findOutermostFlatResolvedExprInSpan(fr, target.exprStart, target.exprEnd); matched {
		return renderFlatResolvedExprAliasHover(snap, st, fr, lineage, target, exprSQL, exprID)
	}

	if col, matched := resolveFlatPassthroughColumn(st.FlatAST, fr, target); matched {
		return renderFlatResolvedColumnAsAlias(snap, st, fr, lineage, target.name, target.roleLabel, exprSQL, col, target.aliasStart, target.aliasEnd)
	}

	return nil
}

func hoverFlatStructFieldAlias(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	lineage *flatResolvedLineage,
	target flatAliasTarget,
) *Hover {
	exprID, matched := findOutermostFlatResolvedExprInSpan(fr, target.exprStart, target.exprEnd)
	if !matched {
		return nil
	}

	exprSQL := formatExprSnippet(st.SQL, target.exprStart, target.exprEnd)

	return renderFlatResolvedExprAliasHover(snap, st, fr, lineage, target, exprSQL, exprID)
}

func hoverFlatPipeRenameAlias(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	lineage *flatResolvedLineage,
	target flatAliasTarget,
) *Hover {
	col, matched := findFlatOutputOrScanColumnByName(fr, target.oldName)
	if !matched && target.name != "" && !strings.EqualFold(target.name, target.oldName) {
		col, matched = findFlatOutputOrScanColumnByName(fr, target.name)
	}
	if !matched {
		return nil
	}

	if target.kind == aliasTargetPipeRenameOld {
		if orig, ok := flatColOrigin(fr, col.ColumnID); ok && orig.meta != nil {
			if h := makeOriginColumnHover(snap, st, orig, target.aliasStart, target.aliasEnd); h != nil {
				return h
			}
		}

		return makeSimpleTypeHover(snap, st, target.name, fr.TypeName(col.TypeID), target.aliasStart, target.aliasEnd)
	}

	return renderFlatResolvedColumnAsAlias(snap, st, fr, lineage, target.name, target.roleLabel, target.oldName, col, target.aliasStart, target.aliasEnd)
}

type flatComputedMatchScore struct {
	info         *sqlir.ComputedColInfo
	nameMatch    bool
	nonSynthetic bool
	spanLen      int
	startDist    int
}

func matchFlatComputedColForTarget(lineage *flatResolvedLineage, target flatAliasTarget) (*sqlir.ComputedColInfo, bool) {
	if target.exprEnd <= target.exprStart {
		return nil, false
	}

	var best flatComputedMatchScore
	hasBest := false

	for _, info := range lineage.computed {
		if info == nil || info.ExprID == sqlir.InvalidNode {
			continue
		}

		cs, ce, ok := lineage.fr.SubtreeByteRange(info.ExprID)
		if !ok || cs < target.exprStart || ce > target.exprEnd {
			continue
		}

		colName := ""
		if col, okCol := lineage.fr.ColumnByID(info.ColID); okCol {
			colName = col.Name
		}

		cand := flatComputedMatchScore{
			info:         info,
			nameMatch:    strings.EqualFold(colName, target.name),
			nonSynthetic: colName != "" && !strings.HasPrefix(colName, "$"),
			spanLen:      ce - cs,
			startDist:    cs - target.exprStart,
		}

		if !hasBest || isBetterFlatComputedMatch(cand, best) {
			best = cand
			hasBest = true
		}
	}

	return best.info, hasBest
}

func isBetterFlatComputedMatch(a, b flatComputedMatchScore) bool {
	if a.nonSynthetic != b.nonSynthetic {
		return a.nonSynthetic
	}
	if a.nameMatch != b.nameMatch {
		return a.nameMatch
	}
	if a.spanLen != b.spanLen {
		return a.spanLen > b.spanLen
	}

	return a.startDist < b.startDist
}

func findOutermostFlatResolvedExprInSpan(fr *sqlir.FlatResolved, exprStart, exprEnd int) (uint32, bool) {
	if fr == nil || exprEnd <= exprStart {
		return sqlir.InvalidNode, false
	}

	best := sqlir.InvalidNode
	bestLen := -1

	for i := uint32(0); int(i) < len(fr.Exprs); {
		e := fr.Exprs[i]
		if e.TypeID == 0 {
			i++
			continue
		}

		s, end, has := fr.SubtreeByteRange(i)
		if !has || end <= s || s < exprStart || end > exprEnd {
			i++
			continue
		}

		if end-s > bestLen {
			best = i
			bestLen = end - s
		}

		i = e.SubtreeEnd
	}

	return best, best != sqlir.InvalidNode
}

func resolveFlatPassthroughColumn(flat *sqlir.FlatAST, fr *sqlir.FlatResolved, target flatAliasTarget) (sqlir.ResolvedColumnInfo, bool) {
	if target.roleLabel == "output column" {
		if col, ok := matchFlatStatementOutputColumn(fr, target.selectIdx, target.name); ok {
			return col, true
		}
	}

	if flat != nil && target.selectNode != sqlir.InvalidNode {
		if selS, selE, hasSel := flat.NodeSpan(target.selectNode); hasSel {
			return findFlatScanColInASTSelect(fr, selS, selE, target.selectIdx, target.name)
		}
	}

	return sqlir.ResolvedColumnInfo{}, false
}

func matchFlatStatementOutputColumn(fr *sqlir.FlatResolved, selectIdx int, name string) (sqlir.ResolvedColumnInfo, bool) {
	if selectIdx >= 0 && selectIdx < len(fr.OutputColumns) {
		oc := fr.OutputColumns[selectIdx]
		if strings.EqualFold(oc.Name, name) {
			if col, ok := fr.ColumnByID(oc.ColID); ok {
				return col, true
			}
		}
	}

	for _, oc := range fr.OutputColumns {
		if strings.EqualFold(oc.Name, name) {
			if col, ok := fr.ColumnByID(oc.ColID); ok {
				return col, true
			}
		}
	}

	return sqlir.ResolvedColumnInfo{}, false
}

func findFlatScanColInASTSelect(
	fr *sqlir.FlatResolved,
	selS, selE, selectIdx int,
	name string,
) (sqlir.ResolvedColumnInfo, bool) {
	cols, ok := smallestScanCoveringFlat(fr, selS, selE)
	if !ok {
		return sqlir.ResolvedColumnInfo{}, false
	}

	if selectIdx >= 0 && selectIdx < len(cols) {
		if col, found := fr.ColumnByID(cols[selectIdx]); found {
			return col, true
		}
	}

	return findFlatColumnByNameInSlice(fr, cols, name)
}

func findFlatOutputOrScanColumnByName(fr *sqlir.FlatResolved, name string) (sqlir.ResolvedColumnInfo, bool) {
	if col, ok := matchFlatStatementOutputColumn(fr, -1, name); ok {
		return col, true
	}

	for _, so := range fr.ScanOutputs {
		end := uint64(so.ColStart) + uint64(so.ColLen)
		if end > uint64(len(fr.ScanColIDs)) {
			continue
		}
		if col, found := findFlatColumnByNameInSlice(fr, fr.ScanColIDs[so.ColStart:end], name); found {
			return col, true
		}
	}

	return sqlir.ResolvedColumnInfo{}, false
}

func findFlatColumnByNameInSlice(fr *sqlir.FlatResolved, colIDs []int32, name string) (sqlir.ResolvedColumnInfo, bool) {
	for _, id := range colIDs {
		col, ok := fr.ColumnByID(id)
		if ok && strings.EqualFold(col.Name, name) {
			return col, true
		}
	}

	return sqlir.ResolvedColumnInfo{}, false
}

func renderFlatComputedColHover(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	lineage *flatResolvedLineage,
	name, roleLabel, exprSQL string,
	info *sqlir.ComputedColInfo,
	s, e int,
) *Hover {
	col, ok := fr.ColumnByID(info.ColID)
	if !ok || info.ExprID == sqlir.InvalidNode {
		return nil
	}

	sqlType := fr.TypeName(col.TypeID)

	if info.Kind == sqlir.ComputedColKindExpr {
		if orig, hasOrig := flatExprOrigin(fr, info.ExprID); hasOrig && orig.meta != nil {
			return renderAliasedOriginHover(snap, st, name, roleLabel, orig, s, e)
		}
	}

	deps, effKind := collectFlatComputedDeps(lineage, info)
	badge := formatRoleTag(roleLabel, effKind)

	return makeResultCardHover(snap, st, name, sqlType, badge, exprSQL, deps, s, e)
}

func renderFlatResolvedExprAliasHover(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	lineage *flatResolvedLineage,
	target flatAliasTarget,
	exprSQL string,
	exprID uint32,
) *Hover {
	if orig, ok := flatExprOrigin(fr, exprID); ok && orig.meta != nil {
		return renderAliasedOriginHover(snap, st, target.name, target.roleLabel, orig, target.aliasStart, target.aliasEnd)
	}

	sqlType := fr.TypeName(fr.Exprs[exprID].TypeID)
	deps, effKind := collectFlatExprDeps(lineage, exprID, sqlir.ComputedColKindExpr, sqlir.InvalidNode)
	badge := formatRoleTag(target.roleLabel, effKind)

	return makeResultCardHover(snap, st, target.name, sqlType, badge, exprSQL, deps, target.aliasStart, target.aliasEnd)
}

func renderFlatResolvedColumnAsAlias(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	lineage *flatResolvedLineage,
	name, roleLabel, exprSQL string,
	col sqlir.ResolvedColumnInfo,
	s, e int,
) *Hover {
	if orig, ok := flatColOrigin(fr, col.ColumnID); ok && orig.meta != nil {
		return renderAliasedOriginHover(snap, st, name, roleLabel, orig, s, e)
	}

	if info, ok := lineage.resolveComputed(col.ColumnID); ok {
		return renderFlatComputedColHover(snap, st, fr, lineage, name, roleLabel, exprSQL, info, s, e)
	}

	badge := formatRoleTag(roleLabel, sqlir.ComputedColKindExpr)

	return makeResultCardHover(snap, st, name, fr.TypeName(col.TypeID), badge, exprSQL, nil, s, e)
}

func renderAliasedOriginHover(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	aliasName, roleLabel string,
	orig colOrigin,
	s, e int,
) *Hover {
	var singleBuf [1]string
	pathParts := orig.path
	fullPath := orig.colName
	if len(pathParts) == 0 {
		singleBuf[0] = orig.colName
		pathParts = singleBuf[:]
	} else {
		fullPath = strings.Join(pathParts, ".")
	}

	colMeta, found := orig.meta.FindField(pathParts...)
	if !found {
		if pseudoType := pseudoColumnSQLType(orig.colName); pseudoType != "" {
			colMeta = &catalog.ColumnMeta{Name: orig.colName, Type: pseudoType, Mode: catalog.ModeNullable}
			found = true
		}
	}
	if !found {
		return nil
	}

	var b strings.Builder
	roleSuffix := ""
	if roleLabel != "" {
		if roleLabel == "struct field" {
			roleSuffix = " *(struct field)*"
		} else {
			roleSuffix = fmt.Sprintf(" *(%s · alias)*", roleLabel)
		}
	}

	fmt.Fprintf(&b, "**`%s`** : `%s` (`%s`)%s\n", aliasName, colMeta.SQLType(), colMeta.EffectiveMode(), roleSuffix)

	src := fullPath
	if fullName := orig.meta.Ref.FullName(); fullName != "" {
		src = fullName + "." + fullPath
	}
	fmt.Fprintf(&b, "\nFrom: `%s`\n", src)

	if badges := columnAttributeBadges(orig.meta, fullPath, orig.isPseudo); badges != "" {
		fmt.Fprintf(&b, "\nAttributes: %s\n", badges)
	}

	if colMeta.Description != "" {
		fmt.Fprintf(&b, "\n%s\n", colMeta.Description)
	}

	return makeHoverAtLocalSpan(snap, st, b.String(), s, e)
}

func makeOriginColumnHover(snap *DocumentSnapshot, st *AnalyzedStatement, orig colOrigin, s, e int) *Hover {
	var singleBuf [1]string
	pathParts := orig.path
	fullPath := orig.colName
	if len(pathParts) == 0 {
		singleBuf[0] = orig.colName
		pathParts = singleBuf[:]
	} else {
		fullPath = strings.Join(pathParts, ".")
	}
	if colMeta, found := orig.meta.FindField(pathParts...); found {
		return makeColumnHover(snap, st, colMeta, fullPath, orig.meta, orig.isPseudo, s, e)
	}
	if pseudoType := pseudoColumnSQLType(orig.colName); pseudoType != "" {
		cm := &catalog.ColumnMeta{Name: orig.colName, Type: pseudoType, Mode: catalog.ModeNullable}
		return makeColumnHover(snap, st, cm, orig.colName, orig.meta, true, s, e)
	}

	return nil
}

func formatRoleTag(roleLabel string, kind sqlir.ComputedColKind) string {
	kindLabel := ""
	switch kind {
	case sqlir.ComputedColKindAggregate:
		kindLabel = "aggregate"
	case sqlir.ComputedColKindWindow:
		kindLabel = "window"
	case sqlir.ComputedColKindExpr:
	}

	switch {
	case roleLabel != "" && kindLabel != "":
		return roleLabel + " · " + kindLabel
	case roleLabel != "":
		return roleLabel
	default:
		return kindLabel
	}
}

func makeResultCardHover(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	name, sqlType, roleTag, exprSQL string,
	deps []exprDependency,
	s, e int,
) *Hover {
	var b strings.Builder

	fmt.Fprintf(&b, "**`%s`**", name)
	if sqlType != "" {
		fmt.Fprintf(&b, " : `%s`", sqlType)
	}
	if roleTag != "" {
		fmt.Fprintf(&b, " *(%s)*", roleTag)
	}
	b.WriteByte('\n')

	if exprSQL != "" {
		fmt.Fprintf(&b, "\n```sql\n%s\n```\n", exprSQL)
	}

	if len(deps) > 0 {
		b.WriteString("\n**Depends on:**\n")
		limit := min(len(deps), maxDisplayedDeps)
		for _, dep := range deps[:limit] {
			writeDependencyLine(&b, dep)
		}
		if len(deps) > maxDisplayedDeps {
			fmt.Fprintf(&b, "- *… and %d more*\n", len(deps)-maxDisplayedDeps)
		}
	}

	return makeHoverAtLocalSpan(snap, st, b.String(), s, e)
}

func writeDependencyLine(b *strings.Builder, dep exprDependency) {
	fmt.Fprintf(b, "- `%s`", dep.label)
	if dep.sqlType != "" {
		fmt.Fprintf(b, " : `%s`", dep.sqlType)
	}
	if dep.badges != "" {
		fmt.Fprintf(b, " %s", dep.badges)
	}
	switch dep.kind {
	case depWindowColumn:
		b.WriteString(" *(window)*")
	case depParam:
		b.WriteString(" *(parameter)*")
	case depVariable:
		b.WriteString(" *(variable)*")
	case depSysVar:
		b.WriteString(" *(system variable)*")
	case depTable:
		b.WriteString(" *(table)*")
	case depDerived:
		if len(dep.viaSources) > 0 {
			sources := dep.viaSources
			extra := 0
			if len(sources) > maxTransitiveSources {
				extra = len(sources) - maxTransitiveSources
				sources = sources[:maxTransitiveSources]
			}
			b.WriteString(" ← ")
			for i, src := range sources {
				if i > 0 {
					b.WriteString(", ")
				}
				fmt.Fprintf(b, "`%s`", src)
			}
			if extra > 0 {
				fmt.Fprintf(b, " *(+%d)*", extra)
			}
		}
	case depColumn:
	}
	b.WriteByte('\n')
}

type flatDepCollector struct {
	lineage  *flatResolvedLineage
	deps     []exprDependency
	seenIdx  map[string]int
	seenCols map[int32]bool
	effKind  sqlir.ComputedColKind
}

func collectFlatComputedDeps(
	lineage *flatResolvedLineage,
	info *sqlir.ComputedColInfo,
) ([]exprDependency, sqlir.ComputedColKind) {
	return collectFlatExprDeps(lineage, info.ExprID, info.Kind, info.OwnerNodeIdx)
}

func collectFlatExprDeps(
	lineage *flatResolvedLineage,
	exprID uint32,
	baseKind sqlir.ComputedColKind,
	ownerNodeIdx uint32,
) ([]exprDependency, sqlir.ComputedColKind) {
	dc := &flatDepCollector{
		lineage:  lineage,
		seenIdx:  make(map[string]int),
		seenCols: make(map[int32]bool),
		effKind:  baseKind,
	}

	dc.walkExpr(exprID, false)
	if baseKind == sqlir.ComputedColKindWindow {
		dc.walkWindowGroup(ownerNodeIdx)
	}

	if len(dc.deps) == 0 && dc.effKind == sqlir.ComputedColKindAggregate && ownerNodeIdx != sqlir.InvalidNode {
		dc.collectAggregateInputTables(ownerNodeIdx)
	}

	return dc.deps, dc.effKind
}

func (dc *flatDepCollector) addDep(dep exprDependency) {
	key := strings.ToLower(dep.label)
	if key == "" {
		return
	}

	if idx, exists := dc.seenIdx[key]; exists {
		if dc.deps[idx].kind == depWindowColumn && dep.kind != depWindowColumn {
			dc.deps[idx] = dep
		}
		return
	}

	dc.seenIdx[key] = len(dc.deps)
	dc.deps = append(dc.deps, dep)
}

func (dc *flatDepCollector) promoteKind(k sqlir.ComputedColKind) {
	if k == sqlir.ComputedColKindWindow {
		dc.effKind = sqlir.ComputedColKindWindow
	} else if k == sqlir.ComputedColKindAggregate && dc.effKind == sqlir.ComputedColKindExpr {
		dc.effKind = sqlir.ComputedColKindAggregate
	}
}

func subtreeEndBound(fr *sqlir.FlatResolved, id uint32) uint32 {
	end := fr.Exprs[id].SubtreeEnd
	if int(end) > len(fr.Exprs) {
		return uint32(len(fr.Exprs)) //nolint:gosec // bounded by len(fr.Exprs)
	}

	return end
}

func (dc *flatDepCollector) walkExpr(exprID uint32, isWindow bool) {
	fr := dc.lineage.fr
	if exprID == sqlir.InvalidNode || int(exprID) >= len(fr.Exprs) {
		return
	}

	end := subtreeEndBound(fr, exprID)
	for i := exprID; i < end; {
		e := fr.Exprs[i]
		skip := false
		switch googlesql.ResolvedNodeKind(e.Kind) {
		case googlesql.ResolvedNodeKindResolvedGetStructField:
			if dc.tryAddStructFieldDep(i, isWindow) {
				skip = true
			}
		case googlesql.ResolvedNodeKindResolvedColumnRef:
			dc.handleColID(e.ColID, isWindow)
			skip = true
		case googlesql.ResolvedNodeKindResolvedParameter:
			dc.handleParam(i)
			skip = true
		case googlesql.ResolvedNodeKindResolvedConstant:
			dc.handleConstant(i)
			skip = true
		case googlesql.ResolvedNodeKindResolvedSystemVariable:
			dc.handleSysVar(i)
			skip = true
		case googlesql.ResolvedNodeKindResolvedAggregateFunctionCall:
			dc.promoteKind(sqlir.ComputedColKindAggregate)
		case googlesql.ResolvedNodeKindResolvedAnalyticFunctionCall:
			dc.promoteKind(sqlir.ComputedColKindWindow)
		default:
		}

		if skip {
			i = e.SubtreeEnd
		} else {
			i++
		}
	}
}

func (dc *flatDepCollector) tryAddStructFieldDep(exprID uint32, isWindow bool) bool {
	fr := dc.lineage.fr
	e := fr.Exprs[exprID]
	if int(e.AuxIdx) >= len(fr.StructFields) {
		return false
	}

	orig, ok := flatStructFieldOrigin(fr, &fr.StructFields[e.AuxIdx])
	if !ok || orig.meta == nil {
		return false
	}

	fullPath := strings.Join(orig.path, ".")
	if fullPath == "" {
		return false
	}

	label := fullPath
	if orig.meta.Ref.FullName() != "" {
		label = orig.meta.Ref.FullName() + "." + fullPath
	}

	kind := depColumn
	if isWindow {
		kind = depWindowColumn
	}

	dc.addDep(exprDependency{
		kind:    kind,
		label:   label,
		sqlType: fr.TypeName(e.TypeID),
		badges:  columnAttributeBadges(orig.meta, fullPath, orig.isPseudo),
	})

	return true
}

func (dc *flatDepCollector) handleColID(colID int32, isWindow bool) {
	fr := dc.lineage.fr
	col, ok := fr.ColumnByID(colID)
	if !ok {
		return
	}

	sqlType := fr.TypeName(col.TypeID)

	if strings.HasPrefix(col.Name, "$") {
		if ccInfo, hasCC := dc.lineage.computed[colID]; hasCC && !dc.seenCols[colID] {
			dc.seenCols[colID] = true
			dc.promoteKind(ccInfo.Kind)
			dc.walkExpr(ccInfo.ExprID, isWindow)
			if ccInfo.Kind == sqlir.ComputedColKindWindow {
				dc.walkWindowGroup(ccInfo.OwnerNodeIdx)
			}

			return
		}
	}

	if orig, hasOrig := flatColOrigin(fr, colID); hasOrig && orig.meta != nil {
		pathParts := orig.path
		if len(pathParts) == 0 {
			pathParts = []string{orig.colName}
		}
		fullPath := strings.Join(pathParts, ".")
		label := fullPath
		if orig.meta.Ref.FullName() != "" {
			label = orig.meta.Ref.FullName() + "." + fullPath
		}
		kind := depColumn
		if isWindow {
			kind = depWindowColumn
		}

		dc.addDep(exprDependency{
			kind:    kind,
			label:   label,
			sqlType: sqlType,
			badges:  columnAttributeBadges(orig.meta, fullPath, orig.isPseudo),
		})

		return
	}

	label := col.Name
	if cteName := dc.lineage.cteOwner[colID]; cteName != "" {
		label = cteName + "." + col.Name
	}

	via := dc.lineage.tracePhysicalSources(colID)
	kind := depDerived
	if isWindow {
		kind = depWindowColumn
	}

	dc.addDep(exprDependency{
		kind:       kind,
		label:      label,
		sqlType:    sqlType,
		viaSources: via,
	})
}

func (dc *flatDepCollector) handleParam(exprID uint32) {
	fr := dc.lineage.fr
	name := fr.ExprFunc(exprID)
	if name == "" {
		return
	}

	dc.addDep(exprDependency{
		kind:    depParam,
		label:   "@" + name,
		sqlType: fr.TypeName(fr.Exprs[exprID].TypeID),
	})
}

func (dc *flatDepCollector) handleConstant(exprID uint32) {
	fr := dc.lineage.fr
	name := fr.ExprFunc(exprID)
	if name == "" {
		return
	}

	dc.addDep(exprDependency{
		kind:    depVariable,
		label:   name,
		sqlType: fr.TypeName(fr.Exprs[exprID].TypeID),
	})
}

func (dc *flatDepCollector) handleSysVar(exprID uint32) {
	fr := dc.lineage.fr
	name := fr.ExprFunc(exprID)
	if name == "" {
		return
	}

	dc.addDep(exprDependency{
		kind:    depSysVar,
		label:   name,
		sqlType: fr.TypeName(fr.Exprs[exprID].TypeID),
	})
}

func (dc *flatDepCollector) walkWindowGroup(groupIdx uint32) {
	fr := dc.lineage.fr
	if groupIdx == sqlir.InvalidNode || int(groupIdx) >= len(fr.Exprs) {
		return
	}

	for c := fr.Exprs[groupIdx].FirstChild; c != sqlir.InvalidNode; c = fr.Exprs[c].NextSibling {
		role := sqlir.FlatResolvedNodeRole(fr.Exprs[c].Role)
		if role == sqlir.ResolvedRoleWindowPartition || role == sqlir.ResolvedRoleWindowOrder {
			dc.walkExpr(c, true)
		}
	}
}

func (dc *flatDepCollector) collectAggregateInputTables(aggScanIdx uint32) {
	fr := dc.lineage.fr
	if aggScanIdx == sqlir.InvalidNode || int(aggScanIdx) >= len(fr.Exprs) {
		return
	}

	inScan := findChildByResolvedRole(fr, aggScanIdx, sqlir.ResolvedRoleInputScan)
	if inScan == sqlir.InvalidNode {
		return
	}

	end := subtreeEndBound(fr, inScan)
	for i := inScan; i < end; {
		e := fr.Exprs[i]
		if dc.tryAddScanTableDep(e) {
			i = e.SubtreeEnd
			continue
		}
		i++
	}
}

func findChildByResolvedRole(fr *sqlir.FlatResolved, parentIdx uint32, role sqlir.FlatResolvedNodeRole) uint32 {
	for c := fr.Exprs[parentIdx].FirstChild; c != sqlir.InvalidNode; c = fr.Exprs[c].NextSibling {
		if sqlir.FlatResolvedNodeRole(fr.Exprs[c].Role) == role {
			return c
		}
	}

	return sqlir.InvalidNode
}

func (dc *flatDepCollector) tryAddScanTableDep(e sqlir.FlatResolvedExpr) bool {
	fr := dc.lineage.fr
	switch googlesql.ResolvedNodeKind(e.Kind) {
	case googlesql.ResolvedNodeKindResolvedTableScan:
		if int(e.AuxIdx) < len(fr.TableScans) {
			ts := &fr.TableScans[e.AuxIdx]
			name := ts.FullName
			if ts.Meta != nil && ts.Meta.Ref.FullName() != "" {
				name = ts.Meta.Ref.FullName()
			}
			if name != "" {
				dc.addDep(exprDependency{kind: depTable, label: name})
			}
		}
		return true
	case googlesql.ResolvedNodeKindResolvedWithRefScan:
		if int(e.AuxIdx) < len(fr.WithRefs) && fr.WithRefs[e.AuxIdx].Name != "" {
			dc.addDep(exprDependency{kind: depTable, label: fr.WithRefs[e.AuxIdx].Name})
		}
		return true
	default:
		return false
	}
}

func (lin *flatResolvedLineage) tracePhysicalSources(colID int32) []string {
	t := &flatPhysicalSourceTracer{
		lin:       lin,
		seenLabel: make(map[string]bool),
		seenCol:   make(map[int32]bool),
	}
	t.trace(colID, 0)

	return t.out
}

type flatPhysicalSourceTracer struct {
	lin       *flatResolvedLineage
	out       []string
	seenLabel map[string]bool
	seenCol   map[int32]bool
}

func (t *flatPhysicalSourceTracer) addOrigin(orig colOrigin) {
	pathParts := orig.path
	if len(pathParts) == 0 {
		pathParts = []string{orig.colName}
	}
	label := strings.Join(pathParts, ".")
	if orig.meta.Ref.FullName() != "" {
		label = orig.meta.Ref.FullName() + "." + label
	}
	low := strings.ToLower(label)
	if !t.seenLabel[low] {
		t.seenLabel[low] = true
		t.out = append(t.out, label)
	}
}

func (t *flatPhysicalSourceTracer) trace(id int32, depth int) {
	if depth > maxLineageDepth || t.seenCol[id] {
		return
	}
	t.seenCol[id] = true

	if orig, ok := flatColOrigin(t.lin.fr, id); ok && orig.meta != nil {
		t.addOrigin(orig)
		return
	}

	if info, ok := t.lin.computed[id]; ok && info != nil && info.ExprID != sqlir.InvalidNode {
		t.traceComputedExpr(info.ExprID, depth)
		return
	}

	for _, nextID := range t.lin.colLinks[id] {
		t.trace(nextID, depth+1)
	}
}

func (t *flatPhysicalSourceTracer) traceComputedExpr(exprID uint32, depth int) {
	fr := t.lin.fr
	if exprID == sqlir.InvalidNode || int(exprID) >= len(fr.Exprs) {
		return
	}

	end := subtreeEndBound(fr, exprID)
	for i := exprID; i < end; {
		e := fr.Exprs[i]
		switch googlesql.ResolvedNodeKind(e.Kind) {
		case googlesql.ResolvedNodeKindResolvedGetStructField:
			if orig, ok := flatExprOrigin(fr, i); ok && orig.meta != nil {
				t.addOrigin(orig)
				i = e.SubtreeEnd
				continue
			}
		case googlesql.ResolvedNodeKindResolvedColumnRef:
			t.trace(e.ColID, depth+1)
			i = e.SubtreeEnd
			continue
		default:
		}
		i++
	}
}

func hoverFlatComputedColumnRef(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	lineage *flatResolvedLineage,
	col sqlir.ResolvedColumnInfo,
	s, e int,
) *Hover {
	if setOp, ok := lineage.resolveSetOp(col.ColumnID); ok {
		return renderFlatSetOpColumnHover(snap, st, fr, lineage, col, setOp, s, e)
	}

	info, ok := lineage.resolveComputed(col.ColumnID)
	if !ok {
		return nil
	}

	roleLabel := "computed column"
	if cteName := lineage.cteOwner[col.ColumnID]; cteName != "" {
		roleLabel = fmt.Sprintf("from CTE `%s`", cteName)
	}

	exprSQL := exprSQLForFlatComputedCol(st, fr, info)

	return renderFlatComputedColHover(snap, st, fr, lineage, col.Name, roleLabel, exprSQL, info, s, e)
}

func renderFlatSetOpColumnHover(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	lineage *flatResolvedLineage,
	col sqlir.ResolvedColumnInfo,
	setOp *setOpColInfo,
	s, e int,
) *Hover {
	roleTag := setOp.opLabel
	if cteName := lineage.cteOwner[col.ColumnID]; cteName != "" {
		roleTag = fmt.Sprintf("from CTE `%s` · %s", cteName, setOp.opLabel)
	}

	dc := &flatDepCollector{
		lineage:  lineage,
		seenIdx:  make(map[string]int),
		seenCols: make(map[int32]bool),
	}

	for _, branchID := range setOp.branchIDs {
		dc.collectBranchDep(branchID)
	}

	return makeResultCardHover(snap, st, col.Name, fr.TypeName(col.TypeID), roleTag, "", dc.deps, s, e)
}

func (dc *flatDepCollector) collectBranchDep(branchID int32) {
	if dc.seenCols[branchID] {
		return
	}
	dc.seenCols[branchID] = true

	if info, ok := dc.lineage.computed[branchID]; ok && info != nil && info.ExprID != sqlir.InvalidNode {
		dc.walkExpr(info.ExprID, false)
		if info.Kind == sqlir.ComputedColKindWindow {
			dc.walkWindowGroup(info.OwnerNodeIdx)
		}
		return
	}

	if orig, ok := flatColOrigin(dc.lineage.fr, branchID); ok && orig.meta != nil {
		pathParts := orig.path
		if len(pathParts) == 0 {
			pathParts = []string{orig.colName}
		}
		fullPath := strings.Join(pathParts, ".")
		label := fullPath
		if orig.meta.Ref.FullName() != "" {
			label = orig.meta.Ref.FullName() + "." + fullPath
		}
		dc.addDep(exprDependency{
			kind:   depColumn,
			label:  label,
			badges: columnAttributeBadges(orig.meta, fullPath, orig.isPseudo),
		})
		return
	}

	for _, nextID := range dc.lineage.colLinks[branchID] {
		dc.collectBranchDep(nextID)
	}
}

func exprSQLForFlatComputedCol(st *AnalyzedStatement, fr *sqlir.FlatResolved, info *sqlir.ComputedColInfo) string {
	if info == nil || info.ExprID == sqlir.InvalidNode {
		return ""
	}

	cs, ce, ok := fr.SubtreeByteRange(info.ExprID)
	if !ok {
		return ""
	}

	if st.FlatAST != nil {
		if es, ee, found := findFlatASTExprCoveringSpan(st.FlatAST, cs, ce); found {
			return formatExprSnippet(st.SQL, es, ee)
		}
	}

	return formatExprSnippet(st.SQL, cs, ce)
}

func findFlatASTExprCoveringSpan(flat *sqlir.FlatAST, cs, ce int) (start, end int, ok bool) {
	bestLen := int(^uint(0) >> 1)
	found := false

	for i := uint32(0); int(i) < len(flat.Nodes); i++ {
		var ex uint32
		switch flat.Kind(i) {
		case googlesql.ASTNodeKindAstSelectColumn, googlesql.ASTNodeKindAstGroupingItem:
			ex = flat.Nodes[i].FirstChild
		case googlesql.ASTNodeKindAstPipeSetItem:
			first := flat.Nodes[i].FirstChild
			if first != sqlir.InvalidNode {
				ex = flat.Nodes[first].NextSibling
			} else {
				ex = sqlir.InvalidNode
			}
		default:
			continue
		}

		es, ee, has := flat.NodeSpan(ex)
		if has && es <= cs && ce <= ee && ee-es < bestLen {
			start, end = es, ee
			bestLen = ee - es
			found = true
		}
	}

	return start, end, found
}

func hoverFlatOrderByItem(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	exprID uint32,
	lineage *lazyFlatLineage,
	localOff int,
) *Hover {
	e := fr.Exprs[exprID]
	if e.ColID == 0 || e.Start >= e.End || int(e.End) > len(st.SQL) {
		return nil
	}

	s, end := int(e.Start), int(e.End)
	identEnd := leadingPathEnd(st.SQL, s, end)
	if localOff < s || localOff >= identEnd {
		return nil
	}

	return hoverFlatColumnRefByID(snap, st, fr, e.ColID, lineage, s, identEnd)
}

func leadingPathEnd(sql string, s, e int) int {
	name, ns, ne := dottedNameAroundOffset(sql, s)
	if name != "" && ns >= s && ne <= e {
		return ne
	}

	return e
}

func hoverResultAliasFromFlatParserAST(snap *DocumentSnapshot, st *AnalyzedStatement, localOff int) *Hover {
	flat := st.FlatAST
	target, ok := findFlatAliasTargetAtOffset(flat, localOff)
	if !ok {
		return nil
	}

	if target.kind == aliasTargetCTE {
		var cols []string
		if target.exprNode != sqlir.InvalidNode && flat.Kind(target.exprNode) == googlesql.ASTNodeKindAstAliasedQuery {
			if q := flat.ChildByKind(target.exprNode, googlesql.ASTNodeKindAstQuery); q != sqlir.InvalidNode {
				cols = extractSelectAliasesFromFlatQuery(flat, q)
			}
		}
		if len(cols) == 0 {
			cols = findCTEColumnsInFlatAST(flat, target.name)
		}
		if len(cols) > 0 {
			return makeHoverAtLocalSpan(
				snap, st,
				fmt.Sprintf("### CTE `%s`\n\nColumns: %s", target.name, strings.Join(cols, ", ")),
				target.aliasStart, target.aliasEnd,
			)
		}

		return nil
	}

	if target.kind == aliasTargetPipeRenameNew || target.kind == aliasTargetPipeRenameOld {
		return nil
	}

	exprSQL := formatExprSnippet(st.SQL, target.exprStart, target.exprEnd)
	aliasMap := buildFlatASTTableAliasMap(snap, flat, target.selectNode)

	if target.exprNode != sqlir.InvalidNode && flat.Kind(target.exprNode) == googlesql.ASTNodeKindAstPathExpression {
		if h := hoverFlatParserDirectColumnAlias(snap, st, flat, target, target.exprNode, aliasMap); h != nil {
			return h
		}
	}

	sqlType, kind := inferFlatParserExprTypeAndKind(flat, st.SQL, target.exprNode)
	deps := collectFlatParserExprDeps(flat, target.exprNode, aliasMap)
	badge := formatRoleTag(target.roleLabel, kind)

	return makeResultCardHover(snap, st, target.name, sqlType, badge, exprSQL, deps, target.aliasStart, target.aliasEnd)
}

type astTableBinding struct {
	fullName string
	meta     *catalog.TableMeta
}

func buildFlatASTTableAliasMap(snap *DocumentSnapshot, flat *sqlir.FlatAST, sel uint32) map[string]astTableBinding {
	out := make(map[string]astTableBinding)
	if flat == nil || sel == sqlir.InvalidNode {
		return out
	}

	fc := flat.ChildByKind(sel, googlesql.ASTNodeKindAstFromClause)
	if fc == sqlir.InvalidNode {
		return out
	}

	defProj, defDS := storeDefaultProjectDataset(snap)
	end := flat.Nodes[fc].SubtreeEnd
	for i := fc; i < end; i++ {
		if flat.Kind(i) == googlesql.ASTNodeKindAstTablePathExpression {
			bindFlatASTTablePath(snap, flat, i, defProj, defDS, out)
		}
	}

	return out
}

func bindFlatASTTablePath(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	tp uint32,
	defProj, defDS string,
	out map[string]astTableBinding,
) {
	pe := flat.ChildByKind(tp, googlesql.ASTNodeKindAstPathExpression)
	if pe == sqlir.InvalidNode {
		return
	}

	parts := flat.PathParts(pe)
	if len(parts) == 0 {
		return
	}

	ref := tableRefFromPath(parts, defProj, defDS)
	fullName := ref.FullName()
	if fullName == "" {
		fullName = strings.Join(parts, ".")
	}

	var meta *catalog.TableMeta
	if snap.Store != nil {
		if m, found := snap.Store.BorrowTableFolded(ref); found {
			meta = m
			if m.Ref.FullName() != "" {
				fullName = m.Ref.FullName()
			}
		}
	}

	binding := astTableBinding{fullName: fullName, meta: meta}
	if al := flat.ChildByKind(tp, googlesql.ASTNodeKindAstAlias); al != sqlir.InvalidNode {
		if ident := flat.ChildByKind(al, googlesql.ASTNodeKindAstIdentifier); ident != sqlir.InvalidNode {
			if alName := flat.IdentName(ident); alName != "" {
				out[strings.ToLower(alName)] = binding
			}
		}
	}

	out[strings.ToLower(parts[len(parts)-1])] = binding
}

func hoverFlatParserDirectColumnAlias(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	flat *sqlir.FlatAST,
	target flatAliasTarget,
	pe uint32,
	aliasMap map[string]astTableBinding,
) *Hover {
	parts := flat.PathParts(pe)
	if len(parts) == 0 {
		return nil
	}

	var binding astTableBinding
	var fieldParts []string

	if len(parts) >= 2 {
		if b, ok := aliasMap[strings.ToLower(parts[0])]; ok {
			binding = b
			fieldParts = parts[1:]
		}
	} else if len(aliasMap) == 1 {
		for _, b := range aliasMap {
			binding = b
		}
		fieldParts = parts
	}

	if binding.meta == nil || len(fieldParts) == 0 {
		return nil
	}

	orig := colOrigin{
		meta:    binding.meta,
		colName: fieldParts[len(fieldParts)-1],
		path:    fieldParts,
	}

	return renderAliasedOriginHover(snap, st, target.name, target.roleLabel, orig, target.aliasStart, target.aliasEnd)
}

func inferFlatParserExprTypeAndKind(flat *sqlir.FlatAST, stmtSQL string, expr uint32) (string, sqlir.ComputedColKind) {
	if flat == nil || expr == sqlir.InvalidNode {
		return "", sqlir.ComputedColKindExpr
	}

	switch flat.Kind(expr) {
	case googlesql.ASTNodeKindAstIntLiteral:
		return "INT64", sqlir.ComputedColKindExpr
	case googlesql.ASTNodeKindAstFloatLiteral:
		return "FLOAT64", sqlir.ComputedColKindExpr
	case googlesql.ASTNodeKindAstStringLiteral:
		return "STRING", sqlir.ComputedColKindExpr
	case googlesql.ASTNodeKindAstBooleanLiteral:
		return "BOOL", sqlir.ComputedColKindExpr
	case googlesql.ASTNodeKindAstBytesLiteral:
		return "BYTES", sqlir.ComputedColKindExpr
	case googlesql.ASTNodeKindAstCastExpression:
		first := flat.Nodes[expr].FirstChild
		if first != sqlir.InvalidNode {
			if typNode := flat.Nodes[first].NextSibling; typNode != sqlir.InvalidNode {
				if s, e, ok := flat.NodeSpan(typNode); ok && e <= len(stmtSQL) && e > s {
					return strings.TrimSpace(stmtSQL[s:e]), sqlir.ComputedColKindExpr
				}
			}
		}
		return "", sqlir.ComputedColKindExpr
	case googlesql.ASTNodeKindAstAnalyticFunctionCall:
		fn := flat.ChildByKind(expr, googlesql.ASTNodeKindAstFunctionCall)
		typ, _ := inferFlatParserFuncCallTypeAndKind(flat, fn)
		return typ, sqlir.ComputedColKindWindow
	case googlesql.ASTNodeKindAstFunctionCall:
		return inferFlatParserFuncCallTypeAndKind(flat, expr)
	default:
		return "", sqlir.ComputedColKindExpr
	}
}

func inferFlatParserFuncCallTypeAndKind(flat *sqlir.FlatAST, fc uint32) (string, sqlir.ComputedColKind) {
	if flat == nil || fc == sqlir.InvalidNode {
		return "", sqlir.ComputedColKindExpr
	}

	pe := flat.Nodes[fc].FirstChild
	if pe == sqlir.InvalidNode || flat.Kind(pe) != googlesql.ASTNodeKindAstPathExpression {
		return "", sqlir.ComputedColKindExpr
	}

	full := strings.ToUpper(strings.Join(flat.PathParts(pe), "."))
	doc, _, found := funcdocs.LookupWithSafe(full)
	if !found || doc == nil {
		return "", sqlir.ComputedColKindExpr
	}

	kind := sqlir.ComputedColKindExpr
	if strings.Contains(strings.ToLower(doc.Category), "aggregate") {
		kind = sqlir.ComputedColKindAggregate
	}

	typ := ""
	if m := simpleBacktickTypeRe.FindStringSubmatch(strings.TrimSpace(doc.ReturnType)); len(m) == 2 {
		typ = m[1]
	}

	return typ, kind
}

func collectFlatParserExprDeps(flat *sqlir.FlatAST, expr uint32, aliasMap map[string]astTableBinding) []exprDependency {
	if flat == nil || expr == sqlir.InvalidNode {
		return nil
	}

	var deps []exprDependency
	seen := make(map[string]bool)

	end := flat.Nodes[expr].SubtreeEnd
	for i := expr; i < end; {
		if flat.Kind(i) != googlesql.ASTNodeKindAstPathExpression {
			i++
			continue
		}

		if !isFlatFuncCallNamePath(flat, i) {
			if dep, okDep := flatParserExprDepFromPath(flat, i, aliasMap); okDep {
				low := strings.ToLower(dep.label)
				if !seen[low] {
					seen[low] = true
					deps = append(deps, dep)
				}
			}
		}

		i = flat.Nodes[i].SubtreeEnd
	}

	return deps
}

func isFlatFuncCallNamePath(flat *sqlir.FlatAST, pe uint32) bool {
	parent := flat.Nodes[pe].Parent

	return parent != sqlir.InvalidNode &&
		flat.Kind(parent) == googlesql.ASTNodeKindAstFunctionCall &&
		flat.Nodes[parent].FirstChild == pe
}

func flatParserExprDepFromPath(flat *sqlir.FlatAST, pe uint32, aliasMap map[string]astTableBinding) (exprDependency, bool) {
	parts := flat.PathParts(pe)
	if len(parts) == 0 {
		return exprDependency{}, false
	}

	label := strings.Join(parts, ".")
	sqlType := ""
	if len(parts) >= 2 {
		if b, found := aliasMap[strings.ToLower(parts[0])]; found {
			label = b.fullName + "." + strings.Join(parts[1:], ".")
			if b.meta != nil {
				if cm, hasField := b.meta.FindField(parts[1:]...); hasField {
					sqlType = cm.SQLType()
				}
			}
		}
	}

	return exprDependency{
		kind:    depColumn,
		label:   label,
		sqlType: sqlType,
	}, true
}

func formatExprSnippet(stmtSQL string, start, end int) string {
	if start < 0 || end <= start || end > len(stmtSQL) {
		return ""
	}

	raw := strings.TrimSpace(stmtSQL[start:end])
	if raw == "" {
		return ""
	}

	lines := strings.Split(raw, "\n")
	lines = dedentContinuationLines(lines)

	truncated := false
	if len(lines) > maxExprSnippetLines {
		lines = lines[:maxExprSnippetLines]
		truncated = true
	}

	out := strings.Join(lines, "\n")
	if len(out) > maxExprSnippetChars {
		cut := maxExprSnippetChars
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out = strings.TrimRight(out[:cut], " \t\n")
		truncated = true
	}

	if truncated {
		out += " ..."
	}

	return out
}

func dedentContinuationLines(lines []string) []string {
	if len(lines) <= 1 {
		return lines
	}

	minIndent := -1
	for _, line := range lines[1:] {
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed == "" {
			continue
		}
		indent := len(line) - len(trimmed)
		if minIndent < 0 || indent < minIndent {
			minIndent = indent
		}
	}

	if minIndent <= 0 {
		return lines
	}

	out := slices.Clone(lines)
	for i := 1; i < len(out); i++ {
		if len(out[i]) >= minIndent {
			out[i] = out[i][minIndent:]
		} else {
			out[i] = strings.TrimLeft(out[i], " \t")
		}
	}

	return out
}

type parserResolvedCol struct {
	sqlType    string
	kind       sqlir.ComputedColKind
	exprSQL    string
	roleTag    string
	deps       []exprDependency
	directOrig *colOrigin
}

func hoverColumnRefFromFlatParserAST(snap *DocumentSnapshot, st *AnalyzedStatement, localOff int) *Hover {
	flat := st.FlatAST
	pe := findFlatPathExprAtOffset(flat, localOff)
	if pe == sqlir.InvalidNode || isFlatFuncCallNamePath(flat, pe) || isFlatTablePathExpr(flat, pe) {
		return nil
	}

	parts := flat.PathParts(pe)
	if len(parts) == 0 {
		return nil
	}

	s, e, ok := flat.NodeSpan(pe)
	if !ok || localOff < s || localOff >= e {
		return nil
	}

	if len(parts) == 1 {
		if h := hoverWithExprVarFlat(snap, st, flat, pe, parts[0], s, e); h != nil {
			return h
		}
	}

	ctes := collectFlatASTCTEs(flat)
	fromItems := collectFlatEnclosingFromItems(snap, flat, pe)
	if len(fromItems) == 0 {
		return nil
	}

	// If cursor is on the qualifier prefix (e.g. `j` in `j.word_qty`), hover the CTE or table.
	if len(parts) >= 2 {
		if h, handled := hoverFlatParserQualifierAt(snap, st, flat, fromItems, ctes, pe, parts[0], localOff); handled {
			return h
		}
	}

	qual := ""
	fieldParts := parts
	if len(parts) >= 2 {
		qual = parts[0]
		fieldParts = parts[1:]
	}

	colName := fieldParts[len(fieldParts)-1]
	matched := resolveFlatParserColFromItems(snap, flat, st.SQL, fromItems, ctes, qual, fieldParts, nil)
	if matched == nil {
		return nil
	}

	if matched.directOrig != nil && matched.directOrig.meta != nil {
		if h := makeOriginColumnHover(snap, st, *matched.directOrig, s, e); h != nil {
			return h
		}
	}

	return makeResultCardHover(snap, st, colName, matched.sqlType, matched.roleTag, matched.exprSQL, matched.deps, s, e)
}

func hoverFlatParserQualifierAt(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	flat *sqlir.FlatAST,
	fromItems []parserFromItem,
	ctes map[string]sqlir.CTEEntry,
	pe uint32,
	qual string,
	localOff int,
) (*Hover, bool) {
	firstID := flat.ChildByKind(pe, googlesql.ASTNodeKindAstIdentifier)
	if firstID == sqlir.InvalidNode {
		return nil, false
	}

	fs, fe, hasF := flat.NodeSpan(firstID)
	if !hasF || localOff < fs || localOff >= fe {
		return nil, false
	}

	return hoverFlatParserQualifier(snap, st, flat, fromItems, ctes, qual, fs, fe), true
}

func isFlatTablePathExpr(flat *sqlir.FlatAST, pe uint32) bool {
	parent := flat.Nodes[pe].Parent

	return parent != sqlir.InvalidNode &&
		flat.Kind(parent) == googlesql.ASTNodeKindAstTablePathExpression &&
		flat.ChildByKind(parent, googlesql.ASTNodeKindAstPathExpression) == pe
}

type parserFromItem struct {
	alias     string
	tableName string
	fullName  string
	meta      *catalog.TableMeta
}

func collectFlatASTCTEs(flat *sqlir.FlatAST) map[string]sqlir.CTEEntry {
	if !flat.HasKind(googlesql.ASTNodeKindAstWithClause) {
		return nil
	}
	list := flat.Scope().CTEs()
	if len(list) == 0 {
		return nil
	}

	ctes := make(map[string]sqlir.CTEEntry, len(list))
	for _, cte := range list {
		if cte.LowerName != "" {
			ctes[cte.LowerName] = cte
		}
	}

	return ctes
}

func collectFlatEnclosingFromItems(snap *DocumentSnapshot, flat *sqlir.FlatAST, id uint32) []parserFromItem {
	for cur := flat.Nodes[id].Parent; cur != sqlir.InvalidNode; cur = flat.Nodes[cur].Parent {
		fc := flatFromClauseForAncestor(flat, cur)
		if fc == sqlir.InvalidNode {
			continue
		}
		if items := extractFlatFromClauseItems(snap, flat, fc); len(items) > 0 {
			return items
		}
	}

	return nil
}

func flatFromClauseForAncestor(flat *sqlir.FlatAST, cur uint32) uint32 {
	switch flat.Kind(cur) {
	case googlesql.ASTNodeKindAstSelect:
		return flat.ChildByKind(cur, googlesql.ASTNodeKindAstFromClause)
	case googlesql.ASTNodeKindAstQuery:
		if fq := flat.ChildByKind(cur, googlesql.ASTNodeKindAstFromQuery); fq != sqlir.InvalidNode {
			return flat.ChildByKind(fq, googlesql.ASTNodeKindAstFromClause)
		}
	default:
	}

	return sqlir.InvalidNode
}

func extractFlatFromClauseItems(snap *DocumentSnapshot, flat *sqlir.FlatAST, fc uint32) []parserFromItem {
	var items []parserFromItem
	defProj, defDS := storeDefaultProjectDataset(snap)

	end := flat.Nodes[fc].SubtreeEnd
	for i := fc; i < end; {
		if flat.Kind(i) == googlesql.ASTNodeKindAstTablePathExpression {
			if item, valid := parserFromItemFromFlatTablePath(snap, flat, i, defProj, defDS); valid {
				items = append(items, item)
			}
			i = flat.Nodes[i].SubtreeEnd
			continue
		}
		i++
	}

	return items
}

func parserFromItemFromFlatTablePath(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	tp uint32,
	defProj, defDS string,
) (parserFromItem, bool) {
	pe := flat.ChildByKind(tp, googlesql.ASTNodeKindAstPathExpression)
	if pe == sqlir.InvalidNode {
		return parserFromItem{}, false
	}

	parts := flat.PathParts(pe)
	if len(parts) == 0 {
		return parserFromItem{}, false
	}

	ref := tableRefFromPath(parts, defProj, defDS)
	fullName := ref.FullName()
	if fullName == "" {
		fullName = strings.Join(parts, ".")
	}

	var meta *catalog.TableMeta
	if snap.Store != nil {
		if m, found := snap.Store.BorrowTableFolded(ref); found {
			meta = m
			if m.Ref.FullName() != "" {
				fullName = m.Ref.FullName()
			}
		}
	}

	alias := ""
	if al := flat.ChildByKind(tp, googlesql.ASTNodeKindAstAlias); al != sqlir.InvalidNode {
		if ident := flat.ChildByKind(al, googlesql.ASTNodeKindAstIdentifier); ident != sqlir.InvalidNode {
			alias = flat.IdentName(ident)
		}
	}

	return parserFromItem{
		alias:     alias,
		tableName: parts[len(parts)-1],
		fullName:  fullName,
		meta:      meta,
	}, true
}

func hoverFlatParserQualifier(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	flat *sqlir.FlatAST,
	items []parserFromItem,
	ctes map[string]sqlir.CTEEntry,
	qual string,
	s, e int,
) *Hover {
	for _, it := range items {
		if !matchesFromItemQual(it, qual) {
			continue
		}
		if it.meta != nil {
			return makeTableHover(snap, st, it.meta, s, e)
		}
		if cte, ok := ctes[strings.ToLower(it.tableName)]; ok {
			if cte.QueryNode != sqlir.InvalidNode {
				if cols := extractSelectAliasesFromFlatQuery(flat, cte.QueryNode); len(cols) > 0 {
					return makeHoverAtLocalSpan(
						snap, st,
						fmt.Sprintf("### CTE `%s`\n\nColumns: %s", it.tableName, strings.Join(cols, ", ")),
						s, e,
					)
				}
			}
		}
	}

	return nil
}

func matchesFromItemQual(it parserFromItem, qual string) bool {
	if qual == "" {
		return true
	}
	if it.alias != "" {
		return strings.EqualFold(it.alias, qual)
	}

	return strings.EqualFold(it.tableName, qual)
}

func resolveFlatParserColFromItems(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	stmtSQL string,
	items []parserFromItem,
	ctes map[string]sqlir.CTEEntry,
	qual string,
	fieldParts []string,
	visited map[string]bool,
) *parserResolvedCol {
	for _, it := range items {
		if !matchesFromItemQual(it, qual) {
			continue
		}

		if it.meta != nil {
			if _, ok := it.meta.FindField(fieldParts...); ok {
				return &parserResolvedCol{
					directOrig: &colOrigin{
						meta:    it.meta,
						colName: fieldParts[len(fieldParts)-1],
						path:    fieldParts,
					},
				}
			}
		}

		if len(ctes) == 0 {
			continue
		}

		cteKey := strings.ToLower(it.tableName)
		if cte, ok := ctes[cteKey]; ok && !visited[cteKey] {
			if visited == nil {
				visited = make(map[string]bool)
			}
			visited[cteKey] = true
			res := resolveFlatParserColInCTE(snap, flat, stmtSQL, cte, ctes, fieldParts[0], visited)
			delete(visited, cteKey)
			if res != nil {
				return res
			}
		}
	}

	return nil
}

func resolveFlatParserColInCTE(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	stmtSQL string,
	cte sqlir.CTEEntry,
	ctes map[string]sqlir.CTEEntry,
	colName string,
	visited map[string]bool,
) *parserResolvedCol {
	if cte.QueryNode == sqlir.InvalidNode {
		return nil
	}

	res := resolveFlatParserColInQuery(snap, flat, stmtSQL, cte.QueryNode, ctes, colName, visited)
	if res == nil {
		return nil
	}

	if res.roleTag == "" {
		res.roleTag = formatRoleTag(fmt.Sprintf("from CTE `%s`", cte.Name), res.kind)
	} else if !strings.HasPrefix(res.roleTag, "from CTE") {
		res.roleTag = fmt.Sprintf("from CTE `%s` · %s", cte.Name, res.roleTag)
	}

	return res
}

func resolveFlatParserColInQuery(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	stmtSQL string,
	q uint32,
	ctes map[string]sqlir.CTEEntry,
	colName string,
	visited map[string]bool,
) *parserResolvedCol {
	if q == sqlir.InvalidNode {
		return nil
	}

	if res := resolveFlatParserColInPipeOps(snap, flat, stmtSQL, q, colName); res != nil {
		return res
	}

	for c := flat.Nodes[q].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if flat.Kind(c) == googlesql.ASTNodeKindAstWithClause {
			continue
		}

		return resolveFlatParserColInQueryExpr(snap, flat, stmtSQL, c, ctes, colName, visited)
	}

	return nil
}

func resolveFlatParserColInPipeOps(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	stmtSQL string,
	q uint32,
	colName string,
) *parserResolvedCol {
	var pipeOps []uint32
	for c := flat.Nodes[q].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if sqlir.IsPipeOperatorKind(flat.Kind(c)) {
			pipeOps = append(pipeOps, c)
		}
	}

	for _, op := range slices.Backward(pipeOps) {
		res, stop := resolveFlatParserColInPipeOp(snap, flat, stmtSQL, op, colName)
		if res != nil || stop {
			return res
		}
	}

	return nil
}

func resolveFlatParserColInPipeOp(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	stmtSQL string,
	op uint32,
	colName string,
) (res *parserResolvedCol, stop bool) {
	switch flat.Kind(op) {
	case googlesql.ASTNodeKindAstPipeSelect:
		sel := flat.ChildByKind(op, googlesql.ASTNodeKindAstSelect)
		if sel == sqlir.InvalidNode {
			return nil, false
		}
		var hasStar bool
		res, hasStar = resolveFlatParserColInSelectList(snap, flat, stmtSQL, sel, colName)
		return res, res != nil || !hasStar
	case googlesql.ASTNodeKindAstPipeExtend,
		googlesql.ASTNodeKindAstPipeAggregate,
		googlesql.ASTNodeKindAstPipeWindow:
		sel := flat.ChildByKind(op, googlesql.ASTNodeKindAstSelect)
		if sel == sqlir.InvalidNode {
			return nil, false
		}
		res, _ = resolveFlatParserColInSelectList(snap, flat, stmtSQL, sel, colName)
		return res, res != nil
	default:
		return nil, false
	}
}

func resolveFlatParserColInQueryExpr(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	stmtSQL string,
	qe uint32,
	ctes map[string]sqlir.CTEEntry,
	colName string,
	visited map[string]bool,
) *parserResolvedCol {
	if qe == sqlir.InvalidNode {
		return nil
	}

	switch flat.Kind(qe) {
	case googlesql.ASTNodeKindAstQuery:
		return resolveFlatParserColInQuery(snap, flat, stmtSQL, qe, ctes, colName, visited)
	case googlesql.ASTNodeKindAstSelect:
		return resolveFlatParserColInSelect(snap, flat, stmtSQL, qe, ctes, colName, visited)
	case googlesql.ASTNodeKindAstFromQuery:
		fc := flat.ChildByKind(qe, googlesql.ASTNodeKindAstFromClause)
		if fc == sqlir.InvalidNode {
			return nil
		}
		items := extractFlatFromClauseItems(snap, flat, fc)
		return resolveFlatParserColFromItems(snap, flat, stmtSQL, items, ctes, "", []string{colName}, visited)
	case googlesql.ASTNodeKindAstSetOperation:
		return resolveFlatParserColInSetOp(snap, flat, stmtSQL, qe, ctes, colName, visited)
	default:
		return nil
	}
}

func resolveFlatParserColInSelect(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	stmtSQL string,
	sel uint32,
	ctes map[string]sqlir.CTEEntry,
	colName string,
	visited map[string]bool,
) *parserResolvedCol {
	res, hasStar := resolveFlatParserColInSelectList(snap, flat, stmtSQL, sel, colName)
	if res != nil {
		return res
	}
	if !hasStar {
		return nil
	}

	fc := flat.ChildByKind(sel, googlesql.ASTNodeKindAstFromClause)
	if fc == sqlir.InvalidNode {
		return nil
	}

	items := extractFlatFromClauseItems(snap, flat, fc)

	return resolveFlatParserColFromItems(snap, flat, stmtSQL, items, ctes, "", []string{colName}, visited)
}

func resolveFlatParserColInSelectList(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	stmtSQL string,
	sel uint32,
	colName string,
) (res *parserResolvedCol, hasStar bool) {
	sl := flat.ChildByKind(sel, googlesql.ASTNodeKindAstSelectList)
	if sl == sqlir.InvalidNode {
		return nil, false
	}

	aliasMap := buildFlatASTTableAliasMap(snap, flat, sel)
	for c := flat.Nodes[sl].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if flat.Kind(c) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		expr := flat.Nodes[c].FirstChild
		if isFlatStarExpr(flat, expr) {
			hasStar = true
			continue
		}

		if !strings.EqualFold(flatSelectColumnName(flat, c), colName) {
			continue
		}

		es, ee, _ := flat.NodeSpan(expr)
		sqlType, kind := inferFlatParserExprTypeAndKind(flat, stmtSQL, expr)
		deps := collectFlatParserExprDeps(flat, expr, aliasMap)

		return &parserResolvedCol{
			sqlType: sqlType,
			kind:    kind,
			exprSQL: formatExprSnippet(stmtSQL, es, ee),
			deps:    deps,
		}, hasStar
	}

	return nil, hasStar
}

func resolveFlatParserColInSetOp(
	snap *DocumentSnapshot,
	flat *sqlir.FlatAST,
	stmtSQL string,
	so uint32,
	ctes map[string]sqlir.CTEEntry,
	colName string,
	visited map[string]bool,
) *parserResolvedCol {
	opLabel := flatParserSetOpLabel(flat, stmtSQL, so)
	var sqlType string
	var deps []exprDependency
	seen := make(map[string]bool)
	matchedAny := false

	for c := flat.Nodes[so].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if flat.Kind(c) == googlesql.ASTNodeKindAstSetOperationMetadataList {
			continue
		}

		branchRes := resolveFlatParserColInQueryExpr(snap, flat, stmtSQL, c, ctes, colName, visited)
		if branchRes == nil {
			continue
		}
		matchedAny = true
		if sqlType == "" && branchRes.sqlType != "" {
			sqlType = branchRes.sqlType
		}

		dep := flatParserBranchToDep(flat, c, colName, branchRes)
		low := strings.ToLower(dep.label)
		if low != "" && !seen[low] {
			seen[low] = true
			deps = append(deps, dep)
		}
	}

	if !matchedAny {
		return nil
	}

	return &parserResolvedCol{
		sqlType: sqlType,
		roleTag: opLabel,
		deps:    deps,
	}
}

func flatParserBranchToDep(flat *sqlir.FlatAST, branch uint32, colName string, res *parserResolvedCol) exprDependency {
	if srcCTE := flatParserBranchSourceName(flat, branch); srcCTE != "" {
		var via []string
		for _, d := range res.deps {
			via = append(via, d.label)
		}
		return exprDependency{
			kind:       depDerived,
			label:      srcCTE + "." + colName,
			sqlType:    res.sqlType,
			viaSources: via,
		}
	}

	if len(res.deps) > 0 {
		return res.deps[0]
	}

	return exprDependency{
		kind:    depDerived,
		label:   colName,
		sqlType: res.sqlType,
	}
}

func flatParserBranchSourceName(flat *sqlir.FlatAST, branch uint32) string {
	end := flat.Nodes[branch].SubtreeEnd
	for i := branch; i < end; i++ {
		if flat.Kind(i) != googlesql.ASTNodeKindAstTablePathExpression {
			continue
		}
		if pe := flat.ChildByKind(i, googlesql.ASTNodeKindAstPathExpression); pe != sqlir.InvalidNode {
			if parts := flat.PathParts(pe); len(parts) > 0 {
				return parts[len(parts)-1]
			}
		}
	}

	return ""
}

func flatParserSetOpLabel(flat *sqlir.FlatAST, stmtSQL string, so uint32) string {
	s, e, ok := flat.NodeSpan(so)
	if !ok || e <= s || e > len(stmtSQL) {
		return "UNION"
	}
	upper := strings.ToUpper(stmtSQL[s:e])
	switch {
	case strings.Contains(upper, "UNION ALL"):
		return "UNION ALL"
	case strings.Contains(upper, "UNION DISTINCT"):
		return "UNION DISTINCT"
	case strings.Contains(upper, "INTERSECT ALL"):
		return "INTERSECT ALL"
	case strings.Contains(upper, "INTERSECT DISTINCT"):
		return "INTERSECT DISTINCT"
	case strings.Contains(upper, "EXCEPT ALL"):
		return "EXCEPT ALL"
	case strings.Contains(upper, "EXCEPT DISTINCT"):
		return "EXCEPT DISTINCT"
	default:
		return "UNION"
	}
}

type withExprVarFlat struct {
	name      string
	identID   uint32
	exprID    uint32
	exprStart int
	exprEnd   int
}

func collectWithExprVarsFlat(flat *sqlir.FlatAST, nodeID uint32) []withExprVarFlat {
	if flat == nil || nodeID == sqlir.InvalidNode || int(nodeID) >= len(flat.Nodes) {
		return nil
	}

	var out []withExprVarFlat
	for cur := flat.Nodes[nodeID].Parent; cur != sqlir.InvalidNode; cur = flat.Nodes[cur].Parent {
		if flat.Kind(cur) == googlesql.ASTNodeKindAstWithExpression {
			out = appendWithExprVarsFromNode(flat, cur, nodeID, out)
		}
	}

	return out
}

func appendWithExprVarsFromNode(flat *sqlir.FlatAST, withNode, nodeID uint32, out []withExprVarFlat) []withExprVarFlat {
	varsList := flat.ChildByKind(withNode, googlesql.ASTNodeKindAstSelectList)
	if varsList == sqlir.InvalidNode {
		return out
	}

	inVarsList := flat.Contains(varsList, nodeID)
	var cols []uint32
	for c := flat.Nodes[varsList].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if flat.Kind(c) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}
		if inVarsList && (c == nodeID || flat.Contains(c, nodeID)) {
			break
		}
		cols = append(cols, c)
	}

	for _, sc := range slices.Backward(cols) {
		if v, ok := extractWithExprVarFromSelectCol(flat, sc); ok {
			out = append(out, v)
		}
	}

	return out
}

func extractWithExprVarFromSelectCol(flat *sqlir.FlatAST, sc uint32) (withExprVarFlat, bool) {
	al := flat.ChildByKind(sc, googlesql.ASTNodeKindAstAlias)
	if al == sqlir.InvalidNode {
		return withExprVarFlat{}, false
	}
	id := flat.ChildByKind(al, googlesql.ASTNodeKindAstIdentifier)
	if id == sqlir.InvalidNode {
		return withExprVarFlat{}, false
	}
	name := flat.IdentName(id)
	if name == "" {
		return withExprVarFlat{}, false
	}

	exprID := flat.Nodes[sc].FirstChild
	var es, ee int
	if exprID != sqlir.InvalidNode && flat.Kind(exprID) != googlesql.ASTNodeKindAstAlias {
		es, ee, _ = flat.NodeSpan(exprID)
	}

	return withExprVarFlat{
		name:      name,
		identID:   id,
		exprID:    exprID,
		exprStart: es,
		exprEnd:   ee,
	}, true
}

func hoverWithExprVarFlat(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	flat *sqlir.FlatAST,
	pe uint32,
	varName string,
	s, e int,
) *Hover {
	for _, v := range collectWithExprVarsFlat(flat, pe) {
		if !strings.EqualFold(v.name, varName) {
			continue
		}

		sqlType := lookupWithExprVarType(st.FlatResolved, v)
		return makeSimpleTypeHover(snap, st, v.name, sqlType, s, e)
	}

	return nil
}

func lookupWithExprVarType(frList []*sqlir.FlatResolved, v withExprVarFlat) string {
	var fallback string
	for _, fr := range frList {
		if fr == nil {
			continue
		}

		if tn, exact := lookupWithVarComputedType(fr, v); tn != "" {
			if exact {
				return tn
			}
			if fallback == "" {
				fallback = tn
			}
		}

		if fallback == "" {
			fallback = lookupWithVarColumnType(fr, v.name)
		}
	}

	return fallback
}

func lookupWithVarComputedType(fr *sqlir.FlatResolved, v withExprVarFlat) (typ string, exact bool) {
	var fallback string
	for _, cc := range fr.ComputedCols {
		col, ok := fr.ColumnByID(cc.ColID)
		if !ok || !strings.EqualFold(col.Name, v.name) {
			continue
		}
		tn := fr.TypeName(col.TypeID)
		if tn == "" {
			continue
		}
		if v.exprEnd > v.exprStart && int(cc.ExprID) < len(fr.Exprs) {
			ex := fr.Exprs[cc.ExprID]
			if int(ex.Start) == v.exprStart && int(ex.End) == v.exprEnd {
				return tn, true
			}
		}
		if fallback == "" {
			fallback = tn
		}
	}

	return fallback, false
}

func lookupWithVarColumnType(fr *sqlir.FlatResolved, name string) string {
	for i := range fr.Columns {
		if strings.EqualFold(fr.Columns[i].Name, name) {
			if tn := fr.TypeName(fr.Columns[i].TypeID); tn != "" {
				return tn
			}
		}
	}

	return ""
}
