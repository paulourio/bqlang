package rules

import (
	"maps"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

func nodeSpan(a *sqlir.FlatAST, id uint32) syntax.ByteSpan {
	if a == nil || int(id) >= len(a.Nodes) {
		return syntax.ByteSpan{}
	}

	n := a.Nodes[id]

	return syntax.ByteSpan{Start: int(n.Start), End: int(n.End)}
}

func identValue(a *sqlir.FlatAST, id uint32) string {
	if a == nil || id == sqlir.InvalidNode || int(id) >= len(a.Nodes) {
		return ""
	}

	if p := a.Payload(id); p != "" {
		return p
	}

	txt := a.Text(id)
	if len(txt) >= 2 && txt[0] == '`' && txt[len(txt)-1] == '`' {
		if unquoted, ok := syntax.UnquoteBacktick(txt); ok {
			return unquoted
		}

		return txt[1 : len(txt)-1]
	}

	return txt
}

func pathTail(parts []string) string {
	if len(parts) == 0 {
		return ""
	}

	return parts[len(parts)-1]
}

// normalizeTablePathParts splits backticked BigQuery dotted table paths
// (e.g. `proj.ds.users` -> ["proj", "ds", "users"]) while preserving
// domain-scoped project prefixes (e.g. `example.com:proj.ds.tbl` or
// `example.com:proj`.ds.tbl -> ["example.com:proj", "ds", "tbl"]).
func normalizeTablePathParts(parts []string) []string {
	if len(parts) == 0 {
		return parts
	}

	if len(parts) == 1 {
		if !tablePathSegmentNeedsSplit(parts[0]) {
			return parts
		}

		return splitTablePathSegment(parts[0])
	}

	if !slices.ContainsFunc(parts, tablePathSegmentNeedsSplit) {
		return parts
	}

	out := make([]string, 0, len(parts)+2)
	for _, p := range parts {
		out = append(out, splitTablePathSegment(p)...)
	}

	return out
}

func tablePathSegmentNeedsSplit(s string) bool {
	if s == "" {
		return false
	}

	_, after, hasColon := strings.Cut(s, ":")
	if !hasColon {
		return strings.Contains(s, ".")
	}

	return strings.ContainsAny(after, ".:")
}

// splitTablePathSegment splits one BigQuery table path segment into its
// constituent identifiers while keeping domain-scoped project IDs
// (`example.com:proj`) intact.
func splitTablePathSegment(s string) []string {
	if !tablePathSegmentNeedsSplit(s) {
		if s == "" {
			return nil
		}

		return []string{s}
	}

	colon := strings.IndexByte(s, ':')
	if colon >= 0 {
		before := s[:colon]
		after := s[colon+1:]
		if colon2 := strings.IndexByte(after, ':'); colon2 >= 0 {
			proj := s[:colon+1+colon2]
			rest := after[colon2+1:]
			out := make([]string, 0, 3)
			if proj != "" {
				out = append(out, proj)
			}

			return appendDotSegments(out, rest)
		}

		if strings.Contains(before, ".") {
			// Domain-scoped project: example.com:proj.ds.tbl ->
			// ["example.com:proj", "ds", "tbl"].
			restSegs := appendDotSegments(nil, after)
			if len(restSegs) == 0 {
				return []string{s}
			}

			out := make([]string, 0, len(restSegs))
			out = append(out, before+":"+restSegs[0])

			return append(out, restSegs[1:]...)
		}

		// Legacy colon separator: proj:ds.tbl -> ["proj", "ds", "tbl"].
		if strings.Contains(after, ".") {
			out := make([]string, 0, 3)
			if before != "" {
				out = append(out, before)
			}

			return appendDotSegments(out, after)
		}

		return []string{s}
	}

	out := appendDotSegments(nil, s)
	if len(out) == 0 {
		return []string{s}
	}

	return out
}

func appendDotSegments(dst []string, s string) []string {
	for rest := s; ; {
		idx := strings.IndexByte(rest, '.')
		if idx < 0 {
			if rest != "" {
				dst = append(dst, rest)
			}

			return dst
		}

		if idx > 0 {
			dst = append(dst, rest[:idx])
		}

		rest = rest[idx+1:]
	}
}

// collectEnclosingRoutineAndLoopVars returns lower-cased parameter names of
// enclosing CREATE [TABLE] FUNCTION / CREATE PROCEDURE statements and loop
// variables of enclosing FOR ... IN / GQL FOR statements visible at nodeID.
func collectEnclosingRoutineAndLoopVars(a *sqlir.FlatAST, nodeID uint32) map[string]struct{} {
	if !a.HasKind(googlesql.ASTNodeKindAstCreateFunctionStatement) &&
		!a.HasKind(googlesql.ASTNodeKindAstCreateTableFunctionStatement) &&
		!a.HasKind(googlesql.ASTNodeKindAstCreateProcedureStatement) &&
		!a.HasKind(googlesql.ASTNodeKindAstForInStatement) &&
		!a.HasKind(googlesql.ASTNodeKindAstGqlFor) {
		return nil
	}

	var out map[string]struct{}
	for cur := a.Nodes[nodeID].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstCreateFunctionStatement,
			googlesql.ASTNodeKindAstCreateTableFunctionStatement:
			if decl := a.ChildByKind(cur, googlesql.ASTNodeKindAstFunctionDeclaration); decl != sqlir.InvalidNode {
				out = addFunctionParamNames(a, a.ChildByKind(decl, googlesql.ASTNodeKindAstFunctionParameters), out)
			}
		case googlesql.ASTNodeKindAstCreateProcedureStatement:
			out = addFunctionParamNames(a, a.ChildByKind(cur, googlesql.ASTNodeKindAstFunctionParameters), out)
		case googlesql.ASTNodeKindAstForInStatement, googlesql.ASTNodeKindAstGqlFor:
			out = addEnclosingForLoopVar(a, cur, nodeID, out)
		default:
		}
	}

	return out
}

func addLowerNameToSet(dst map[string]struct{}, name string) map[string]struct{} {
	if name == "" {
		return dst
	}

	if dst == nil {
		dst = make(map[string]struct{})
	}

	dst[strings.ToLower(name)] = struct{}{}

	return dst
}

func addFunctionParamNames(a *sqlir.FlatAST, paramsID uint32, dst map[string]struct{}) map[string]struct{} {
	if paramsID == sqlir.InvalidNode || a.Kind(paramsID) != googlesql.ASTNodeKindAstFunctionParameters {
		return dst
	}

	for p := a.Nodes[paramsID].FirstChild; p != sqlir.InvalidNode; p = a.Nodes[p].NextSibling {
		if a.Kind(p) != googlesql.ASTNodeKindAstFunctionParameter {
			continue
		}

		if ident := a.ChildByKind(p, googlesql.ASTNodeKindAstIdentifier); ident != sqlir.InvalidNode {
			dst = addLowerNameToSet(dst, identValue(a, ident))
		}
	}

	return dst
}

func addEnclosingForLoopVar(a *sqlir.FlatAST, loopID, nodeID uint32, dst map[string]struct{}) map[string]struct{} {
	if a.Kind(loopID) == googlesql.ASTNodeKindAstForInStatement {
		bodyID := a.ChildByKind(loopID, googlesql.ASTNodeKindAstStatementList)
		if bodyID == sqlir.InvalidNode || (nodeID != bodyID && !a.Contains(bodyID, nodeID)) {
			return dst
		}

		if varID := a.ChildByKind(loopID, googlesql.ASTNodeKindAstIdentifier); varID != sqlir.InvalidNode {
			return addLowerNameToSet(dst, identValue(a, varID))
		}

		return dst
	}

	varID := a.Nodes[loopID].FirstChild
	if varID == sqlir.InvalidNode {
		return dst
	}

	exprID := a.Nodes[varID].NextSibling
	if exprID != sqlir.InvalidNode && (nodeID == exprID || a.Contains(exprID, nodeID)) {
		return dst
	}

	return addLowerNameToSet(dst, identValue(a, varID))
}

// findAncestorKind returns the nearest proper ancestor of id whose kind is
// one of kinds. Rules call it once per node, so on a statement that has no
// node of those kinds it answers from FlatAST.KindPresent instead of
// walking to the root: the walk would make deeply nested statements
// quadratic.
func findAncestorKind(a *sqlir.FlatAST, id uint32, kinds ...googlesql.ASTNodeKind) uint32 {
	if a == nil || int(id) >= len(a.Nodes) {
		return sqlir.InvalidNode
	}

	var mask [8]uint64
	sqlir.SetKindMask(&mask, kinds...)
	if !a.HasAnyKind(&mask) {
		return sqlir.InvalidNode
	}

	for cur := a.Nodes[id].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		k := uint32(a.Nodes[cur].Kind)
		if int(k>>6) < len(mask) && mask[k>>6]&(uint64(1)<<(k&63)) != 0 {
			return cur
		}
	}

	return sqlir.InvalidNode
}

func hasAncestorKind(a *sqlir.FlatAST, id uint32, kinds ...googlesql.ASTNodeKind) bool {
	return findAncestorKind(a, id, kinds...) != sqlir.InvalidNode
}

func enclosingTempCreateTable(a *sqlir.FlatAST, id uint32) bool {
	if a == nil || int(id) >= len(a.Nodes) {
		return false
	}

	for cur := id; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		if a.Kind(cur) == googlesql.ASTNodeKindAstCreateTableStatement &&
			(a.Nodes[cur].Flags&sqlir.FlagTemp) != 0 {
			return true
		}
	}

	return false
}

func isTempTableRef(a *sqlir.FlatAST, scriptTemps map[string]struct{}, parts []string) bool {
	if len(parts) == 0 {
		return false
	}

	if a != nil && a.Scope().IsTempTable(parts) {
		return true
	}

	if len(scriptTemps) == 0 {
		return false
	}

	lower := strings.ToLower(strings.Join(parts, "."))
	if _, ok := scriptTemps[lower]; ok {
		return true
	}

	if len(parts) == 1 {
		if after, ok := strings.CutPrefix(lower, "_session."); ok {
			_, found := scriptTemps[after]

			return found
		}
	}

	if len(parts) == 2 && strings.EqualFold(parts[0], "_session") {
		_, ok := scriptTemps[strings.ToLower(parts[1])]

		return ok
	}

	return false
}

func splitQualifiedParts(parts []string) []string {
	var out []string
	for _, p := range parts {
		p = strings.Trim(strings.TrimSpace(p), "`")
		if p == "" {
			continue
		}

		for _, seg := range splitTablePathSegment(p) {
			seg = strings.Trim(strings.TrimSpace(seg), "`")
			if seg != "" {
				out = append(out, seg)
			}
		}
	}

	return out
}

func isInformationSchemaPath(parts []string) bool {
	for _, p := range splitQualifiedParts(parts) {
		if strings.EqualFold(p, "INFORMATION_SCHEMA") {
			return true
		}
	}

	return false
}

type fromSourceKind uint8

const (
	fromSourceTable fromSourceKind = iota
	fromSourceSubquery
	fromSourceUnnest
	fromSourceGraph
	fromSourceTVF
)

type fromSourceInfo struct {
	nodeID         uint32
	kind           fromSourceKind
	parts          []string
	alias          string
	pipeAsNode     uint32
	hasPipeAs      bool
	schemaModified bool
}

func selectFromSources(a *sqlir.FlatAST, selID uint32) []fromSourceInfo {
	if a == nil || selID == sqlir.InvalidNode {
		return nil
	}

	if a.Kind(selID) == googlesql.ASTNodeKindAstSelect {
		if fromID := a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause); fromID != sqlir.InvalidNode {
			return collectFromSources(a, fromID)
		}

		parent := a.Nodes[selID].Parent
		if parent != sqlir.InvalidNode && a.Kind(parent) == googlesql.ASTNodeKindAstPipeSelect {
			return pipeFromSources(a, parent)
		}

		return nil
	}

	if isPipeStageKind(a.Kind(selID)) {
		return pipeFromSources(a, selID)
	}

	return nil
}

func pipeFromSources(a *sqlir.FlatAST, stageID uint32) []fromSourceInfo {
	if a == nil || stageID == sqlir.InvalidNode {
		return nil
	}

	container := a.Nodes[stageID].Parent
	if container == sqlir.InvalidNode {
		return nil
	}

	return pipeContainerSources(a, container, stageID)
}

func pipeContainerSources(a *sqlir.FlatAST, containerID, stopStageID uint32) []fromSourceInfo {
	var sources []fromSourceInfo
	if a.Kind(containerID) == googlesql.ASTNodeKindAstSubpipeline {
		sources = subpipelineInitialSources(a, containerID)
	}

	for c := a.Nodes[containerID].FirstChild; c != sqlir.InvalidNode && c != stopStageID; c = a.Nodes[c].NextSibling {
		sources = stepPipeSources(a, c, sources)
	}

	return sources
}

func subpipelineInitialSources(a *sqlir.FlatAST, subID uint32) []fromSourceInfo {
	cp := a.Nodes[subID].Parent
	if cp == sqlir.InvalidNode {
		return nil
	}

	switch a.Kind(cp) {
	case googlesql.ASTNodeKindAstPipeFork,
		googlesql.ASTNodeKindAstPipeTee,
		googlesql.ASTNodeKindAstPipeIf,
		googlesql.ASTNodeKindAstPipeLog:
		return pipeFromSources(a, cp)
	case googlesql.ASTNodeKindAstPipeRecursiveUnion:
		sources := pipeFromSources(a, cp)
		if alias := extractNodeAlias(a, cp); alias != "" {
			return aliasPipeSources(sources, cp, alias)
		}

		return sources
	case googlesql.ASTNodeKindAstPipeIfCase:
		return pipeFromSources(a, a.Nodes[cp].Parent)
	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
		return pipeFromSources(a, subID)
	default:
		return nil
	}
}

func stepPipeSources(a *sqlir.FlatAST, c uint32, prev []fromSourceInfo) []fromSourceInfo {
	ck := a.Kind(c)
	if isQueryExprKind(ck) {
		return queryExprPipeSources(a, c)
	}

	switch ck {
	case googlesql.ASTNodeKindAstSubpipeline:
		return stepSubpipelineSources(a, c, prev)
	case googlesql.ASTNodeKindAstPipeSelect,
		googlesql.ASTNodeKindAstPipeAggregate,
		googlesql.ASTNodeKindAstPipeSetOperation,
		googlesql.ASTNodeKindAstPipeRecursiveUnion,
		googlesql.ASTNodeKindAstPipePivot,
		googlesql.ASTNodeKindAstPipeUnpivot,
		googlesql.ASTNodeKindAstPipeMatchRecognize:
		return []fromSourceInfo{{nodeID: c, kind: fromSourceSubquery, alias: extractNodeAlias(a, c)}}
	case googlesql.ASTNodeKindAstPipeCall:
		return pipeCallSources(a, c)
	case googlesql.ASTNodeKindAstPipeJoin:
		return appendPipeJoinSources(a, c, prev)
	case googlesql.ASTNodeKindAstPipeAs:
		return aliasPipeSources(prev, c, extractNodeAlias(a, c))
	case googlesql.ASTNodeKindAstPipeIf:
		return stepPipeIfSources(a, c, prev)
	case googlesql.ASTNodeKindAstPipeExtend,
		googlesql.ASTNodeKindAstPipeWindow,
		googlesql.ASTNodeKindAstPipeSet,
		googlesql.ASTNodeKindAstPipeDrop,
		googlesql.ASTNodeKindAstPipeRename:
		return markSourcesSchemaModified(prev)
	default:
		return prev
	}
}

func queryExprPipeSources(a *sqlir.FlatAST, c uint32) []fromSourceInfo {
	switch a.Kind(c) {
	case googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(c, googlesql.ASTNodeKindAstFromClause)
		if fromID == sqlir.InvalidNode {
			return nil
		}

		return collectFromSources(a, fromID)
	case googlesql.ASTNodeKindAstTableClause:
		return tableClausePipeSources(a, c)
	case googlesql.ASTNodeKindAstQuery:
		return pipeContainerSources(a, c, sqlir.InvalidNode)
	default:
		return []fromSourceInfo{{nodeID: c, kind: fromSourceSubquery, alias: extractNodeAlias(a, c)}}
	}
}

func tableClausePipeSources(a *sqlir.FlatAST, tcID uint32) []fromSourceInfo {
	if pathID := a.ChildByKind(tcID, googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
		parts := normalizeTablePathParts(a.PathParts(pathID))

		return []fromSourceInfo{{
			nodeID: tcID,
			kind:   fromSourceTable,
			parts:  parts,
			alias:  pathTail(parts),
		}}
	}

	if tvfID := a.ChildByKind(tcID, googlesql.ASTNodeKindAstTvf); tvfID != sqlir.InvalidNode {
		return tvfPipeSources(a, tvfID)
	}

	return nil
}

func pipeCallSources(a *sqlir.FlatAST, callID uint32) []fromSourceInfo {
	tvfID := a.ChildByKind(callID, googlesql.ASTNodeKindAstTvf)
	if tvfID == sqlir.InvalidNode {
		return nil
	}

	return tvfPipeSources(a, tvfID)
}

func tvfPipeSources(a *sqlir.FlatAST, tvfID uint32) []fromSourceInfo {
	pathID := a.ChildByKind(tvfID, googlesql.ASTNodeKindAstPathExpression)
	parts := normalizeTablePathParts(a.PathParts(pathID))
	alias := extractNodeAlias(a, tvfID)
	if alias == "" {
		alias = pathTail(parts)
	}

	return []fromSourceInfo{{
		nodeID: tvfID,
		kind:   fromSourceTVF,
		parts:  parts,
		alias:  alias,
	}}
}

func stepSubpipelineSources(a *sqlir.FlatAST, subID uint32, prev []fromSourceInfo) []fromSourceInfo {
	sources := prev
	for c := a.Nodes[subID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		sources = stepPipeSources(a, c, sources)
	}

	return sources
}

func stepPipeIfSources(a *sqlir.FlatAST, pipeIfID uint32, prev []fromSourceInfo) []fromSourceInfo {
	var merged []fromSourceInfo
	hasElse := false
	hasBranch := false

	for ch := a.Nodes[pipeIfID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstPipeIfCase:
			subID := a.ChildByKind(ch, googlesql.ASTNodeKindAstSubpipeline)
			if subID == sqlir.InvalidNode {
				continue
			}

			hasBranch = true
			merged = appendUniquePipeSources(merged, stepSubpipelineSources(a, subID, prev))
		case googlesql.ASTNodeKindAstSubpipeline:
			hasElse = true
			hasBranch = true
			merged = appendUniquePipeSources(merged, stepSubpipelineSources(a, ch, prev))
		default:
		}
	}

	if !hasBranch {
		return prev
	}

	if !hasElse {
		merged = appendUniquePipeSources(merged, prev)
	}

	return merged
}

func appendUniquePipeSources(dst, srcs []fromSourceInfo) []fromSourceInfo {
	for _, src := range srcs {
		found := false
		for i := range dst {
			if samePipeSourceKey(dst[i], src) {
				dst[i].schemaModified = dst[i].schemaModified || src.schemaModified
				found = true

				break
			}
		}

		if !found {
			dst = append(dst, src)
		}
	}

	return dst
}

func samePipeSourceKey(a, b fromSourceInfo) bool {
	return a.nodeID == b.nodeID &&
		a.kind == b.kind &&
		a.pipeAsNode == b.pipeAsNode &&
		a.hasPipeAs == b.hasPipeAs &&
		strings.EqualFold(a.alias, b.alias)
}

func appendPipeJoinSources(a *sqlir.FlatAST, joinStageID uint32, prev []fromSourceInfo) []fromSourceInfo {
	joinID := a.ChildByKind(joinStageID, googlesql.ASTNodeKindAstJoin)
	if joinID == sqlir.InvalidNode {
		return prev
	}

	rhs := collectFromSources(a, joinID)
	out := make([]fromSourceInfo, 0, len(prev)+len(rhs))
	out = append(out, prev...)
	out = append(out, rhs...)

	return out
}

func aliasPipeSources(prev []fromSourceInfo, pipeAsID uint32, alias string) []fromSourceInfo {
	if len(prev) == 0 {
		return []fromSourceInfo{{
			nodeID:     pipeAsID,
			kind:       fromSourceSubquery,
			alias:      alias,
			pipeAsNode: pipeAsID,
			hasPipeAs:  true,
		}}
	}

	out := slices.Clone(prev)
	for i := range out {
		out[i].alias = alias
		out[i].pipeAsNode = pipeAsID
		out[i].hasPipeAs = true
	}

	return out
}

func markSourcesSchemaModified(prev []fromSourceInfo) []fromSourceInfo {
	if len(prev) == 0 {
		return nil
	}

	out := slices.Clone(prev)
	for i := range out {
		out[i].schemaModified = true
	}

	return out
}

func collectFromSources(a *sqlir.FlatAST, fromID uint32) []fromSourceInfo {
	if a == nil || fromID == sqlir.InvalidNode {
		return nil
	}

	var out []fromSourceInfo
	subEnd := a.Nodes[fromID].SubtreeEnd

	for i := fromID + 1; i < subEnd; {
		kind := a.Kind(i)
		switch kind {
		case googlesql.ASTNodeKindAstTablePathExpression:
			unnestChild := a.ChildByKind(i, googlesql.ASTNodeKindAstUnnestExpression)
			pathID := a.ChildByKind(i, googlesql.ASTNodeKindAstPathExpression)
			parts := normalizeTablePathParts(a.PathParts(pathID))
			alias := extractNodeAlias(a, i)
			if alias == "" {
				alias = pathTail(parts)
			}

			srcKind := fromSourceTable
			if unnestChild != sqlir.InvalidNode {
				srcKind = fromSourceUnnest
			}

			out = append(out, fromSourceInfo{
				nodeID: i,
				kind:   srcKind,
				parts:  parts,
				alias:  alias,
			})
			i = a.Nodes[i].SubtreeEnd

		case googlesql.ASTNodeKindAstTableSubquery:
			out = append(out, fromSourceInfo{
				nodeID: i,
				kind:   fromSourceSubquery,
				alias:  extractNodeAlias(a, i),
			})
			i = a.Nodes[i].SubtreeEnd

		case googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
			googlesql.ASTNodeKindAstUnnestExpression:
			out = append(out, fromSourceInfo{
				nodeID: i,
				kind:   fromSourceUnnest,
				alias:  extractNodeAlias(a, i),
			})
			i = a.Nodes[i].SubtreeEnd

		case googlesql.ASTNodeKindAstGraphTableQuery:
			out = append(out, fromSourceInfo{
				nodeID: i,
				kind:   fromSourceGraph,
				alias:  extractNodeAlias(a, i),
			})
			i = a.Nodes[i].SubtreeEnd

		case googlesql.ASTNodeKindAstTvf:
			pathID := a.ChildByKind(i, googlesql.ASTNodeKindAstPathExpression)
			parts := normalizeTablePathParts(a.PathParts(pathID))
			alias := extractNodeAlias(a, i)
			if alias == "" {
				alias = pathTail(parts)
			}

			out = append(out, fromSourceInfo{
				nodeID: i,
				kind:   fromSourceTVF,
				parts:  parts,
				alias:  alias,
			})
			i = a.Nodes[i].SubtreeEnd

		case googlesql.ASTNodeKindAstOnClause, googlesql.ASTNodeKindAstUsingClause, googlesql.ASTNodeKindAstQuery:
			i = a.Nodes[i].SubtreeEnd

		default:
			i++
		}
	}

	return out
}

func extractNodeAlias(a *sqlir.FlatAST, nodeID uint32) string {
	aliasID := a.ChildByKind(nodeID, googlesql.ASTNodeKindAstAlias)
	if aliasID == sqlir.InvalidNode {
		return ""
	}

	identID := a.ChildByKind(aliasID, googlesql.ASTNodeKindAstIdentifier)
	if identID == sqlir.InvalidNode {
		return ""
	}

	return identValue(a, identID)
}

type pipeFilterState struct {
	cols           map[string]struct{}
	shadowedUnqual map[string]struct{}
	activeAlias    string
}

func (s pipeFilterState) clone() pipeFilterState {
	var cols map[string]struct{}
	if len(s.cols) > 0 {
		cols = maps.Clone(s.cols)
	}

	var shadowed map[string]struct{}
	if len(s.shadowedUnqual) > 0 {
		shadowed = maps.Clone(s.shadowedUnqual)
	}

	return pipeFilterState{
		cols:           cols,
		shadowedUnqual: shadowed,
		activeAlias:    s.activeAlias,
	}
}

func (s pipeFilterState) hasCol(name string) bool {
	if len(s.cols) == 0 || name == "" {
		return false
	}

	_, ok := s.cols[strings.ToLower(name)]

	return ok
}

func initialPipeFilterState(a *sqlir.FlatAST, startID uint32, targetNames []string) pipeFilterState {
	cols := make(map[string]struct{}, len(targetNames))
	for _, t := range targetNames {
		if lower := strings.ToLower(t); lower != "" {
			cols[lower] = struct{}{}
		}
	}

	alias := strings.ToLower(extractNodeAlias(a, startID))
	if alias == "" {
		if pathID := a.ChildByKind(startID, googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
			alias = strings.ToLower(pathTail(splitQualifiedParts(a.PathParts(pathID))))
		}
	}

	return pipeFilterState{
		cols:        cols,
		activeAlias: alias,
	}
}

func enclosingWhereOrPipeHasIdent(a *sqlir.FlatAST, startID uint32, targetNames ...string) bool {
	if a == nil || startID == sqlir.InvalidNode || len(targetNames) == 0 {
		return false
	}

	state := initialPipeFilterState(a, startID, targetNames)
	prevChild := sqlir.InvalidNode
	for cur := startID; cur != sqlir.InvalidNode; prevChild, cur = cur, a.Nodes[cur].Parent {
		matched, cont, nextState := stepEnclosingScopeWhereHasIdent(a, cur, prevChild, state)
		if matched {
			return true
		}

		if !cont || len(nextState.cols) == 0 {
			return false
		}

		state = nextState
	}

	return false
}

func stepEnclosingScopeWhereHasIdent(
	a *sqlir.FlatAST,
	cur, prevChild uint32,
	state pipeFilterState,
) (matched, cont bool, nextState pipeFilterState) {
	switch a.Kind(cur) {
	case googlesql.ASTNodeKindAstSelect:
		if subtreeContainsTrackedIdent(a, a.ChildByKind(cur, googlesql.ASTNodeKindAstWhereClause), state) {
			return true, false, state
		}

		if selectHasNonPushdownWindowOrAggClause(a, cur) {
			return false, false, pipeFilterState{}
		}

		return false, true, applySelectProjectionToFilterState(a, cur, state)

	case googlesql.ASTNodeKindAstTableClause:
		if subtreeContainsTrackedIdent(a, a.ChildByKind(cur, googlesql.ASTNodeKindAstWhereClause), state) {
			return true, false, state
		}

		return false, false, state

	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
		firstStage := a.Nodes[cur].FirstChild
		if prevChild != sqlir.InvalidNode {
			firstStage = a.Nodes[prevChild].NextSibling
		}

		ok, outState := subpipelineStagesWhereHasIdentState(a, firstStage, state)
		if ok {
			return true, false, outState
		}

		return false, a.Kind(cur) != googlesql.ASTNodeKindAstQuery, outState

	case googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstWithClauseEntry,
		googlesql.ASTNodeKindAstAliasedQuery,
		googlesql.ASTNodeKindAstSetOperation,
		googlesql.ASTNodeKindAstPipeTee,
		googlesql.ASTNodeKindAstPipeFork,
		googlesql.ASTNodeKindAstPipeLog,
		googlesql.ASTNodeKindAstPipeRecursiveUnion,
		googlesql.ASTNodeKindAstPipeSetOperation:
		return false, false, state

	default:
		return false, true, state
	}
}

func selectHasNonPushdownWindowOrAggClause(a *sqlir.FlatAST, selID uint32) bool {
	if a == nil || selID == sqlir.InvalidNode {
		return false
	}

	if a.ChildByKind(selID, googlesql.ASTNodeKindAstQualify) != sqlir.InvalidNode ||
		a.ChildByKind(selID, googlesql.ASTNodeKindAstGroupBy) != sqlir.InvalidNode ||
		a.ChildByKind(selID, googlesql.ASTNodeKindAstHaving) != sqlir.InvalidNode ||
		a.ChildByKind(selID, googlesql.ASTNodeKindAstWindowClause) != sqlir.InvalidNode {
		return true
	}

	return selectHasDirectAnalyticCall(a, selID)
}

func selectHasDirectAnalyticCall(a *sqlir.FlatAST, rootID uint32) bool {
	if a == nil || rootID == sqlir.InvalidNode {
		return false
	}

	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID + 1; i < subEnd; {
		kind := a.Kind(i)
		if isSubqueryBoundaryKind(kind) {
			i = a.Nodes[i].SubtreeEnd

			continue
		}

		if kind == googlesql.ASTNodeKindAstAnalyticFunctionCall {
			return true
		}

		i++
	}

	return false
}

func subpipelineStagesWhereHasIdentState(
	a *sqlir.FlatAST,
	firstStage uint32,
	state pipeFilterState,
) (bool, pipeFilterState) {
	for c := firstStage; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if len(state.cols) == 0 {
			return false, state
		}

		matched, cont, nextState := stepSubpipelineStageWhereHasIdentState(a, c, state)
		if matched {
			return true, nextState
		}

		if !cont {
			return false, nextState
		}

		state = nextState
	}

	return false, state
}

func stepSubpipelineStageWhereHasIdentState(
	a *sqlir.FlatAST,
	c uint32,
	state pipeFilterState,
) (matched, cont bool, nextState pipeFilterState) {
	switch a.Kind(c) {
	case googlesql.ASTNodeKindAstPipeWhere:
		if selectHasDirectAnalyticCall(a, c) {
			return false, false, pipeFilterState{}
		}

		if subtreeContainsTrackedIdent(a, c, state) {
			return true, false, state
		}

	case googlesql.ASTNodeKindAstSubpipeline:
		var ok bool
		ok, state = subpipelineStagesWhereHasIdentState(a, a.Nodes[c].FirstChild, state)
		if ok {
			return true, false, state
		}

	case googlesql.ASTNodeKindAstPipeIf:
		var ok bool
		ok, state = pipeIfWhereHasIdentState(a, c, state)
		if ok {
			return true, false, state
		}

	case googlesql.ASTNodeKindAstPipeTee,
		googlesql.ASTNodeKindAstPipeLog,
		googlesql.ASTNodeKindAstPipeJoin:
		// TEE/LOG side-effect subpipelines do not filter the main scan;
		// JOIN preserves LHS scan columns and activeAlias.

	case googlesql.ASTNodeKindAstPipeAs:
		state.activeAlias = strings.ToLower(extractNodeAlias(a, c))

	case googlesql.ASTNodeKindAstPipeDrop:
		state = applyPipeDropToFilterState(a, c, state)

	case googlesql.ASTNodeKindAstPipeRename:
		state = applyPipeRenameToFilterState(a, c, state)

	case googlesql.ASTNodeKindAstPipeSelect:
		selID := a.ChildByKind(c, googlesql.ASTNodeKindAstSelect)
		if selectHasNonPushdownWindowOrAggClause(a, selID) {
			return false, false, pipeFilterState{}
		}

		state = applySelectProjectionToFilterState(a, selID, state)

	case googlesql.ASTNodeKindAstPipeSet:
		if selectHasDirectAnalyticCall(a, c) {
			return false, false, pipeFilterState{}
		}

		state = applyPipeSetToFilterState(a, c, state)

	case googlesql.ASTNodeKindAstPipeExtend:
		selID := a.ChildByKind(c, googlesql.ASTNodeKindAstSelect)
		if selectHasNonPushdownWindowOrAggClause(a, selID) {
			return false, false, pipeFilterState{}
		}

		state = applyPipeExtendToFilterState(a, selID, state)

	case googlesql.ASTNodeKindAstOrderBy, googlesql.ASTNodeKindAstPipeOrderBy:
		if selectHasDirectAnalyticCall(a, c) {
			return false, false, pipeFilterState{}
		}

	case googlesql.ASTNodeKindAstLimitOffset,
		googlesql.ASTNodeKindAstPipeLimitOffset,
		googlesql.ASTNodeKindAstPipeTablesample,
		googlesql.ASTNodeKindAstPipeWindow,
		googlesql.ASTNodeKindAstPipeFork,
		googlesql.ASTNodeKindAstPipeRecursiveUnion,
		googlesql.ASTNodeKindAstPipeSetOperation,
		googlesql.ASTNodeKindAstPipeAggregate,
		googlesql.ASTNodeKindAstPipeCall,
		googlesql.ASTNodeKindAstPipePivot,
		googlesql.ASTNodeKindAstPipeUnpivot,
		googlesql.ASTNodeKindAstPipeMatchRecognize,
		googlesql.ASTNodeKindAstPipeDescribe,
		googlesql.ASTNodeKindAstPipeStaticDescribe,
		googlesql.ASTNodeKindAstPipeExportData,
		googlesql.ASTNodeKindAstPipeCreateTable,
		googlesql.ASTNodeKindAstPipeInsert:
		return false, false, pipeFilterState{}

	default:
	}

	return false, true, state
}

func pipeIfWhereHasIdentState(
	a *sqlir.FlatAST,
	pipeIfID uint32,
	state pipeFilterState,
) (bool, pipeFilterState) {
	hasBranch := false
	hasElse := false
	allSatisfied := true
	var unsatisfiedEndStates []pipeFilterState

	for ch := a.Nodes[pipeIfID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		var subID uint32
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstPipeIfCase:
			subID = a.ChildByKind(ch, googlesql.ASTNodeKindAstSubpipeline)
			if subID == sqlir.InvalidNode {
				return false, pipeFilterState{}
			}
		case googlesql.ASTNodeKindAstSubpipeline:
			hasElse = true
			subID = ch
		default:
			continue
		}

		hasBranch = true
		matched, endState := subpipelineStagesWhereHasIdentState(a, a.Nodes[subID].FirstChild, state.clone())
		if !matched {
			allSatisfied = false
			unsatisfiedEndStates = append(unsatisfiedEndStates, endState)
		}
	}

	if !hasBranch {
		return false, state
	}

	if hasElse && allSatisfied {
		return true, state
	}

	if !hasElse {
		unsatisfiedEndStates = append(unsatisfiedEndStates, state.clone())
	}

	return false, intersectPipeFilterStates(unsatisfiedEndStates)
}

func intersectPipeFilterStates(states []pipeFilterState) pipeFilterState {
	if len(states) == 0 {
		return pipeFilterState{}
	}

	outCols := make(map[string]struct{}, len(states[0].cols))
	for k := range states[0].cols {
		keep := true
		for _, st := range states[1:] {
			if _, ok := st.cols[k]; !ok {
				keep = false

				break
			}
		}

		if keep {
			outCols[k] = struct{}{}
		}
	}

	alias := states[0].activeAlias
	for _, st := range states[1:] {
		if st.activeAlias != alias {
			alias = ""

			break
		}
	}

	return pipeFilterState{
		cols:        outCols,
		activeAlias: alias,
	}
}

func applyPipeDropToFilterState(a *sqlir.FlatAST, dropID uint32, state pipeFilterState) pipeFilterState {
	idList := a.ChildByKind(dropID, googlesql.ASTNodeKindAstIdentifierList)
	if idList == sqlir.InvalidNode {
		return state
	}

	for ch := a.Nodes[idList].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) == googlesql.ASTNodeKindAstIdentifier {
			delete(state.cols, strings.ToLower(identValue(a, ch)))
		}
	}

	return state
}

func applyPipeRenameToFilterState(a *sqlir.FlatAST, renameID uint32, state pipeFilterState) pipeFilterState {
	renamedFrom := make(map[string]struct{})
	renamedTo := make(map[string]struct{})

	for item := a.Nodes[renameID].FirstChild; item != sqlir.InvalidNode; item = a.Nodes[item].NextSibling {
		if a.Kind(item) != googlesql.ASTNodeKindAstPipeRenameItem {
			continue
		}

		oldNode := a.Nodes[item].FirstChild
		if oldNode == sqlir.InvalidNode {
			continue
		}

		newNode := a.Nodes[oldNode].NextSibling
		if newNode == sqlir.InvalidNode {
			continue
		}

		oldName := strings.ToLower(identValue(a, oldNode))
		newName := strings.ToLower(identValue(a, newNode))
		if oldName == "" || newName == "" {
			continue
		}

		if state.hasCol(oldName) {
			renamedFrom[oldName] = struct{}{}
			renamedTo[newName] = struct{}{}
		} else {
			renamedFrom[newName] = struct{}{}
		}
	}

	for oldName := range renamedFrom {
		delete(state.cols, oldName)
	}

	for newName := range renamedTo {
		state.cols[newName] = struct{}{}
	}

	return state
}

func applyPipeSetToFilterState(a *sqlir.FlatAST, setID uint32, state pipeFilterState) pipeFilterState {
	for item := a.Nodes[setID].FirstChild; item != sqlir.InvalidNode; item = a.Nodes[item].NextSibling {
		if a.Kind(item) != googlesql.ASTNodeKindAstPipeSetItem {
			continue
		}

		colNode := a.Nodes[item].FirstChild
		if colNode == sqlir.InvalidNode || a.Kind(colNode) != googlesql.ASTNodeKindAstIdentifier {
			continue
		}

		colName := strings.ToLower(identValue(a, colNode))
		exprNode := a.Nodes[colNode].NextSibling
		if srcCol := directPassthroughColName(a, exprNode, state.activeAlias); srcCol != "" &&
			strings.EqualFold(srcCol, colName) {
			continue
		}

		delete(state.cols, colName)
	}

	return state
}

func applyPipeExtendToFilterState(a *sqlir.FlatAST, selID uint32, state pipeFilterState) pipeFilterState {
	if selID == sqlir.InvalidNode {
		return state
	}

	selListID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if selListID == sqlir.InvalidNode {
		return state
	}

	for col := a.Nodes[selListID].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
		if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		if alias := strings.ToLower(extractNodeAlias(a, col)); alias != "" {
			delete(state.cols, alias)
		}
	}

	return state
}

func applySelectProjectionToFilterState(a *sqlir.FlatAST, selID uint32, state pipeFilterState) pipeFilterState {
	if a == nil || selID == sqlir.InvalidNode || len(state.cols) == 0 {
		return pipeFilterState{}
	}

	if selAsID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs); selAsID != sqlir.InvalidNode {
		if a.ChildByKind(selAsID, googlesql.ASTNodeKindAstPathExpression) != sqlir.InvalidNode ||
			a.Payload(selAsID) != "as_mode=STRUCT" {
			return pipeFilterState{}
		}
	}

	selListID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if selListID == sqlir.InvalidNode {
		return pipeFilterState{}
	}

	newCols := make(map[string]struct{}, len(state.cols))
	var shadowed []string

	for col := a.Nodes[selListID].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
		if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		shadow := applySelectColToFilterState(a, col, state, newCols)
		if shadow != "" {
			shadowed = append(shadowed, shadow)
		}
	}

	for _, s := range shadowed {
		delete(newCols, s)
	}

	return pipeFilterState{
		cols:        newCols,
		activeAlias: "",
	}
}

func applySelectColToFilterState(
	a *sqlir.FlatAST,
	col uint32,
	state pipeFilterState,
	newCols map[string]struct{},
) string {
	exprID := selectColExprNode(a, col)
	if exprID == sqlir.InvalidNode {
		return ""
	}

	explicitAlias := strings.ToLower(extractNodeAlias(a, col))
	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstStar:
		for k := range state.cols {
			newCols[k] = struct{}{}
		}

	case googlesql.ASTNodeKindAstStarWithModifiers:
		copyUnmodifiedStarCols(a, exprID, state, newCols)

	case googlesql.ASTNodeKindAstDotStar:
		if dotStarMatchesActiveAlias(a, exprID, state.activeAlias) {
			for k := range state.cols {
				newCols[k] = struct{}{}
			}
		}

	case googlesql.ASTNodeKindAstDotStarWithModifiers:
		if dotStarMatchesActiveAlias(a, exprID, state.activeAlias) {
			copyUnmodifiedStarCols(a, exprID, state, newCols)
		}

	default:
		if srcCol := directPassthroughColName(a, exprID, state.activeAlias); srcCol != "" && state.hasCol(srcCol) {
			outName := strings.ToLower(srcCol)
			if explicitAlias != "" {
				outName = explicitAlias
			}

			newCols[outName] = struct{}{}

			return ""
		}

		return explicitAlias
	}

	return ""
}

func copyUnmodifiedStarCols(
	a *sqlir.FlatAST,
	starID uint32,
	state pipeFilterState,
	newCols map[string]struct{},
) {
	modID := a.ChildByKind(starID, googlesql.ASTNodeKindAstStarModifiers)
	for k := range state.cols {
		if !starModifiersRemoveOrReplace(a, modID, k, state.activeAlias) {
			newCols[k] = struct{}{}
		}
	}
}

func starModifiersRemoveOrReplace(a *sqlir.FlatAST, modID uint32, colName, activeAlias string) bool {
	if modID == sqlir.InvalidNode {
		return false
	}

	if starModifiersExcludeName(a, modID, colName) {
		return true
	}

	for ch := a.Nodes[modID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstStarReplaceItem {
			continue
		}

		expr := a.Nodes[ch].FirstChild
		if expr == sqlir.InvalidNode {
			continue
		}

		alias := a.Nodes[expr].NextSibling
		if alias == sqlir.InvalidNode || !strings.EqualFold(identValue(a, alias), colName) {
			continue
		}

		srcCol := directPassthroughColName(a, expr, activeAlias)
		if !strings.EqualFold(srcCol, colName) {
			return true
		}
	}

	return false
}

func dotStarMatchesActiveAlias(a *sqlir.FlatAST, starID uint32, activeAlias string) bool {
	if activeAlias == "" {
		return false
	}

	first := a.Nodes[starID].FirstChild
	if first == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(first) {
	case googlesql.ASTNodeKindAstIdentifier:
		return strings.EqualFold(identValue(a, first), activeAlias)
	case googlesql.ASTNodeKindAstPathExpression:
		parts := unquotePathParts(a.PathParts(first))

		return len(parts) == 1 && strings.EqualFold(parts[0], activeAlias)
	default:
		return false
	}
}

func directPassthroughColName(a *sqlir.FlatAST, exprID uint32, activeAlias string) string {
	if a == nil || exprID == sqlir.InvalidNode {
		return ""
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstIdentifier:
		return identValue(a, exprID)
	case googlesql.ASTNodeKindAstPathExpression:
		parts := unquotePathParts(a.PathParts(exprID))
		switch len(parts) {
		case 1:
			return parts[0]
		case 2:
			if activeAlias != "" && strings.EqualFold(parts[0], activeAlias) {
				return parts[1]
			}
		default:
		}
	default:
	}

	return ""
}

func unquotePathParts(parts []string) []string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.Trim(p, "`"))
	}

	return out
}

func subtreeContainsTrackedIdent(a *sqlir.FlatAST, rootID uint32, state pipeFilterState) bool {
	if a == nil || rootID == sqlir.InvalidNode || len(state.cols) == 0 {
		return false
	}

	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < subEnd; {
		matched, next := stepSubtreeTrackedIdent(a, i, state)
		if matched {
			return true
		}

		i = next
	}

	return false
}

func stepSubtreeTrackedIdent(a *sqlir.FlatAST, i uint32, state pipeFilterState) (matched bool, next uint32) {
	kind := a.Kind(i)
	if isSubqueryBoundaryKind(kind) {
		return false, a.Nodes[i].SubtreeEnd
	}

	switch kind {
	case googlesql.ASTNodeKindAstWithExpression:
		return withExprContainsTrackedIdent(a, i, state), a.Nodes[i].SubtreeEnd

	case googlesql.ASTNodeKindAstLambda:
		return lambdaContainsTrackedIdent(a, i, state), a.Nodes[i].SubtreeEnd

	case googlesql.ASTNodeKindAstPathExpression:
		if pathExprIsTrackedCol(a, i, state) {
			return true, a.Nodes[i].SubtreeEnd
		}

		return false, a.Nodes[i].SubtreeEnd

	default:
		return false, i + 1
	}
}

func pathExprIsTrackedCol(a *sqlir.FlatAST, pathID uint32, state pipeFilterState) bool {
	p := a.Nodes[pathID].Parent
	if p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstFunctionCall && a.Nodes[p].FirstChild == pathID {
		return false
	}

	return matchingTrackedPathCol(unquotePathParts(a.PathParts(pathID)), state) != ""
}

func withExprContainsTrackedIdent(a *sqlir.FlatAST, withID uint32, state pipeFilterState) bool {
	varList := a.Nodes[withID].FirstChild
	if varList == sqlir.InvalidNode {
		return false
	}

	innerState := state.clone()
	if a.Kind(varList) == googlesql.ASTNodeKindAstSelectList {
		for col := a.Nodes[varList].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
			if withExprColMatchesTrackedIdent(a, col, &innerState) {
				return true
			}
		}
	}

	return subtreeContainsTrackedIdent(a, a.Nodes[varList].NextSibling, innerState)
}

func withExprColMatchesTrackedIdent(a *sqlir.FlatAST, col uint32, state *pipeFilterState) bool {
	if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
		return false
	}

	for c := a.Nodes[col].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstAlias && subtreeContainsTrackedIdent(a, c, *state) {
			return true
		}
	}

	if alias := strings.ToLower(extractNodeAlias(a, col)); alias != "" {
		if state.shadowedUnqual == nil {
			state.shadowedUnqual = make(map[string]struct{})
		}
		state.shadowedUnqual[alias] = struct{}{}
	}

	return false
}

func lambdaContainsTrackedIdent(a *sqlir.FlatAST, lambdaID uint32, state pipeFilterState) bool {
	argList := a.Nodes[lambdaID].FirstChild
	if argList == sqlir.InvalidNode {
		return false
	}

	innerState := state.clone()
	subEnd := a.Nodes[argList].SubtreeEnd
	for i := argList; i < subEnd; i++ {
		if a.Kind(i) == googlesql.ASTNodeKindAstIdentifier {
			if name := strings.ToLower(identValue(a, i)); name != "" {
				if innerState.shadowedUnqual == nil {
					innerState.shadowedUnqual = make(map[string]struct{})
				}
				innerState.shadowedUnqual[name] = struct{}{}
			}
		}
	}

	return subtreeContainsTrackedIdent(a, a.Nodes[argList].NextSibling, innerState)
}

func matchingTrackedPathCol(parts []string, state pipeFilterState) string {
	switch len(parts) {
	case 1:
		if _, shadowed := state.shadowedUnqual[strings.ToLower(parts[0])]; shadowed {
			return ""
		}
		if state.hasCol(parts[0]) {
			return parts[0]
		}
	case 2:
		if _, shadowed := state.shadowedUnqual[strings.ToLower(parts[0])]; shadowed {
			return ""
		}
		if state.activeAlias != "" && strings.EqualFold(parts[0], state.activeAlias) && state.hasCol(parts[1]) {
			return parts[1]
		}
	default:
	}

	return ""
}

func isSubqueryBoundaryKind(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstQuery,
		googlesql.ASTNodeKindAstSelect,
		googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstFromQuery,
		googlesql.ASTNodeKindAstSetOperation,
		googlesql.ASTNodeKindAstSubpipeline,
		googlesql.ASTNodeKindAstTableClause,
		googlesql.ASTNodeKindAstAliasedQueryExpression:
		return true
	default:
		return false
	}
}

func whereClauseHasIndependentBound(
	a *sqlir.FlatAST,
	clauseID, targetNode uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) bool {
	if a == nil || clauseID == sqlir.InvalidNode {
		return false
	}

	if targetNode == sqlir.InvalidNode || (targetNode != clauseID && !a.Contains(clauseID, targetNode)) {
		return true
	}

	pred := a.Nodes[clauseID].FirstChild

	return exprHasIndependentConjunct(a, pred, targetNode, isDirectAICall)
}

func exprHasIndependentConjunct(
	a *sqlir.FlatAST,
	exprID, targetNode uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) bool {
	if exprID == sqlir.InvalidNode {
		return false
	}

	if a.Kind(exprID) == googlesql.ASTNodeKindAstAndExpr {
		for c := a.Nodes[exprID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			if exprHasIndependentConjunct(a, c, targetNode, isDirectAICall) {
				return true
			}
		}

		return false
	}

	if exprID == targetNode || a.Contains(exprID, targetNode) {
		return false
	}

	subEnd := a.Nodes[exprID].SubtreeEnd
	for i := exprID; i < subEnd; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstSelect:
			if subqueryBlocksIndependentConjunct(a, i, isDirectAICall) {
				return false
			}
			i = a.Nodes[i].SubtreeEnd

			continue
		default:
		}

		if isDirectAICall != nil && isDirectAICall(a, i) {
			return false
		}
		i++
	}

	return true
}

func subtreeHasDirectAICall(
	a *sqlir.FlatAST,
	rootID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) bool {
	if a == nil || rootID == sqlir.InvalidNode || isDirectAICall == nil {
		return false
	}

	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < subEnd; i++ {
		if isDirectAICall(a, i) {
			return true
		}
	}

	return false
}

type nonAIBoundState struct {
	hasNonAIBound  bool
	hasUnboundedAI bool
}

func subqueryBlocksIndependentConjunct(
	a *sqlir.FlatAST,
	subqID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) bool {
	return subqueryBlocksWithVisited(a, subqID, isDirectAICall, nil)
}

func subqueryBlocksWithVisited(
	a *sqlir.FlatAST,
	subqID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) bool {
	st := subqueryNonAIBoundState(a, subqID, isDirectAICall, visited)
	if st.hasNonAIBound {
		return false
	}

	return st.hasUnboundedAI || subtreeHasDirectAICall(a, subqID, isDirectAICall)
}

func subqueryNonAIBoundState(
	a *sqlir.FlatAST,
	subqID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) nonAIBoundState {
	if a == nil || subqID == sqlir.InvalidNode {
		return nonAIBoundState{}
	}

	switch a.Kind(subqID) {
	case googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstAliasedQueryExpression:
		return subqueryNonAIBoundState(a, a.ChildByKind(subqID, googlesql.ASTNodeKindAstQuery), isDirectAICall, visited)

	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
		return queryContainerNonAIBoundState(a, subqID, isDirectAICall, visited)

	case googlesql.ASTNodeKindAstSelect:
		return selectNonAIBoundState(a, subqID, isDirectAICall, visited)

	case googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(subqID, googlesql.ASTNodeKindAstFromClause)
		if fromNodeIntroducesUnboundedAI(a, subqID, fromID, isDirectAICall, visited) {
			return nonAIBoundState{hasUnboundedAI: true}
		}

		return nonAIBoundState{}

	case googlesql.ASTNodeKindAstTableClause:
		return tableClauseNonAIBoundState(a, subqID, isDirectAICall, visited)

	case googlesql.ASTNodeKindAstPipeWhere:
		if clauseOwnerHasNonAIBound(a, subqID, isDirectAICall) {
			return nonAIBoundState{hasNonAIBound: true}
		}

		return nonAIBoundState{hasUnboundedAI: subtreeHasDirectAICall(a, subqID, isDirectAICall)}

	case googlesql.ASTNodeKindAstSetOperation:
		return setOpBranchesNonAIBoundState(a, subqID, isDirectAICall, visited)

	default:
		return nonAIBoundState{}
	}
}

func selectNonAIBoundState(
	a *sqlir.FlatAST,
	selID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) nonAIBoundState {
	if selectFromIntroducesUnboundedAI(a, selID, isDirectAICall, visited) {
		return nonAIBoundState{hasUnboundedAI: true}
	}

	if clauseOwnerHasNonAIBound(a, selID, isDirectAICall) {
		return nonAIBoundState{hasNonAIBound: true}
	}

	return nonAIBoundState{hasUnboundedAI: subtreeHasDirectAICall(a, selID, isDirectAICall)}
}

func selectFromIntroducesUnboundedAI(
	a *sqlir.FlatAST,
	selID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) bool {
	if fromID := a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause); fromID != sqlir.InvalidNode {
		return fromNodeIntroducesUnboundedAI(a, selID, fromID, isDirectAICall, visited)
	}

	return fromSourcesIntroduceUnboundedAI(a, selID, selectFromSources(a, selID), isDirectAICall, visited)
}

func tableClauseNonAIBoundState(
	a *sqlir.FlatAST,
	tcID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) nonAIBoundState {
	if tableClauseIntroducesUnboundedAI(a, tcID, isDirectAICall, visited) {
		return nonAIBoundState{hasUnboundedAI: true}
	}

	if clauseOwnerHasNonAIBound(a, tcID, isDirectAICall) {
		return nonAIBoundState{hasNonAIBound: true}
	}

	return nonAIBoundState{hasUnboundedAI: subtreeHasDirectAICall(a, tcID, isDirectAICall)}
}

func tableClauseIntroducesUnboundedAI(
	a *sqlir.FlatAST,
	tcID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) bool {
	if pathID := a.ChildByKind(tcID, googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
		parts := a.PathParts(pathID)
		if len(parts) == 1 {
			if cte, ok := a.Scope().LookupCTE(parts[0], tcID); ok && cte.QueryNode != sqlir.InvalidNode {
				return cteIntroducesUnboundedAI(a, cte.QueryNode, isDirectAICall, visited)
			}
		}

		return false
	}

	if tvfID := a.ChildByKind(tcID, googlesql.ASTNodeKindAstTvf); tvfID != sqlir.InvalidNode {
		return subtreeHasDirectAICall(a, tvfID, isDirectAICall)
	}

	return false
}

func fromNodeIntroducesUnboundedAI(
	a *sqlir.FlatAST,
	scopeID, fromOrJoinID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) bool {
	if fromOrJoinID == sqlir.InvalidNode {
		return false
	}

	return fromSourcesIntroduceUnboundedAI(a, scopeID, collectFromSources(a, fromOrJoinID), isDirectAICall, visited) ||
		joinOnClausesHaveUnboundedAI(a, fromOrJoinID, isDirectAICall, visited)
}

func joinOnClausesHaveUnboundedAI(
	a *sqlir.FlatAST,
	rootID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) bool {
	if a == nil || rootID == sqlir.InvalidNode || isDirectAICall == nil || !a.HasKind(googlesql.ASTNodeKindAstOnClause) {
		return false
	}

	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID + 1; i < subEnd; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstOnClause:
			if exprContainsUnboundedAI(a, a.Nodes[i].FirstChild, isDirectAICall, visited) {
				return true
			}
			i = a.Nodes[i].SubtreeEnd

		case googlesql.ASTNodeKindAstTablePathExpression,
			googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
			googlesql.ASTNodeKindAstUnnestExpression,
			googlesql.ASTNodeKindAstGraphTableQuery,
			googlesql.ASTNodeKindAstTvf,
			googlesql.ASTNodeKindAstUsingClause,
			googlesql.ASTNodeKindAstQuery:
			i = a.Nodes[i].SubtreeEnd

		default:
			i++
		}
	}

	return false
}

func exprContainsUnboundedAI(
	a *sqlir.FlatAST,
	exprID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) bool {
	if a == nil || exprID == sqlir.InvalidNode || isDirectAICall == nil {
		return false
	}

	subEnd := a.Nodes[exprID].SubtreeEnd
	for i := exprID; i < subEnd; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstSelect:
			if subqueryBlocksWithVisited(a, i, isDirectAICall, visited) {
				return true
			}
			i = a.Nodes[i].SubtreeEnd

		default:
			if isDirectAICall(a, i) {
				return true
			}
			i++
		}
	}

	return false
}

func fromSourcesIntroduceUnboundedAI(
	a *sqlir.FlatAST,
	scopeID uint32,
	sources []fromSourceInfo,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) bool {
	for _, src := range sources {
		if fromSourceIntroducesUnboundedAI(a, scopeID, src, isDirectAICall, visited) {
			return true
		}
	}

	return false
}

func fromSourceIntroducesUnboundedAI(
	a *sqlir.FlatAST,
	scopeID uint32,
	src fromSourceInfo,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) bool {
	switch src.kind {
	case fromSourceSubquery:
		qID := a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstQuery)
		st := subqueryNonAIBoundState(a, qID, isDirectAICall, visited)

		return st.hasUnboundedAI && !st.hasNonAIBound

	case fromSourceUnnest, fromSourceTVF, fromSourceGraph:
		return subtreeHasDirectAICall(a, src.nodeID, isDirectAICall)

	case fromSourceTable:
		if len(src.parts) != 1 {
			return false
		}
		cte, ok := a.Scope().LookupCTE(src.parts[0], scopeID)

		return ok && cte.QueryNode != sqlir.InvalidNode && cteIntroducesUnboundedAI(a, cte.QueryNode, isDirectAICall, visited)

	default:
		return false
	}
}

func cteIntroducesUnboundedAI(
	a *sqlir.FlatAST,
	queryID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) bool {
	if visited == nil {
		visited = make(map[uint32]bool)
	}
	if visited[queryID] {
		return false
	}
	visited[queryID] = true
	defer delete(visited, queryID)

	st := subqueryNonAIBoundState(a, queryID, isDirectAICall, visited)

	return st.hasUnboundedAI && !st.hasNonAIBound
}

func queryContainerNonAIBoundState(
	a *sqlir.FlatAST,
	containerID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) nonAIBoundState {
	var st nonAIBoundState
	for c := a.Nodes[containerID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		st = stepContainerNonAIBoundState(a, c, st, isDirectAICall, visited)
	}

	return st
}

func stepContainerNonAIBoundState(
	a *sqlir.FlatAST,
	c uint32,
	st nonAIBoundState,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) nonAIBoundState {
	ck := a.Kind(c)
	switch {
	case isQueryExprKind(ck), ck == googlesql.ASTNodeKindAstSubpipeline:
		return subqueryNonAIBoundState(a, c, isDirectAICall, visited)
	case ck == googlesql.ASTNodeKindAstPipeWhere:
		if !st.hasUnboundedAI && clauseOwnerHasNonAIBound(a, c, isDirectAICall) {
			st.hasNonAIBound = true
		} else if !st.hasNonAIBound && subtreeHasDirectAICall(a, c, isDirectAICall) {
			st.hasUnboundedAI = true
		}
	case ck == googlesql.ASTNodeKindAstPipeJoin:
		joinID := a.ChildByKind(c, googlesql.ASTNodeKindAstJoin)
		if fromNodeIntroducesUnboundedAI(a, c, joinID, isDirectAICall, visited) {
			return nonAIBoundState{hasUnboundedAI: true}
		}
	case ck == googlesql.ASTNodeKindAstPipeSetOperation || ck == googlesql.ASTNodeKindAstPipeRecursiveUnion:
		if pipeSetOpBranchesHaveUnboundedAI(a, c, isDirectAICall, visited) {
			return nonAIBoundState{hasUnboundedAI: true}
		}
	case ck == googlesql.ASTNodeKindAstPipeIf:
		return pipeIfNonAIBoundState(a, c, st, isDirectAICall, visited)
	case isPipeStageKind(ck):
		if !st.hasNonAIBound && subtreeHasDirectAICall(a, c, isDirectAICall) {
			st.hasUnboundedAI = true
		}
	}

	return st
}

func pipeIfNonAIBoundState(
	a *sqlir.FlatAST,
	pipeIfID uint32,
	st nonAIBoundState,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) nonAIBoundState {
	if st.hasUnboundedAI {
		return st
	}

	hasBranch := false
	hasElse := false
	allBounded := true
	anyUnboundedAI := false

	for ch := a.Nodes[pipeIfID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		subID, isBranch, isElse, condHasAI := pipeIfChildSubpipeline(a, ch, isDirectAICall)
		if condHasAI {
			return nonAIBoundState{hasUnboundedAI: true}
		}
		if !isBranch {
			continue
		}

		hasBranch = true
		hasElse = hasElse || isElse
		bst := subqueryNonAIBoundState(a, subID, isDirectAICall, visited)
		if !bst.hasNonAIBound {
			allBounded = false
		}
		if bst.hasUnboundedAI && !bst.hasNonAIBound {
			anyUnboundedAI = true
		}
	}

	if anyUnboundedAI {
		return nonAIBoundState{hasUnboundedAI: true}
	}

	if st.hasNonAIBound || (hasBranch && hasElse && allBounded) {
		return nonAIBoundState{hasNonAIBound: true}
	}

	return nonAIBoundState{}
}

func pipeIfChildSubpipeline(
	a *sqlir.FlatAST,
	ch uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) (subID uint32, isBranch, isElse, condHasAI bool) {
	switch a.Kind(ch) {
	case googlesql.ASTNodeKindAstPipeIfCase:
		if pipeIfCaseCondHasAICall(a, ch, isDirectAICall) {
			return sqlir.InvalidNode, false, false, true
		}

		sub := a.ChildByKind(ch, googlesql.ASTNodeKindAstSubpipeline)

		return sub, sub != sqlir.InvalidNode, false, false
	case googlesql.ASTNodeKindAstSubpipeline:
		return ch, true, true, false
	default:
		return sqlir.InvalidNode, false, false, false
	}
}

func pipeIfCaseCondHasAICall(
	a *sqlir.FlatAST,
	ifCaseID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) bool {
	for ch := a.Nodes[ifCaseID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstSubpipeline && subtreeHasDirectAICall(a, ch, isDirectAICall) {
			return true
		}
	}

	return false
}

func pipeSetOpBranchesHaveUnboundedAI(
	a *sqlir.FlatAST,
	setOpID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) bool {
	for c := a.Nodes[setOpID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		ck := a.Kind(c)
		if !isQueryExprKind(ck) && ck != googlesql.ASTNodeKindAstSubpipeline {
			continue
		}
		st := subqueryNonAIBoundState(a, c, isDirectAICall, visited)
		if st.hasUnboundedAI && !st.hasNonAIBound {
			return true
		}
	}

	return false
}

func clauseOwnerHasNonAIBound(
	a *sqlir.FlatAST,
	nodeID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
) bool {
	if whereID := a.ChildByKind(nodeID, googlesql.ASTNodeKindAstWhereClause); whereID != sqlir.InvalidNode {
		if whereClauseHasIndependentBound(a, whereID, whereID, isDirectAICall) {
			return true
		}
	}
	if qualID := a.ChildByKind(nodeID, googlesql.ASTNodeKindAstQualify); qualID != sqlir.InvalidNode {
		if whereClauseHasIndependentBound(a, qualID, qualID, isDirectAICall) {
			return true
		}
	}

	return false
}

func setOpBranchesNonAIBoundState(
	a *sqlir.FlatAST,
	setOpID uint32,
	isDirectAICall func(*sqlir.FlatAST, uint32) bool,
	visited map[uint32]bool,
) nonAIBoundState {
	hasBranch := false
	allBounded := true
	anyUnboundedAI := false
	for c := a.Nodes[setOpID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstSetOperationMetadataList, googlesql.ASTNodeKindAstHint:
			continue
		default:
		}
		hasBranch = true
		bst := subqueryNonAIBoundState(a, c, isDirectAICall, visited)
		if !bst.hasNonAIBound {
			allBounded = false
		}
		if bst.hasUnboundedAI && !bst.hasNonAIBound {
			anyUnboundedAI = true
		}
	}

	if hasBranch && allBounded {
		return nonAIBoundState{hasNonAIBound: true}
	}

	return nonAIBoundState{hasUnboundedAI: anyUnboundedAI}
}

func queryIsBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, queryID uint32, visited map[uint32]bool) bool {
	if a == nil || queryID == sqlir.InvalidNode {
		return false
	}

	if visited == nil {
		visited = make(map[uint32]bool)
	}
	if visited[queryID] {
		return false
	}
	visited[queryID] = true
	defer delete(visited, queryID)

	return pipelineStateIsBounded(a, scriptTemps, queryID, sqlir.InvalidNode, sqlir.InvalidNode, visited)
}

func queryExprIsBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, exprID uint32, visited map[uint32]bool) bool {
	if a == nil || exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstQuery:
		return queryIsBounded(a, scriptTemps, exprID, visited)
	case googlesql.ASTNodeKindAstSelect:
		bounded, _ := selectIsBoundedForTarget(a, scriptTemps, exprID, sqlir.InvalidNode, visited)
		return bounded
	case googlesql.ASTNodeKindAstFromQuery:
		return fromQueryIsBounded(a, scriptTemps, exprID, visited)
	case googlesql.ASTNodeKindAstTableClause:
		return tableClauseIsBoundedForTarget(a, scriptTemps, exprID, sqlir.InvalidNode, visited)
	case googlesql.ASTNodeKindAstSetOperation:
		return setOperationIsBounded(a, scriptTemps, exprID, visited)
	case googlesql.ASTNodeKindAstAliasedQueryExpression:
		qID := a.ChildByKind(exprID, googlesql.ASTNodeKindAstQuery)
		return queryIsBounded(a, scriptTemps, qID, visited)
	default:
		return false
	}
}

func isQueryExprKind(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstQuery,
		googlesql.ASTNodeKindAstSelect,
		googlesql.ASTNodeKindAstFromQuery,
		googlesql.ASTNodeKindAstTableClause,
		googlesql.ASTNodeKindAstSetOperation,
		googlesql.ASTNodeKindAstAliasedQueryExpression,
		googlesql.ASTNodeKindAstGqlQuery,
		googlesql.ASTNodeKindAstGqlGraphPatternQuery,
		googlesql.ASTNodeKindAstGqlLinearOpsQuery:
		return true
	default:
		return false
	}
}

func setOperationIsBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, setOpID uint32, visited map[uint32]bool) bool {
	hasInput := false
	for c := a.Nodes[setOpID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstSetOperationMetadataList, googlesql.ASTNodeKindAstHint:
			continue
		default:
		}

		hasInput = true
		if !queryExprIsBounded(a, scriptTemps, c, visited) {
			return false
		}
	}

	return hasInput
}

func fromQueryIsBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, fqID uint32, visited map[uint32]bool) bool {
	fromID := a.ChildByKind(fqID, googlesql.ASTNodeKindAstFromClause)
	if fromID == sqlir.InvalidNode {
		return true
	}

	return fromSourcesAreBounded(a, scriptTemps, fqID, collectFromSources(a, fromID), visited)
}

func tableClauseIsBoundedForTarget(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	tcID, targetNode uint32,
	visited map[uint32]bool,
) bool {
	if a == nil || tcID == sqlir.InvalidNode {
		return false
	}

	whereID := a.ChildByKind(tcID, googlesql.ASTNodeKindAstWhereClause)
	if whereClauseHasIndependentBound(a, whereID, targetNode, isTargetAIScalarNode) {
		return true
	}

	pathID := a.ChildByKind(tcID, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return false
	}

	parts := a.PathParts(pathID)
	if isTempTableRef(a, scriptTemps, parts) {
		return true
	}

	if len(parts) == 1 {
		if cte, ok := a.Scope().LookupCTE(parts[0], tcID); ok && cte.QueryNode != sqlir.InvalidNode {
			return queryIsBounded(a, scriptTemps, cte.QueryNode, visited)
		}
	}

	return false
}

func selectIsBoundedForTarget(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	selID, targetNode uint32,
	visited map[uint32]bool,
) (locallyBounded, hasSources bool) {
	if a == nil || selID == sqlir.InvalidNode {
		return false, false
	}

	if parent := a.Nodes[selID].Parent; parent != sqlir.InvalidNode && isPipeStageNode(a, parent) {
		return pipeStageIsBoundedForTarget(a, scriptTemps, parent, targetNode, visited), true
	}

	sources := selectFromSources(a, selID)
	if len(sources) == 0 {
		return true, false
	}

	if fromSourcesAreBounded(a, scriptTemps, selID, sources, visited) || enclosingQueryHasDirectLimit(a, selID) {
		return true, true
	}

	whereID := a.ChildByKind(selID, googlesql.ASTNodeKindAstWhereClause)
	if whereClauseHasIndependentBound(a, whereID, targetNode, isTargetAIScalarNode) {
		return true, true
	}

	inWhere := whereID != sqlir.InvalidNode && targetNode != sqlir.InvalidNode && (targetNode == whereID || a.Contains(whereID, targetNode))
	if !inWhere {
		qualID := a.ChildByKind(selID, googlesql.ASTNodeKindAstQualify)
		if whereClauseHasIndependentBound(a, qualID, targetNode, isTargetAIScalarNode) {
			return true, true
		}
	}

	return false, true
}

func enclosingQueryHasDirectLimit(a *sqlir.FlatAST, exprID uint32) bool {
	cur := exprID
	for cur != sqlir.InvalidNode {
		parent := a.Nodes[cur].Parent
		if parent == sqlir.InvalidNode || a.Kind(parent) != googlesql.ASTNodeKindAstQuery {
			return false
		}

		if a.ChildByKind(parent, googlesql.ASTNodeKindAstLimitOffset) != sqlir.InvalidNode ||
			immediatePipeLimitFollows(a, parent, cur) {
			return true
		}

		if queryHasPipeOperator(a, parent) {
			return false
		}

		cur = parent
	}

	return false
}

func immediatePipeLimitFollows(a *sqlir.FlatAST, queryID, exprID uint32) bool {
	if a == nil || queryID == sqlir.InvalidNode || exprID == sqlir.InvalidNode {
		return false
	}

	for sib := a.Nodes[exprID].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
		sk := a.Kind(sib)
		switch sk {
		case googlesql.ASTNodeKindAstOrderBy, googlesql.ASTNodeKindAstLockMode:
			continue
		case googlesql.ASTNodeKindAstLimitOffset, googlesql.ASTNodeKindAstPipeLimitOffset:
			return true
		default:
			if isPipeStageKind(sk) || sk == googlesql.ASTNodeKindAstSubpipeline {
				return false
			}
		}
	}

	return false
}

func queryHasPipeOperator(a *sqlir.FlatAST, queryID uint32) bool {
	for c := a.Nodes[queryID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		ck := a.Kind(c)
		if isPipeStageKind(ck) || ck == googlesql.ASTNodeKindAstSubpipeline {
			return true
		}
	}

	return false
}

var pipeStageKindMask = func() [8]uint64 {
	var mask [8]uint64
	for k := googlesql.ASTNodeKind(0); int(k) < sqlir.NumASTNodeKinds; k++ {
		if strings.HasPrefix(k.String(), "ASTNodeKindAstPipe") {
			sqlir.SetKindMask(&mask, k)
		}
	}

	return mask
}()

func isPipeStageKind(k googlesql.ASTNodeKind) bool {
	if k < 0 || int(k) >= sqlir.NumASTNodeKinds {
		return false
	}

	uk := uint32(k)

	return pipeStageKindMask[uk>>6]&(uint64(1)<<(uk&63)) != 0
}

func isPipeStageNode(a *sqlir.FlatAST, id uint32) bool {
	if a == nil || id == sqlir.InvalidNode {
		return false
	}

	parent := a.Nodes[id].Parent
	if parent == sqlir.InvalidNode {
		return false
	}

	pk := a.Kind(parent)
	if pk != googlesql.ASTNodeKindAstQuery && pk != googlesql.ASTNodeKindAstSubpipeline {
		return false
	}

	return isPipeStageKind(a.Kind(id))
}

func pipeStageIsBoundedForTarget(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	stageID, targetNode uint32,
	visited map[uint32]bool,
) bool {
	if a == nil || stageID == sqlir.InvalidNode {
		return false
	}

	container := a.Nodes[stageID].Parent
	if container == sqlir.InvalidNode {
		return false
	}

	return pipelineStateIsBounded(a, scriptTemps, container, stageID, targetNode, visited)
}

func pipelineStateIsBounded(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	containerID, stopBeforeStageID, targetInStopStage uint32,
	visited map[uint32]bool,
) bool {
	if a == nil || containerID == sqlir.InvalidNode {
		return false
	}

	bounded := false
	if a.Kind(containerID) == googlesql.ASTNodeKindAstSubpipeline {
		bounded = subpipelineInitialBounded(a, scriptTemps, containerID, visited)
	}

	for c := a.Nodes[containerID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if c == stopBeforeStageID {
			return stageEntryBoundedness(a, scriptTemps, c, targetInStopStage, bounded, visited)
		}

		ck := a.Kind(c)
		switch {
		case ck == googlesql.ASTNodeKindAstLimitOffset:
			bounded = true
		case isQueryExprKind(ck):
			bounded = queryExprIsBounded(a, scriptTemps, c, visited)
		case isPipeStageKind(ck):
			bounded = stepPipeBoundedness(a, scriptTemps, c, bounded, visited)
		case ck == googlesql.ASTNodeKindAstSubpipeline && stopBeforeStageID == sqlir.InvalidNode:
			bounded = pipelineStateIsBounded(a, scriptTemps, c, sqlir.InvalidNode, sqlir.InvalidNode, visited)
		}
	}

	return bounded
}

func subpipelineInitialBounded(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	subID uint32,
	visited map[uint32]bool,
) bool {
	cp := a.Nodes[subID].Parent
	if cp == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(cp) {
	case googlesql.ASTNodeKindAstPipeFork,
		googlesql.ASTNodeKindAstPipeTee,
		googlesql.ASTNodeKindAstPipeIf,
		googlesql.ASTNodeKindAstPipeLog,
		googlesql.ASTNodeKindAstPipeRecursiveUnion:
		return pipeStageIsBoundedForTarget(a, scriptTemps, cp, sqlir.InvalidNode, visited)
	case googlesql.ASTNodeKindAstPipeIfCase:
		ifNode := a.Nodes[cp].Parent
		return pipeStageIsBoundedForTarget(a, scriptTemps, ifNode, sqlir.InvalidNode, visited)
	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
		return pipeStageIsBoundedForTarget(a, scriptTemps, subID, sqlir.InvalidNode, visited)
	default:
		return false
	}
}

func stageEntryBoundedness(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	stageID, targetInStopStage uint32,
	prevBounded bool,
	visited map[uint32]bool,
) bool {
	switch a.Kind(stageID) {
	case googlesql.ASTNodeKindAstPipeWhere:
		if prevBounded {
			return true
		}
		whereID := a.ChildByKind(stageID, googlesql.ASTNodeKindAstWhereClause)

		return whereClauseHasIndependentBound(a, whereID, targetInStopStage, isTargetAIScalarNode)

	case googlesql.ASTNodeKindAstPipeJoin:
		return prevBounded && joinNodeRHSIsBounded(a, scriptTemps, a.ChildByKind(stageID, googlesql.ASTNodeKindAstJoin), visited)

	case googlesql.ASTNodeKindAstPipeSetOperation:
		return prevBounded && pipeSetOpInputsAreBounded(a, scriptTemps, stageID, visited)

	case googlesql.ASTNodeKindAstPipeRecursiveUnion:
		return prevBounded && pipeRecursiveUnionInputsAreBounded(a, scriptTemps, stageID, prevBounded, visited)

	default:
		return prevBounded
	}
}

func stepPipeBoundedness(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	stageID uint32,
	prevBounded bool,
	visited map[uint32]bool,
) bool {
	switch a.Kind(stageID) {
	case googlesql.ASTNodeKindAstPipeWhere, googlesql.ASTNodeKindAstPipeLimitOffset:
		return true
	case googlesql.ASTNodeKindAstPipeJoin:
		return prevBounded && joinNodeRHSIsBounded(a, scriptTemps, a.ChildByKind(stageID, googlesql.ASTNodeKindAstJoin), visited)
	case googlesql.ASTNodeKindAstPipeSetOperation:
		return prevBounded && pipeSetOpInputsAreBounded(a, scriptTemps, stageID, visited)
	case googlesql.ASTNodeKindAstPipeRecursiveUnion:
		return prevBounded && pipeRecursiveUnionInputsAreBounded(a, scriptTemps, stageID, prevBounded, visited)
	case googlesql.ASTNodeKindAstPipeIf:
		return stepPipeIfBoundedness(a, scriptTemps, stageID, prevBounded, visited)
	default:
		return prevBounded
	}
}

func stepPipeIfBoundedness(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	pipeIfID uint32,
	prevBounded bool,
	visited map[uint32]bool,
) bool {
	hasBranch := false
	hasElse := false

	for ch := a.Nodes[pipeIfID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstPipeIfCase:
			subID := a.ChildByKind(ch, googlesql.ASTNodeKindAstSubpipeline)
			if subID == sqlir.InvalidNode {
				continue
			}

			hasBranch = true
			if !stepSubpipelineBoundedness(a, scriptTemps, subID, prevBounded, visited) {
				return false
			}
		case googlesql.ASTNodeKindAstSubpipeline:
			hasElse = true
			hasBranch = true
			if !stepSubpipelineBoundedness(a, scriptTemps, ch, prevBounded, visited) {
				return false
			}
		default:
		}
	}

	if !hasBranch {
		return prevBounded
	}

	return hasElse || prevBounded
}

func stepSubpipelineBoundedness(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	subID uint32,
	bounded bool,
	visited map[uint32]bool,
) bool {
	for c := a.Nodes[subID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		ck := a.Kind(c)
		switch {
		case ck == googlesql.ASTNodeKindAstLimitOffset:
			bounded = true
		case isQueryExprKind(ck):
			bounded = queryExprIsBounded(a, scriptTemps, c, visited)
		case isPipeStageKind(ck):
			bounded = stepPipeBoundedness(a, scriptTemps, c, bounded, visited)
		case ck == googlesql.ASTNodeKindAstSubpipeline:
			bounded = stepSubpipelineBoundedness(a, scriptTemps, c, bounded, visited)
		}
	}

	return bounded
}

func joinNodeRHSIsBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, joinID uint32, visited map[uint32]bool) bool {
	if joinID == sqlir.InvalidNode {
		return false
	}

	sources := collectFromSources(a, joinID)

	return len(sources) > 0 && fromSourcesAreBounded(a, scriptTemps, joinID, sources, visited)
}

func pipeSetOpInputsAreBounded(a *sqlir.FlatAST, scriptTemps map[string]struct{}, setOpID uint32, visited map[uint32]bool) bool {
	for c := a.Nodes[setOpID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if isQueryExprKind(a.Kind(c)) && !queryExprIsBounded(a, scriptTemps, c, visited) {
			return false
		}
	}

	return true
}

func pipeRecursiveUnionInputsAreBounded(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	recID uint32,
	prevBounded bool,
	visited map[uint32]bool,
) bool {
	for c := a.Nodes[recID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		ck := a.Kind(c)
		switch {
		case isQueryExprKind(ck):
			if !queryExprIsBounded(a, scriptTemps, c, visited) {
				return false
			}
		case ck == googlesql.ASTNodeKindAstSubpipeline:
			if !stepSubpipelineBoundedness(a, scriptTemps, c, prevBounded, visited) {
				return false
			}
		}
	}

	return true
}

func fromSourcesAreBounded(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	scopeID uint32,
	sources []fromSourceInfo,
	visited map[uint32]bool,
) bool {
	for _, src := range sources {
		if !fromSourceIsBounded(a, scriptTemps, scopeID, src, visited) {
			return false
		}
	}

	return true
}

func fromSourceIsBounded(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	scopeID uint32,
	src fromSourceInfo,
	visited map[uint32]bool,
) bool {
	switch src.kind {
	case fromSourceUnnest:
		return true
	case fromSourceSubquery:
		return queryIsBounded(a, scriptTemps, a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstQuery), visited)
	case fromSourceTable:
		if isTempTableRef(a, scriptTemps, src.parts) {
			return true
		}

		if len(src.parts) != 1 {
			return false
		}

		cte, ok := a.Scope().LookupCTE(src.parts[0], scopeID)

		return ok && cte.QueryNode != sqlir.InvalidNode && queryIsBounded(a, scriptTemps, cte.QueryNode, visited)
	default:
		return false
	}
}

func enclosingSubqueryWrapper(a *sqlir.FlatAST, startID uint32) (wrapperID, queryID uint32, ok bool) {
	if a == nil || startID == sqlir.InvalidNode {
		return 0, 0, false
	}

	prev := startID
	for cur := a.Nodes[startID].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstExpressionSubquery:
			qID := a.ChildByKind(cur, googlesql.ASTNodeKindAstQuery)
			if qID == sqlir.InvalidNode {
				return 0, 0, false
			}

			return cur, qID, true

		case googlesql.ASTNodeKindAstInExpression, googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
			qID := a.ChildByKind(cur, googlesql.ASTNodeKindAstQuery)
			if qID != sqlir.InvalidNode && (prev == qID || a.Contains(qID, prev)) {
				return cur, qID, true
			}

		case googlesql.ASTNodeKindAstTableSubquery:
			qID := a.ChildByKind(cur, googlesql.ASTNodeKindAstQuery)
			if qID != sqlir.InvalidNode && subqueryIsCorrelatedAST(a, qID) && hasEnclosingSubqueryWrapper(a, cur) {
				return cur, qID, true
			}

			return 0, 0, false

		case googlesql.ASTNodeKindAstWithClauseEntry,
			googlesql.ASTNodeKindAstAliasedQuery,
			googlesql.ASTNodeKindAstQueryStatement,
			googlesql.ASTNodeKindAstSubpipelineStatement:
			return 0, 0, false

		default:
		}
		prev = cur
	}

	return 0, 0, false
}

func hasEnclosingSubqueryWrapper(a *sqlir.FlatAST, startID uint32) bool {
	if a == nil || startID == sqlir.InvalidNode {
		return false
	}

	prev := startID
	for cur := a.Nodes[startID].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstExpressionSubquery:
			return a.ChildByKind(cur, googlesql.ASTNodeKindAstQuery) != sqlir.InvalidNode

		case googlesql.ASTNodeKindAstInExpression, googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
			qID := a.ChildByKind(cur, googlesql.ASTNodeKindAstQuery)
			if qID != sqlir.InvalidNode && (prev == qID || a.Contains(qID, prev)) {
				return true
			}

		case googlesql.ASTNodeKindAstWithClauseEntry,
			googlesql.ASTNodeKindAstAliasedQuery,
			googlesql.ASTNodeKindAstQueryStatement,
			googlesql.ASTNodeKindAstSubpipelineStatement:
			return false

		default:
		}
		prev = cur
	}

	return false
}

// Known Limitations / Deferred 20/80 Follow-Ups (AST scoping & BQM002/BQP004 helpers):
//   - Pipe `TEE` / `FORK` side-effect subpipelines, `|> IF` branch unions, and
//     `|> RECURSIVE UNION` / `WITH RECURSIVE ... WITH DEPTH` corner cases use
//     conservative AST fallbacks rather than full pipe dataflow simulation.
//   - Postfix schema modifier output aliases (`PIVOT(...) AS p`,
//     `UNPIVOT(...) AS p`, `MATCH_RECOGNIZE(...) AS p` followed by `p.*`),
//     raw, triple-quoted, and empty-string `PIVOT` literals (`r'...'`,
//     `p__empty_string_value`), and pipe `|> SELECT AS VALUE ... |> AS d`
//     scalar-table propagation remain deferred follow-ups.
//   - Exotic `UNNEST` element expressions (`ARRAY(SELECT AS STRUCT ...)`,
//     `CAST(... AS ARRAY<STRUCT<...>>)`, `IF(..., STRUCT(...), STRUCT(...))`)
//     and `FlatResolved` `ARRAY<STRUCT>` disambiguation for unqualified `UNNEST`
//     aliases, along with obscure pipe/analytic/`STRUCT` shadowing combinations,
//     are accepted as conservative 20/80 scope boundaries for future refinement.
func subqueryIsCorrelatedAST(a *sqlir.FlatAST, qID uint32) bool {
	if a == nil || qID == sqlir.InvalidNode {
		return false
	}

	subEnd := a.Nodes[qID].SubtreeEnd
	for _, ref := range a.Scope().ColumnRefs(sqlir.InvalidNode) {
		if ref.Node <= qID || ref.Node >= subEnd {
			continue
		}

		if isCorrelatedColumnRef(a, qID, ref) {
			return true
		}
	}

	return false
}

func isCorrelatedColumnRef(a *sqlir.FlatAST, qID uint32, ref sqlir.ColRefEntry) bool {
	if len(ref.Parts) == 0 {
		return false
	}

	parent := a.Nodes[ref.Node].Parent
	if parent != sqlir.InvalidNode &&
		(a.Kind(parent) == googlesql.ASTNodeKindAstFunctionCall || a.Kind(parent) == googlesql.ASTNodeKindAstTvf) &&
		a.Nodes[parent].FirstChild == ref.Node {
		return false
	}

	isQual := ref.IsQualified || (parent != sqlir.InvalidNode &&
		a.Kind(parent) == googlesql.ASTNodeKindAstDotIdentifier &&
		a.Nodes[parent].FirstChild == ref.Node)

	name := ref.Parts[0]
	if isBoundByLambdaOrWithInSubtree(a, ref.Node, qID, name) {
		return false
	}

	if hasLocalSelectAliasInSubtree(a, qID, ref.Node, name) {
		return false
	}

	if !isQual {
		if _, ok := a.Scope().LookupDeclaredVar(name, ref.Node); ok {
			return false
		}

		if qualBoundInQuerySubtree(a, qID, ref.Node, name) {
			return false
		}

		return !hasInnerBindingForRef(a, qID, ref.Node, name, false)
	}

	if qualBoundInQuerySubtree(a, qID, ref.Node, name) {
		return false
	}

	if hasInnerBindingForRef(a, qID, ref.Node, name, true) {
		return false
	}

	return outerScopeHasTableAlias(a, qID, name) || !hasInnerBindingForRef(a, qID, ref.Node, name, false)
}

func isBoundByLambdaOrWithInSubtree(a *sqlir.FlatAST, refNode, stopAnc uint32, name string) bool {
	lower := strings.ToLower(name)
	for cur := a.Nodes[refNode].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstLambda:
			argList := a.Nodes[cur].FirstChild
			if argList != sqlir.InvalidNode && argList != refNode && !a.Contains(argList, refNode) {
				if subtreeHasIdent(a, argList, lower) {
					return true
				}
			}
		case googlesql.ASTNodeKindAstWithExpression:
			if withExprBindsBeforeRef(a, cur, refNode, lower) {
				return true
			}
		default:
		}
		if cur == stopAnc {
			break
		}
	}

	return false
}

func subtreeHasIdent(a *sqlir.FlatAST, rootID uint32, lowerName string) bool {
	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < subEnd; i++ {
		if a.Kind(i) == googlesql.ASTNodeKindAstIdentifier && strings.EqualFold(identValue(a, i), lowerName) {
			return true
		}
	}

	return false
}

func withExprBindsBeforeRef(a *sqlir.FlatAST, withID, refNode uint32, lowerName string) bool {
	varList := a.Nodes[withID].FirstChild
	if varList == sqlir.InvalidNode {
		return false
	}

	for entry := a.Nodes[varList].FirstChild; entry != sqlir.InvalidNode; entry = a.Nodes[entry].NextSibling {
		if entry >= refNode || a.Contains(entry, refNode) {
			break
		}
		if strings.EqualFold(extractNodeAlias(a, entry), lowerName) {
			return true
		}
	}

	return false
}

func hasLocalSelectAliasInSubtree(a *sqlir.FlatAST, qID, refNode uint32, name string) bool {
	lower := strings.ToLower(name)
	inConsumer := false
	for cur := a.Nodes[refNode].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		ck := a.Kind(cur)
		switch {
		case isLocalAliasConsumerKind(ck):
			inConsumer = true
		case ck == googlesql.ASTNodeKindAstSelect:
			if inConsumer && selectAliasesContainBefore(a, a.Scope().SelectAliases(cur), refNode, lower) {
				return true
			}
			inConsumer = false
		case ck == googlesql.ASTNodeKindAstQuery:
			if inConsumer && querySelectAliasesContainBefore(a, cur, refNode, lower) {
				return true
			}
			inConsumer = false
		case isLocalAliasBoundaryKind(ck):
			inConsumer = false
		}
		if cur == qID {
			break
		}
	}

	return false
}

func isLocalAliasConsumerKind(ck googlesql.ASTNodeKind) bool {
	switch ck {
	case googlesql.ASTNodeKindAstGroupBy,
		googlesql.ASTNodeKindAstHaving,
		googlesql.ASTNodeKindAstQualify,
		googlesql.ASTNodeKindAstOrderBy:
		return true
	default:
		return false
	}
}

func isLocalAliasBoundaryKind(ck googlesql.ASTNodeKind) bool {
	if isPipeStageKind(ck) {
		return true
	}

	switch ck {
	case googlesql.ASTNodeKindAstSelectList,
		googlesql.ASTNodeKindAstWindowSpecification,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstInExpression,
		googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
		return true
	default:
		return false
	}
}

func querySelectAliasesContainBefore(a *sqlir.FlatAST, queryID, refNode uint32, lowerName string) bool {
	selID := a.ChildByKind(queryID, googlesql.ASTNodeKindAstSelect)

	return selID != sqlir.InvalidNode && selectAliasesContainBefore(a, a.Scope().SelectAliases(selID), refNode, lowerName)
}

func selectAliasesContainBefore(a *sqlir.FlatAST, aliases []sqlir.SelectAliasEntry, refNode uint32, lowerName string) bool {
	for _, sa := range aliases {
		if sa.LowerAlias == lowerName && sa.ColumnNode < refNode && !a.Contains(sa.ColumnNode, refNode) {
			return true
		}
	}

	return false
}

type colBindingQuery struct {
	visited        map[uint32]bool
	strictExplicit bool
}

func (q *colBindingQuery) opaqueDefault() bool {
	return q == nil || !q.strictExplicit
}

func hasInnerBindingForRef(a *sqlir.FlatAST, qID, refNode uint32, name string, strictExplicit bool) bool {
	q := &colBindingQuery{
		visited:        make(map[uint32]bool),
		strictExplicit: strictExplicit,
	}
	skippingTableSubquery := false
	effectiveRef := refNode
	prev := sqlir.InvalidNode

	for cur := refNode; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstTablePathExpression,
			googlesql.ASTNodeKindAstTvf:
			if !skippingTableSubquery && postfixOperatorInputBindsColumn(a, cur, prev, name, q) {
				return true
			}
			if a.Kind(cur) == googlesql.ASTNodeKindAstTableSubquery {
				skippingTableSubquery = true
			}
		case googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstInExpression,
			googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
			if skippingTableSubquery && isExprSubqueryQueryChild(a, cur, prev) {
				skippingTableSubquery = false
				effectiveRef = cur
			}
		default:
			if !skippingTableSubquery && nodeBindsColumnForRef(a, cur, effectiveRef, name, q) {
				return true
			}
		}

		if cur == qID {
			break
		}
		prev = cur
	}

	return false
}

func postfixOperatorInputBindsColumn(
	a *sqlir.FlatAST,
	tableExprID, prev uint32,
	name string,
	q *colBindingQuery,
) bool {
	if prev == sqlir.InvalidNode || !isPostfixTableOperatorKind(a.Kind(prev)) {
		return false
	}

	if a.Kind(tableExprID) == googlesql.ASTNodeKindAstTableSubquery {
		qChild := a.ChildByKind(tableExprID, googlesql.ASTNodeKindAstQuery)
		return qChild != sqlir.InvalidNode && queryExposesColumnAST(a, qChild, name, q)
	}

	return tableExprBaseExposesColumnAST(a, tableExprID, name, q)
}

func isPostfixTableOperatorKind(ck googlesql.ASTNodeKind) bool {
	switch ck {
	case googlesql.ASTNodeKindAstPivotClause,
		googlesql.ASTNodeKindAstUnpivotClause,
		googlesql.ASTNodeKindAstMatchRecognizeClause,
		googlesql.ASTNodeKindAstSampleClause:
		return true
	default:
		return false
	}
}

func tableExprBaseExposesColumnAST(a *sqlir.FlatAST, nodeID uint32, name string, q *colBindingQuery) bool {
	if a.Kind(nodeID) == googlesql.ASTNodeKindAstTablePathExpression {
		if pathID := a.ChildByKind(nodeID, googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
			parts := a.PathParts(pathID)
			if len(parts) == 1 {
				if cte, ok := a.Scope().LookupCTE(parts[0], nodeID); ok && cte.QueryNode != sqlir.InvalidNode {
					return aliasedQueryExposesColumnAST(a, cte, name, q)
				}
			}
		}
	}

	return q.opaqueDefault()
}

func isExprSubqueryQueryChild(a *sqlir.FlatAST, wrapperID, prev uint32) bool {
	qChild := a.ChildByKind(wrapperID, googlesql.ASTNodeKindAstQuery)

	return qChild != sqlir.InvalidNode && (prev == qChild || a.Contains(qChild, prev))
}

func nodeBindsColumnForRef(a *sqlir.FlatAST, cur, refNode uint32, name string, q *colBindingQuery) bool {
	switch a.Kind(cur) {
	case googlesql.ASTNodeKindAstSelect:
		if parent := a.Nodes[cur].Parent; parent != sqlir.InvalidNode && isPipeStageNode(a, parent) {
			return false
		}

		fromID := a.ChildByKind(cur, googlesql.ASTNodeKindAstFromClause)
		if fromID == sqlir.InvalidNode {
			return false
		}

		return fromClauseOrJoinBindsColumnForRef(a, cur, fromID, refNode, name, q)

	case googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(cur, googlesql.ASTNodeKindAstFromClause)
		if fromID == sqlir.InvalidNode {
			return false
		}

		return fromClauseOrJoinBindsColumnForRef(a, cur, fromID, refNode, name, q)

	case googlesql.ASTNodeKindAstTableClause:
		return tableClauseExposesColumnAST(a, cur, name, q)

	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
		return pipeContainerBindsRefAST(a, cur, refNode, name, q)

	default:
		return false
	}
}

func fromClauseOrJoinBindsColumnForRef(
	a *sqlir.FlatAST,
	scopeID, fromOrJoinID, refNode uint32,
	name string,
	q *colBindingQuery,
) bool {
	if fromSourcesBindColumnForRef(a, scopeID, collectFromSources(a, fromOrJoinID), refNode, name, q) {
		return true
	}

	return usingClausesBindColumnForRef(a, scopeID, fromOrJoinID, refNode, name)
}

func usingClausesBindColumnForRef(
	a *sqlir.FlatAST,
	scopeID, rootID, refNode uint32,
	name string,
) bool {
	if a == nil || rootID == sqlir.InvalidNode || name == "" {
		return false
	}

	onJoin := sqlir.InvalidNode
	refInsideRoot := false
	if refNode != sqlir.InvalidNode {
		onJoin = enclosingJoinOfOnClause(a, scopeID, refNode)
		refInsideRoot = rootID == refNode || a.Contains(rootID, refNode)
	}

	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < subEnd; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstUsingClause:
			if usingClauseVisibleToRef(a, i, refNode, onJoin, refInsideRoot) && usingClauseHasColumn(a, i, name) {
				return true
			}
			i = a.Nodes[i].SubtreeEnd

		case googlesql.ASTNodeKindAstTablePathExpression,
			googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
			googlesql.ASTNodeKindAstUnnestExpression,
			googlesql.ASTNodeKindAstGraphTableQuery,
			googlesql.ASTNodeKindAstTvf,
			googlesql.ASTNodeKindAstOnClause,
			googlesql.ASTNodeKindAstQuery:
			if i == rootID {
				i++
				continue
			}
			i = a.Nodes[i].SubtreeEnd

		default:
			i++
		}
	}

	return false
}

func usingClauseVisibleToRef(a *sqlir.FlatAST, usingID, refNode, onJoin uint32, refInsideRoot bool) bool {
	if refNode == sqlir.InvalidNode {
		return true
	}
	if usingID == refNode || a.Contains(usingID, refNode) {
		return false
	}
	if onJoin != sqlir.InvalidNode {
		return a.Contains(onJoin, usingID)
	}
	if refInsideRoot {
		joinParent := a.Nodes[usingID].Parent
		return joinParent != sqlir.InvalidNode && !a.Contains(joinParent, refNode) && usingID < refNode
	}

	return true
}

func usingClauseHasColumn(a *sqlir.FlatAST, usingID uint32, name string) bool {
	for ch := a.Nodes[usingID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) == googlesql.ASTNodeKindAstIdentifier && strings.EqualFold(identValue(a, ch), name) {
			return true
		}
	}

	return false
}

func fromSourcesBindColumnForRef(
	a *sqlir.FlatAST,
	scopeID uint32,
	sources []fromSourceInfo,
	refNode uint32,
	name string,
	q *colBindingQuery,
) bool {
	onJoin := enclosingJoinOfOnClause(a, scopeID, refNode)
	for _, src := range sources {
		if refNode != sqlir.InvalidNode && (src.nodeID == refNode || a.Contains(src.nodeID, refNode)) {
			// A FROM item cannot bind references inside its own input expression
			// (e.g. UNNEST(arr)), nor can subsequent FROM items.
			return false
		}
		if onJoin != sqlir.InvalidNode && !a.Contains(onJoin, src.nodeID) {
			continue
		}
		if fromSourceExposesColumnAST(a, scopeID, src, name, q) {
			return true
		}
	}

	return false
}

func fromSourceExposesColumnAST(
	a *sqlir.FlatAST,
	scopeID uint32,
	src fromSourceInfo,
	name string,
	q *colBindingQuery,
) bool {
	switch src.kind {
	case fromSourceTable:
		baseExposes := q.opaqueDefault()
		if len(src.parts) == 1 {
			if cte, ok := a.Scope().LookupCTE(src.parts[0], scopeID); ok && cte.QueryNode != sqlir.InvalidNode {
				baseExposes = aliasedQueryExposesColumnAST(a, cte, name, q)
			}
		}

		return applyPostfixModifiersExposesColumnAST(a, src.nodeID, baseExposes, name, q)

	case fromSourceSubquery:
		qID := a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstQuery)
		baseExposes := queryExposesColumnAST(a, qID, name, q)

		return applyPostfixModifiersExposesColumnAST(a, src.nodeID, baseExposes, name, q)

	case fromSourceUnnest:
		return unnestExposesColumnAST(a, src.nodeID, name, q)

	default:
		return applyPostfixModifiersExposesColumnAST(a, src.nodeID, q.opaqueDefault(), name, q)
	}
}

func aliasedQueryExposesColumnAST(a *sqlir.FlatAST, cte sqlir.CTEEntry, name string, q *colBindingQuery) bool {
	if cte.QueryNode == sqlir.InvalidNode {
		return false
	}
	if parent := a.Nodes[cte.QueryNode].Parent; parent != sqlir.InvalidNode && a.Kind(parent) == googlesql.ASTNodeKindAstAliasedQuery {
		if mods := a.ChildByKind(parent, googlesql.ASTNodeKindAstAliasedQueryModifiers); mods != sqlir.InvalidNode {
			if depthMod := a.ChildByKind(mods, googlesql.ASTNodeKindAstRecursionDepthModifier); depthMod != sqlir.InvalidNode {
				depthName := extractNodeAlias(a, depthMod)
				if depthName == "" {
					depthName = "depth"
				}
				if strings.EqualFold(depthName, name) {
					return true
				}
			}
		}
	}

	return queryExposesColumnAST(a, cte.QueryNode, name, q)
}

func applyPostfixModifiersExposesColumnAST(
	a *sqlir.FlatAST,
	nodeID uint32,
	exposes bool,
	name string,
	q *colBindingQuery,
) bool {
	for c := a.Nodes[nodeID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstPivotClause:
			exposes = pivotClauseExposesColumnAST(a, c, exposes, name)
		case googlesql.ASTNodeKindAstUnpivotClause:
			exposes = unpivotClauseExposesColumnAST(a, c, exposes, name)
		case googlesql.ASTNodeKindAstMatchRecognizeClause:
			exposes = matchRecognizeClauseExposesColumnAST(a, c, exposes, name, q)
		default:
		}
	}

	return exposes
}

func pivotClauseExposesColumnAST(a *sqlir.FlatAST, pivotID uint32, inputExposes bool, name string) bool {
	if pivotID == sqlir.InvalidNode {
		return inputExposes
	}

	if pivotGeneratedColumnsExpose(a, pivotID, name) {
		return true
	}

	return inputExposes && !pivotClauseReferencesColumnAST(a, pivotID, name)
}

func pivotGeneratedColumnsExpose(a *sqlir.FlatAST, pivotID uint32, name string) bool {
	exprListID := a.ChildByKind(pivotID, googlesql.ASTNodeKindAstPivotExpressionList)
	valListID := a.ChildByKind(pivotID, googlesql.ASTNodeKindAstPivotValueList)
	if exprListID == sqlir.InvalidNode || valListID == sqlir.InvalidNode {
		return false
	}

	var exprs []uint32
	for pe := a.Nodes[exprListID].FirstChild; pe != sqlir.InvalidNode; pe = a.Nodes[pe].NextSibling {
		if a.Kind(pe) == googlesql.ASTNodeKindAstPivotExpression {
			exprs = append(exprs, pe)
		}
	}

	isSingleExpr := len(exprs) == 1
	for _, pe := range exprs {
		prefix, ok := pivotExprPrefix(a, pe, isSingleExpr)
		if !ok {
			continue
		}
		if pivotValueListMatchesPrefix(a, valListID, prefix, name) {
			return true
		}
	}

	return false
}

func pivotExprPrefix(a *sqlir.FlatAST, pe uint32, isSingleExpr bool) (string, bool) {
	if exprAlias := extractNodeAlias(a, pe); exprAlias != "" {
		return exprAlias + "_", true
	}
	if isSingleExpr {
		return "", true
	}

	return "", false
}

func pivotValueListMatchesPrefix(a *sqlir.FlatAST, valListID uint32, prefix, name string) bool {
	for pv := a.Nodes[valListID].FirstChild; pv != sqlir.InvalidNode; pv = a.Nodes[pv].NextSibling {
		if a.Kind(pv) != googlesql.ASTNodeKindAstPivotValue {
			continue
		}
		if valName := pivotValueColumnSuffix(a, pv); valName != "" && strings.EqualFold(prefix+valName, name) {
			return true
		}
	}

	return false
}

func pivotValueColumnSuffix(a *sqlir.FlatAST, pv uint32) string {
	if alias := extractNodeAlias(a, pv); alias != "" {
		return alias
	}
	valID := a.Nodes[pv].FirstChild
	if valID == sqlir.InvalidNode || a.Kind(valID) != googlesql.ASTNodeKindAstStringLiteral {
		return ""
	}
	comp := a.Nodes[valID].FirstChild
	if comp == sqlir.InvalidNode || a.Nodes[comp].NextSibling != sqlir.InvalidNode ||
		a.Kind(comp) != googlesql.ASTNodeKindAstStringLiteralComponent {
		return ""
	}
	raw := a.Text(comp)
	if len(raw) < 2 || (raw[0] != '\'' && raw[0] != '"') || raw[len(raw)-1] != raw[0] || strings.ContainsRune(raw, '\\') {
		return ""
	}
	inner := raw[1 : len(raw)-1]
	if inner == "" {
		return "empty_string_value"
	}

	return inner
}

func pivotClauseReferencesColumnAST(a *sqlir.FlatAST, pivotID uint32, name string) bool {
	valListID := a.ChildByKind(pivotID, googlesql.ASTNodeKindAstPivotValueList)
	aliasID := a.ChildByKind(pivotID, googlesql.ASTNodeKindAstAlias)
	for ch := a.Nodes[pivotID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if ch == valListID || ch == aliasID {
			continue
		}
		if subtreeReferencesTopColumnIdent(a, ch, name) {
			return true
		}
	}

	return false
}

func subtreeReferencesTopColumnIdent(a *sqlir.FlatAST, rootID uint32, name string) bool {
	subEnd := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < subEnd; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstAlias:
			i = a.Nodes[i].SubtreeEnd
		case googlesql.ASTNodeKindAstFunctionCall, googlesql.ASTNodeKindAstTvf:
			if fc := a.Nodes[i].FirstChild; fc != sqlir.InvalidNode {
				i = a.Nodes[fc].SubtreeEnd
			} else {
				i++
			}
		case googlesql.ASTNodeKindAstDotIdentifier:
			if fc := a.Nodes[i].FirstChild; fc != sqlir.InvalidNode && subtreeReferencesTopColumnIdent(a, fc, name) {
				return true
			}
			i = a.Nodes[i].SubtreeEnd
		case googlesql.ASTNodeKindAstIdentifier:
			if strings.EqualFold(identValue(a, i), name) {
				return true
			}
			i = a.Nodes[i].SubtreeEnd
		case googlesql.ASTNodeKindAstPathExpression:
			if parts := a.PathParts(i); len(parts) > 0 && strings.EqualFold(parts[0], name) {
				return true
			}
			i = a.Nodes[i].SubtreeEnd
		default:
			i++
		}
	}

	return false
}

func unpivotClauseExposesColumnAST(a *sqlir.FlatAST, unpivotID uint32, inputExposes bool, name string) bool {
	if unpivotID == sqlir.InvalidNode {
		return inputExposes
	}

	if valColsID := a.ChildByKind(unpivotID, googlesql.ASTNodeKindAstPathExpressionList); valColsID != sqlir.InvalidNode {
		for ch := a.Nodes[valColsID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
			if a.Kind(ch) == googlesql.ASTNodeKindAstPathExpression {
				parts := a.PathParts(ch)
				if len(parts) == 1 && strings.EqualFold(parts[0], name) {
					return true
				}
			}
		}
	}

	if nameColID := a.ChildByKind(unpivotID, googlesql.ASTNodeKindAstPathExpression); nameColID != sqlir.InvalidNode {
		parts := a.PathParts(nameColID)
		if len(parts) == 1 && strings.EqualFold(parts[0], name) {
			return true
		}
	}

	if inputExposes && !unpivotClauseConsumesColumnAST(a, unpivotID, name) {
		return true
	}

	return false
}

func unpivotClauseConsumesColumnAST(a *sqlir.FlatAST, unpivotID uint32, name string) bool {
	inListID := a.ChildByKind(unpivotID, googlesql.ASTNodeKindAstUnpivotInItemList)
	if inListID == sqlir.InvalidNode {
		return false
	}

	for item := a.Nodes[inListID].FirstChild; item != sqlir.InvalidNode; item = a.Nodes[item].NextSibling {
		if a.Kind(item) != googlesql.ASTNodeKindAstUnpivotInItem {
			continue
		}
		pathListID := a.ChildByKind(item, googlesql.ASTNodeKindAstPathExpressionList)
		if pathListID == sqlir.InvalidNode {
			continue
		}
		for ch := a.Nodes[pathListID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
			if a.Kind(ch) == googlesql.ASTNodeKindAstPathExpression {
				parts := a.PathParts(ch)
				if len(parts) > 0 && strings.EqualFold(parts[0], name) {
					return true
				}
			}
		}
	}

	return false
}

func matchRecognizeClauseExposesColumnAST(
	a *sqlir.FlatAST,
	mrID uint32,
	inputExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if mrID == sqlir.InvalidNode {
		return inputExposes
	}

	if matchRecognizePartitionByExposes(a, mrID, name) || matchRecognizeMeasuresExpose(a, mrID, name, q) {
		return true
	}

	return inputExposes && matchRecognizeIsAllRowsPerMatch(a, mrID)
}

func matchRecognizePartitionByExposes(a *sqlir.FlatAST, mrID uint32, name string) bool {
	partByID := a.ChildByKind(mrID, googlesql.ASTNodeKindAstPartitionBy)
	if partByID == sqlir.InvalidNode {
		return false
	}
	for ch := a.Nodes[partByID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstHint && exprImplicitAliasEquals(a, ch, name) {
			return true
		}
	}

	return false
}

func matchRecognizeMeasuresExpose(a *sqlir.FlatAST, mrID uint32, name string, q *colBindingQuery) bool {
	// ASTMatchRecognizeClause has optional `measures` (ASTSelectList) before
	// required `pattern_variable_definition_list` (ASTSelectList).
	var selectLists []uint32
	for ch := a.Nodes[mrID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) == googlesql.ASTNodeKindAstSelectList {
			selectLists = append(selectLists, ch)
		}
	}
	if len(selectLists) < 2 {
		return false
	}

	measuresID := selectLists[0]
	for col := a.Nodes[measuresID].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
		if a.Kind(col) == googlesql.ASTNodeKindAstSelectColumn &&
			selectColumnExposesName(a, mrID, col, false, name, q) {
			return true
		}
	}

	return false
}

func matchRecognizeIsAllRowsPerMatch(a *sqlir.FlatAST, mrID uint32) bool {
	optsID := a.ChildByKind(mrID, googlesql.ASTNodeKindAstOptionsList)
	if optsID == sqlir.InvalidNode {
		return false
	}
	raw := strings.ToUpper(a.Text(optsID))

	return strings.Contains(raw, "ALL") && strings.Contains(raw, "ROWS")
}

func tableClauseExposesColumnAST(a *sqlir.FlatAST, tcID uint32, name string, q *colBindingQuery) bool {
	if pathID := a.ChildByKind(tcID, googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
		parts := a.PathParts(pathID)
		if len(parts) == 1 {
			if cte, ok := a.Scope().LookupCTE(parts[0], tcID); ok && cte.QueryNode != sqlir.InvalidNode {
				return aliasedQueryExposesColumnAST(a, cte, name, q)
			}
		}
	}

	return q.opaqueDefault()
}

func pipeContainerBindsRefAST(a *sqlir.FlatAST, containerID, refNode uint32, name string, q *colBindingQuery) bool {
	exposes := false
	if a.Kind(containerID) == googlesql.ASTNodeKindAstSubpipeline {
		exposes = subpipelineInitialExposesColumnAST(a, containerID, name, q)
	}

	prevQueryExpr := sqlir.InvalidNode
	for c := a.Nodes[containerID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if c == refNode || a.Contains(c, refNode) {
			return refInContainerChildIsBound(a, c, prevQueryExpr, refNode, exposes, name, q)
		}
		if isQueryExprKind(a.Kind(c)) {
			prevQueryExpr = c
		}
		exposes = stepPipeExposesColumnAST(a, c, exposes, name, q)
	}

	return false
}

func refInContainerChildIsBound(
	a *sqlir.FlatAST,
	childID, prevQueryExpr, refNode uint32,
	incomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	switch a.Kind(childID) {
	case googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(childID, googlesql.ASTNodeKindAstFromClause)
		return fromID != sqlir.InvalidNode && fromClauseOrJoinBindsColumnForRef(a, childID, fromID, refNode, name, q)

	case googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstTableClause, googlesql.ASTNodeKindAstSubpipeline:
		return false

	case googlesql.ASTNodeKindAstOrderBy:
		if incomingExposes {
			return true
		}
		if prevQueryExpr != sqlir.InvalidNode &&
			a.Kind(prevQueryExpr) == googlesql.ASTNodeKindAstSelect &&
			(a.Nodes[prevQueryExpr].Flags&sqlir.FlagDistinct) == 0 {
			fromID := a.ChildByKind(prevQueryExpr, googlesql.ASTNodeKindAstFromClause)
			return fromID != sqlir.InvalidNode && fromClauseOrJoinBindsColumnForRef(a, prevQueryExpr, fromID, refNode, name, q)
		}

		return false

	case googlesql.ASTNodeKindAstLimitOffset,
		googlesql.ASTNodeKindAstPipeLimitOffset,
		googlesql.ASTNodeKindAstPipeCall,
		googlesql.ASTNodeKindAstPipeFork,
		googlesql.ASTNodeKindAstPipeTee,
		googlesql.ASTNodeKindAstPipeLog,
		googlesql.ASTNodeKindAstPipeSetOperation,
		googlesql.ASTNodeKindAstPipeRecursiveUnion,
		googlesql.ASTNodeKindAstSetOperation,
		googlesql.ASTNodeKindAstAliasedQueryExpression:
		return false

	case googlesql.ASTNodeKindAstPipeIf:
		if pipeIfContainsInBranchSubpipeline(a, childID, refNode) {
			return false
		}

		return incomingExposes

	case googlesql.ASTNodeKindAstPipeJoin:
		if incomingExposes {
			return true
		}
		joinID := a.ChildByKind(childID, googlesql.ASTNodeKindAstJoin)

		return joinID != sqlir.InvalidNode && fromClauseOrJoinBindsColumnForRef(a, childID, joinID, refNode, name, q)

	default:
		return incomingExposes
	}
}

func pipeIfContainsInBranchSubpipeline(a *sqlir.FlatAST, pipeIfID, targetNode uint32) bool {
	for ch := a.Nodes[pipeIfID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstPipeIfCase:
			subID := a.ChildByKind(ch, googlesql.ASTNodeKindAstSubpipeline)
			if subID != sqlir.InvalidNode && (subID == targetNode || a.Contains(subID, targetNode)) {
				return true
			}
		case googlesql.ASTNodeKindAstSubpipeline:
			if ch == targetNode || a.Contains(ch, targetNode) {
				return true
			}
		default:
		}
	}

	return false
}

func subpipelineInitialExposesColumnAST(a *sqlir.FlatAST, subID uint32, name string, q *colBindingQuery) bool {
	cp := a.Nodes[subID].Parent
	if cp == sqlir.InvalidNode {
		return false
	}

	var targetStage uint32
	switch a.Kind(cp) {
	case googlesql.ASTNodeKindAstPipeFork,
		googlesql.ASTNodeKindAstPipeTee,
		googlesql.ASTNodeKindAstPipeIf,
		googlesql.ASTNodeKindAstPipeLog,
		googlesql.ASTNodeKindAstPipeRecursiveUnion:
		targetStage = cp
	case googlesql.ASTNodeKindAstPipeIfCase:
		targetStage = a.Nodes[cp].Parent
	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
		targetStage = subID
	default:
		return false
	}

	return pipeStageIncomingExposesAST(a, targetStage, name, q)
}

func pipeStageIncomingExposesAST(a *sqlir.FlatAST, stageID uint32, name string, q *colBindingQuery) bool {
	if stageID == sqlir.InvalidNode {
		return false
	}

	container := a.Nodes[stageID].Parent
	if container == sqlir.InvalidNode {
		return false
	}

	exposes := false
	if a.Kind(container) == googlesql.ASTNodeKindAstSubpipeline {
		exposes = subpipelineInitialExposesColumnAST(a, container, name, q)
	}

	for c := a.Nodes[container].FirstChild; c != sqlir.InvalidNode && c != stageID; c = a.Nodes[c].NextSibling {
		exposes = stepPipeExposesColumnAST(a, c, exposes, name, q)
	}

	return exposes
}

func stepPipeExposesColumnAST(
	a *sqlir.FlatAST,
	c uint32,
	prevExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	ck := a.Kind(c)
	switch {
	case isQueryExprKind(ck):
		return queryExprExposesColumnAST(a, c, name, q)
	case ck == googlesql.ASTNodeKindAstSubpipeline:
		exposes := prevExposes
		for sc := a.Nodes[c].FirstChild; sc != sqlir.InvalidNode; sc = a.Nodes[sc].NextSibling {
			exposes = stepPipeExposesColumnAST(a, sc, exposes, name, q)
		}

		return exposes
	case ck == googlesql.ASTNodeKindAstPipeSelect:
		selID := a.ChildByKind(c, googlesql.ASTNodeKindAstSelect)
		return selectExposesColumnAST(a, selID, prevExposes, name, q)
	case ck == googlesql.ASTNodeKindAstPipeAggregate:
		selID := a.ChildByKind(c, googlesql.ASTNodeKindAstSelect)
		return selectExposesColumnAST(a, selID, prevExposes, name, q) ||
			pipeAggregateGroupByExposesColumnAST(a, selID, name)
	case ck == googlesql.ASTNodeKindAstPipeExtend || ck == googlesql.ASTNodeKindAstPipeWindow:
		if prevExposes {
			return true
		}
		selID := a.ChildByKind(c, googlesql.ASTNodeKindAstSelect)

		return selectExposesColumnAST(a, selID, false, name, q)
	case ck == googlesql.ASTNodeKindAstPipeJoin:
		if prevExposes {
			return true
		}
		joinID := a.ChildByKind(c, googlesql.ASTNodeKindAstJoin)

		return joinID != sqlir.InvalidNode && fromClauseOrJoinBindsColumnForRef(a, c, joinID, sqlir.InvalidNode, name, q)
	case ck == googlesql.ASTNodeKindAstPipeDrop:
		return prevExposes && !pipeDropDropsColumnAST(a, c, name)
	case ck == googlesql.ASTNodeKindAstPipeRename:
		return pipeRenameExposesColumnAST(a, c, prevExposes, name, q)
	case ck == googlesql.ASTNodeKindAstPipeSet:
		if pipeSetSetsColumnAST(a, c, name) {
			return true
		}

		return prevExposes
	case ck == googlesql.ASTNodeKindAstPipeAs:
		if !q.strictExplicit &&
			strings.EqualFold(extractNodeAlias(a, c), name) &&
			pipeAsInputIsScalarValueTable(a, c, q) {
			return true
		}

		return prevExposes
	case ck == googlesql.ASTNodeKindAstPipeIf:
		return stepPipeIfExposesColumnAST(a, c, prevExposes, name, q)
	case ck == googlesql.ASTNodeKindAstPipeRecursiveUnion:
		return prevExposes || pipeRecursiveUnionDepthExposesColumnAST(a, c, name)
	case ck == googlesql.ASTNodeKindAstPipePivot:
		return pivotClauseExposesColumnAST(a, a.ChildByKind(c, googlesql.ASTNodeKindAstPivotClause), prevExposes, name)
	case ck == googlesql.ASTNodeKindAstPipeUnpivot:
		return unpivotClauseExposesColumnAST(a, a.ChildByKind(c, googlesql.ASTNodeKindAstUnpivotClause), prevExposes, name)
	case ck == googlesql.ASTNodeKindAstPipeMatchRecognize:
		return matchRecognizeClauseExposesColumnAST(a, a.ChildByKind(c, googlesql.ASTNodeKindAstMatchRecognizeClause), prevExposes, name, q)
	case ck == googlesql.ASTNodeKindAstPipeCall:
		return q.opaqueDefault()
	default:
		return prevExposes
	}
}

func pipeSetSetsColumnAST(a *sqlir.FlatAST, setID uint32, name string) bool {
	for item := a.Nodes[setID].FirstChild; item != sqlir.InvalidNode; item = a.Nodes[item].NextSibling {
		if a.Kind(item) != googlesql.ASTNodeKindAstPipeSetItem {
			continue
		}
		colNode := a.Nodes[item].FirstChild
		if colNode != sqlir.InvalidNode && a.Kind(colNode) == googlesql.ASTNodeKindAstIdentifier &&
			strings.EqualFold(identValue(a, colNode), name) {
			return true
		}
	}

	return false
}

func pipeAsInputIsScalarValueTable(a *sqlir.FlatAST, pipeAsID uint32, q *colBindingQuery) bool {
	srcs := pipeFromSources(a, pipeAsID)
	if len(srcs) != 1 || srcs[0].schemaModified {
		return false
	}

	switch srcs[0].kind {
	case fromSourceUnnest:
		unnestExprID := srcs[0].nodeID
		if a.Kind(unnestExprID) != googlesql.ASTNodeKindAstUnnestExpression {
			unnestExprID = a.ChildByKind(unnestExprID, googlesql.ASTNodeKindAstUnnestExpression)
		}
		if unnestExprID == sqlir.InvalidNode {
			return false
		}
		firstArg := a.ChildByKind(unnestExprID, googlesql.ASTNodeKindAstExpressionWithOptAlias)
		if firstArg == sqlir.InvalidNode {
			return false
		}
		for sib := a.Nodes[firstArg].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
			if a.Kind(sib) == googlesql.ASTNodeKindAstExpressionWithOptAlias {
				return false
			}
		}
		exprID := a.Nodes[firstArg].FirstChild
		if exprID == sqlir.InvalidNode || a.Kind(exprID) == googlesql.ASTNodeKindAstAlias {
			return false
		}
		switch unnestArrayExprIsScalarValue(a, exprID) {
		case unnestElemScalar:
			return true
		case unnestElemStruct:
			return false
		default:
			return q.opaqueDefault()
		}

	case fromSourceSubquery:
		qID := a.ChildByKind(srcs[0].nodeID, googlesql.ASTNodeKindAstQuery)
		return queryIsScalarValueTable(a, qID, q)

	default:
		return false
	}
}

func queryIsScalarValueTable(a *sqlir.FlatAST, qID uint32, q *colBindingQuery) bool {
	if a == nil || qID == sqlir.InvalidNode {
		return false
	}
	selID := sqlir.InvalidNode
	for ch := a.Nodes[qID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstSelect || selID != sqlir.InvalidNode {
			return false
		}
		selID = ch
	}
	if selID == sqlir.InvalidNode {
		return false
	}
	selAsID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs)
	if selAsID == sqlir.InvalidNode || a.Payload(selAsID) != "as_mode=VALUE" {
		return false
	}
	selListID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if selListID == sqlir.InvalidNode {
		return false
	}
	firstCol := a.ChildByKind(selListID, googlesql.ASTNodeKindAstSelectColumn)
	if firstCol == sqlir.InvalidNode {
		return false
	}
	exprID := selectColExprNode(a, firstCol)
	if exprID == sqlir.InvalidNode {
		return false
	}
	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstStructConstructorWithKeyword,
		googlesql.ASTNodeKindAstStructConstructorWithParens:
		return false
	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBignumericLiteral,
		googlesql.ASTNodeKindAstStringLiteral,
		googlesql.ASTNodeKindAstBytesLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNullLiteral,
		googlesql.ASTNodeKindAstDateOrTimeLiteral,
		googlesql.ASTNodeKindAstIntervalExpr,
		googlesql.ASTNodeKindAstRangeLiteral,
		googlesql.ASTNodeKindAstUnaryExpression,
		googlesql.ASTNodeKindAstBinaryExpression,
		googlesql.ASTNodeKindAstAndExpr,
		googlesql.ASTNodeKindAstOrExpr,
		googlesql.ASTNodeKindAstConcatExpr,
		googlesql.ASTNodeKindAstBetweenExpression,
		googlesql.ASTNodeKindAstInExpression,
		googlesql.ASTNodeKindAstLikeExpression,
		googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
		return true
	default:
		return q.opaqueDefault()
	}
}

func pipeRecursiveUnionDepthExposesColumnAST(a *sqlir.FlatAST, recID uint32, name string) bool {
	modID := a.ChildByKind(recID, googlesql.ASTNodeKindAstRecursionDepthModifier)
	if modID == sqlir.InvalidNode {
		return false
	}

	depthName := extractNodeAlias(a, modID)
	if depthName == "" {
		depthName = "depth"
	}

	return strings.EqualFold(depthName, name)
}

func stepPipeIfExposesColumnAST(
	a *sqlir.FlatAST,
	pipeIfID uint32,
	prevExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	hasBranch := false
	hasElse := false

	for ch := a.Nodes[pipeIfID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstPipeIfCase:
			subID := a.ChildByKind(ch, googlesql.ASTNodeKindAstSubpipeline)
			if subID == sqlir.InvalidNode {
				continue
			}

			hasBranch = true
			if !stepPipeExposesColumnAST(a, subID, prevExposes, name, q) {
				return false
			}
		case googlesql.ASTNodeKindAstSubpipeline:
			hasElse = true
			hasBranch = true
			if !stepPipeExposesColumnAST(a, ch, prevExposes, name, q) {
				return false
			}
		default:
		}
	}

	if !hasBranch {
		return prevExposes
	}

	if !hasElse && !prevExposes {
		return false
	}

	return true
}

func pipeDropDropsColumnAST(a *sqlir.FlatAST, dropID uint32, name string) bool {
	idList := a.ChildByKind(dropID, googlesql.ASTNodeKindAstIdentifierList)
	if idList == sqlir.InvalidNode {
		return false
	}

	for ch := a.Nodes[idList].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) == googlesql.ASTNodeKindAstIdentifier && strings.EqualFold(identValue(a, ch), name) {
			return true
		}
	}

	return false
}

func pipeAggregateGroupByExposesColumnAST(a *sqlir.FlatAST, selID uint32, name string) bool {
	if a == nil || selID == sqlir.InvalidNode {
		return false
	}

	gbID := a.ChildByKind(selID, googlesql.ASTNodeKindAstGroupBy)
	if gbID == sqlir.InvalidNode {
		return false
	}

	for item := a.Nodes[gbID].FirstChild; item != sqlir.InvalidNode; item = a.Nodes[item].NextSibling {
		if a.Kind(item) == googlesql.ASTNodeKindAstGroupingItem && groupingItemExposesColumnAST(a, item, name) {
			return true
		}
	}

	return false
}

func groupingItemExposesColumnAST(a *sqlir.FlatAST, item uint32, name string) bool {
	if alias := extractNodeAlias(a, item); alias != "" {
		return strings.EqualFold(alias, name)
	}

	exprID := selectColExprNode(a, item)
	if exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstRollup, googlesql.ASTNodeKindAstCube:
		return childrenImplicitAliasEqual(a, exprID, name)
	case googlesql.ASTNodeKindAstGroupingSetList:
		return groupingSetListExposesColumnAST(a, exprID, name)
	default:
		return exprImplicitAliasEquals(a, exprID, name)
	}
}

func groupingSetListExposesColumnAST(a *sqlir.FlatAST, listID uint32, name string) bool {
	for gs := a.Nodes[listID].FirstChild; gs != sqlir.InvalidNode; gs = a.Nodes[gs].NextSibling {
		if a.Kind(gs) != googlesql.ASTNodeKindAstGroupingSet {
			continue
		}
		ch := a.Nodes[gs].FirstChild
		if ch == sqlir.InvalidNode {
			continue
		}
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstRollup,
			googlesql.ASTNodeKindAstCube,
			googlesql.ASTNodeKindAstStructConstructorWithParens:
			if childrenImplicitAliasEqual(a, ch, name) {
				return true
			}
		default:
			if exprImplicitAliasEquals(a, ch, name) {
				return true
			}
		}
	}

	return false
}

func childrenImplicitAliasEqual(a *sqlir.FlatAST, parentID uint32, name string) bool {
	for ch := a.Nodes[parentID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if exprImplicitAliasEquals(a, ch, name) {
			return true
		}
	}

	return false
}

func pipeRenameExposesColumnAST(
	a *sqlir.FlatAST,
	renameID uint32,
	prevExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	renamedAway := false
	for c := a.Nodes[renameID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstPipeRenameItem {
			continue
		}
		// ASTPipeRenameItem has old_name, new_name identifiers.
		oldNode := a.Nodes[c].FirstChild
		if oldNode == sqlir.InvalidNode {
			continue
		}
		newNode := a.Nodes[oldNode].NextSibling
		if newNode == sqlir.InvalidNode {
			continue
		}

		oldName := identValue(a, oldNode)
		newName := identValue(a, newNode)
		if strings.EqualFold(newName, name) && renameItemSourceExposes(a, renameID, oldName, prevExposes, name, q) {
			return true
		}
		if strings.EqualFold(oldName, name) {
			renamedAway = true
		}
	}

	if renamedAway {
		return false
	}

	return prevExposes
}

func renameItemSourceExposes(
	a *sqlir.FlatAST,
	renameID uint32,
	oldName string,
	prevExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if strings.EqualFold(oldName, name) {
		return prevExposes
	}

	return pipeStageIncomingExposesAST(a, renameID, oldName, q)
}

func queryExposesColumnAST(a *sqlir.FlatAST, qID uint32, name string, q *colBindingQuery) bool {
	if a == nil || qID == sqlir.InvalidNode || name == "" {
		return false
	}

	if q == nil {
		q = &colBindingQuery{visited: make(map[uint32]bool)}
	} else if q.visited == nil {
		q.visited = make(map[uint32]bool)
	}
	if q.visited[qID] {
		return false
	}
	q.visited[qID] = true
	defer delete(q.visited, qID)

	exposes := false
	for c := a.Nodes[qID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		exposes = stepPipeExposesColumnAST(a, c, exposes, name, q)
	}

	return exposes
}

func queryExprExposesColumnAST(a *sqlir.FlatAST, exprID uint32, name string, q *colBindingQuery) bool {
	if a == nil || exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstQuery:
		return queryExposesColumnAST(a, exprID, name, q)
	case googlesql.ASTNodeKindAstSelect:
		return selectExposesColumnAST(a, exprID, false, name, q)
	case googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(exprID, googlesql.ASTNodeKindAstFromClause)
		return fromID != sqlir.InvalidNode && fromClauseOrJoinBindsColumnForRef(a, exprID, fromID, sqlir.InvalidNode, name, q)
	case googlesql.ASTNodeKindAstTableClause:
		return tableClauseExposesColumnAST(a, exprID, name, q)
	case googlesql.ASTNodeKindAstSetOperation:
		for c := a.Nodes[exprID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			if isQueryExprKind(a.Kind(c)) {
				return queryExprExposesColumnAST(a, c, name, q)
			}
		}

		return q.opaqueDefault()
	case googlesql.ASTNodeKindAstAliasedQueryExpression:
		return queryExposesColumnAST(a, a.ChildByKind(exprID, googlesql.ASTNodeKindAstQuery), name, q)
	default:
		return q.opaqueDefault()
	}
}

func selectExposesColumnAST(
	a *sqlir.FlatAST,
	selID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if a == nil || selID == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	if selAsID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs); selAsID != sqlir.InvalidNode {
		return selectAsExposesColumnAST(a, selID, selAsID, pipeIncomingExposes, name, q)
	}

	return selectListExposesColumnAST(a, selID, pipeIncomingExposes, name, q)
}

func selectListExposesColumnAST(
	a *sqlir.FlatAST,
	selID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	selListID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if selListID == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	for col := a.Nodes[selListID].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
		if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}
		if selectColumnExposesName(a, selID, col, pipeIncomingExposes, name, q) {
			return true
		}
	}

	return false
}

func selectAsExposesColumnAST(
	a *sqlir.FlatAST,
	selID, selAsID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if a.ChildByKind(selAsID, googlesql.ASTNodeKindAstPathExpression) != sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	switch a.Payload(selAsID) {
	case "as_mode=STRUCT":
		return selectListExposesColumnAST(a, selID, pipeIncomingExposes, name, q)
	case "as_mode=VALUE":
		selListID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
		if selListID == sqlir.InvalidNode {
			return q.opaqueDefault()
		}
		firstCol := a.ChildByKind(selListID, googlesql.ASTNodeKindAstSelectColumn)
		if firstCol == sqlir.InvalidNode {
			return q.opaqueDefault()
		}
		// SELECT AS VALUE discards any SQL column alias on firstCol (kValueColumnId).
		return valueExprCanExposeFieldAST(a, selID, selectColExprNode(a, firstCol), pipeIncomingExposes, name, q)
	default:
		return q.opaqueDefault()
	}
}

func valueExprCanExposeFieldAST(
	a *sqlir.FlatAST,
	selID, exprID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if exprID == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBignumericLiteral,
		googlesql.ASTNodeKindAstStringLiteral,
		googlesql.ASTNodeKindAstBytesLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNullLiteral,
		googlesql.ASTNodeKindAstDateOrTimeLiteral,
		googlesql.ASTNodeKindAstJsonLiteral,
		googlesql.ASTNodeKindAstIntervalExpr,
		googlesql.ASTNodeKindAstRangeLiteral,
		googlesql.ASTNodeKindAstUnaryExpression,
		googlesql.ASTNodeKindAstBinaryExpression,
		googlesql.ASTNodeKindAstAndExpr,
		googlesql.ASTNodeKindAstOrExpr,
		googlesql.ASTNodeKindAstConcatExpr,
		googlesql.ASTNodeKindAstBetweenExpression,
		googlesql.ASTNodeKindAstInExpression,
		googlesql.ASTNodeKindAstLikeExpression,
		googlesql.ASTNodeKindAstQuantifiedComparisonExpression,
		googlesql.ASTNodeKindAstArrayConstructor,
		googlesql.ASTNodeKindAstStructConstructorWithParens:
		return false

	case googlesql.ASTNodeKindAstStructConstructorWithKeyword:
		return structConstructorHasField(a, exprID, name)

	case googlesql.ASTNodeKindAstCastExpression:
		return castExprCanExposeFieldAST(a, exprID, name, q)

	case googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstStarWithModifiers,
		googlesql.ASTNodeKindAstDotStar,
		googlesql.ASTNodeKindAstDotStarWithModifiers:
		return starOrDotStarExposesName(a, selID, exprID, pipeIncomingExposes, name, q)

	case googlesql.ASTNodeKindAstExpressionSubquery:
		return scalarSubqueryCanExposeFieldAST(a, exprID, name, q)

	default:
		return q.opaqueDefault()
	}
}

func castExprCanExposeFieldAST(a *sqlir.FlatAST, exprID uint32, name string, q *colBindingQuery) bool {
	if stID := a.ChildByKind(exprID, googlesql.ASTNodeKindAstStructType); stID != sqlir.InvalidNode {
		return structTypeHasField(a, stID, name)
	}

	for ch := a.Nodes[exprID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstArrayType,
			googlesql.ASTNodeKindAstMapType,
			googlesql.ASTNodeKindAstRangeType,
			googlesql.ASTNodeKindAstFunctionType:
			return false
		case googlesql.ASTNodeKindAstSimpleType:
			if isScalarBuiltinSimpleType(a, ch) {
				return false
			}

			return q.opaqueDefault()
		default:
		}
	}

	return q.opaqueDefault()
}

func isScalarBuiltinSimpleType(a *sqlir.FlatAST, simpleTypeID uint32) bool {
	pathID := a.ChildByKind(simpleTypeID, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return false
	}

	parts := a.PathParts(pathID)
	if len(parts) != 1 {
		return false
	}

	switch strings.ToUpper(parts[0]) {
	case "STRING", "BYTES", "INT64", "INT32", "UINT64", "UINT32",
		"FLOAT64", "FLOAT32", "NUMERIC", "DECIMAL", "BIGNUMERIC", "BIGDECIMAL",
		"BOOL", "BOOLEAN", "DATE", "DATETIME", "TIME", "TIMESTAMP",
		"GEOGRAPHY", "JSON", "INTERVAL", "TOKENLIST",
		"INT", "SMALLINT", "INTEGER", "BIGINT", "TINYINT", "BYTEINT", "FLOAT":
		return true
	default:
		return false
	}
}

func scalarSubqueryCanExposeFieldAST(a *sqlir.FlatAST, exprSubqID uint32, name string, q *colBindingQuery) bool {
	if a.Payload(exprSubqID) != "" {
		// ARRAY(...) or EXISTS(...) produces an array or bool, never a value-table struct field.
		return false
	}

	subQ := a.ChildByKind(exprSubqID, googlesql.ASTNodeKindAstQuery)
	if subQ == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	selID := sqlir.InvalidNode
	for ch := a.Nodes[subQ].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstSelect || selID != sqlir.InvalidNode {
			return q.opaqueDefault()
		}
		selID = ch
	}
	if selID == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	if a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs) != sqlir.InvalidNode {
		return queryExposesColumnAST(a, subQ, name, q)
	}

	selListID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if selListID == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	firstCol := sqlir.InvalidNode
	for col := a.Nodes[selListID].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
		if a.Kind(col) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}
		if firstCol != sqlir.InvalidNode {
			return q.opaqueDefault()
		}
		firstCol = col
	}
	if firstCol == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	return valueExprCanExposeFieldAST(a, selID, selectColExprNode(a, firstCol), false, name, q)
}

func selectColumnExposesName(
	a *sqlir.FlatAST,
	selID, colID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if alias := extractNodeAlias(a, colID); alias != "" {
		return strings.EqualFold(alias, name)
	}

	exprID := selectColExprNode(a, colID)
	if exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstStarWithModifiers,
		googlesql.ASTNodeKindAstDotStar,
		googlesql.ASTNodeKindAstDotStarWithModifiers:
		return starOrDotStarExposesName(a, selID, exprID, pipeIncomingExposes, name, q)

	default:
		return exprImplicitAliasEquals(a, exprID, name)
	}
}

func starOrDotStarExposesName(
	a *sqlir.FlatAST,
	selID, exprID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstStar:
		return starSourceExposesColumnAST(a, selID, pipeIncomingExposes, name, q)

	case googlesql.ASTNodeKindAstStarWithModifiers:
		modID := a.ChildByKind(exprID, googlesql.ASTNodeKindAstStarModifiers)
		if starModifiersExcludeName(a, modID, name) {
			return false
		}
		if starModifiersReplaceName(a, modID, name) {
			return true
		}

		return starSourceExposesColumnAST(a, selID, pipeIncomingExposes, name, q)

	case googlesql.ASTNodeKindAstDotStar:
		return dotStarExposesColumnAST(a, selID, exprID, name, q)

	case googlesql.ASTNodeKindAstDotStarWithModifiers:
		modID := a.ChildByKind(exprID, googlesql.ASTNodeKindAstStarModifiers)
		if starModifiersExcludeName(a, modID, name) {
			return false
		}
		if starModifiersReplaceName(a, modID, name) {
			return true
		}

		return dotStarExposesColumnAST(a, selID, exprID, name, q)

	default:
		return q.opaqueDefault()
	}
}

func starModifiersReplaceName(a *sqlir.FlatAST, modID uint32, name string) bool {
	if modID == sqlir.InvalidNode {
		return false
	}

	for ch := a.Nodes[modID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstStarReplaceItem {
			continue
		}
		expr := a.Nodes[ch].FirstChild
		if expr == sqlir.InvalidNode {
			continue
		}
		alias := a.Nodes[expr].NextSibling
		if alias != sqlir.InvalidNode && a.Kind(alias) == googlesql.ASTNodeKindAstIdentifier &&
			strings.EqualFold(identValue(a, alias), name) {
			return true
		}
	}

	return false
}

func starModifiersExcludeName(a *sqlir.FlatAST, modID uint32, name string) bool {
	if modID == sqlir.InvalidNode {
		return false
	}

	exceptID := a.ChildByKind(modID, googlesql.ASTNodeKindAstStarExceptList)
	if exceptID == sqlir.InvalidNode {
		return false
	}

	for ch := a.Nodes[exceptID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) == googlesql.ASTNodeKindAstIdentifier && strings.EqualFold(identValue(a, ch), name) {
			return true
		}
	}

	return false
}

func starSourceExposesColumnAST(
	a *sqlir.FlatAST,
	selID uint32,
	pipeIncomingExposes bool,
	name string,
	q *colBindingQuery,
) bool {
	if fromID := a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause); fromID != sqlir.InvalidNode {
		return fromClauseOrJoinBindsColumnForRef(a, selID, fromID, sqlir.InvalidNode, name, q)
	}
	if parent := a.Nodes[selID].Parent; parent != sqlir.InvalidNode && isPipeStageNode(a, parent) {
		return pipeIncomingExposes
	}

	return q.opaqueDefault()
}

func dotStarExposesColumnAST(
	a *sqlir.FlatAST,
	selID, exprID uint32,
	name string,
	q *colBindingQuery,
) bool {
	targetExpr := a.Nodes[exprID].FirstChild
	if targetExpr == sqlir.InvalidNode {
		return q.opaqueDefault()
	}

	switch a.Kind(targetExpr) {
	case googlesql.ASTNodeKindAstStructConstructorWithKeyword:
		return structConstructorHasField(a, targetExpr, name)
	case googlesql.ASTNodeKindAstStructConstructorWithParens:
		return false
	case googlesql.ASTNodeKindAstIdentifier:
		val := identValue(a, targetExpr)
		if val == "" {
			return q.opaqueDefault()
		}

		return pathDotStarExposesColumnAST(a, selID, val, name, q)
	case googlesql.ASTNodeKindAstPathExpression:
		parts := a.PathParts(targetExpr)
		if len(parts) != 1 {
			return q.opaqueDefault()
		}

		return pathDotStarExposesColumnAST(a, selID, parts[0], name, q)
	default:
		return q.opaqueDefault()
	}
}

func pathDotStarExposesColumnAST(
	a *sqlir.FlatAST,
	selID uint32,
	rangeVar, name string,
	q *colBindingQuery,
) bool {
	if fromID := a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause); fromID != sqlir.InvalidNode {
		for _, src := range collectFromSources(a, fromID) {
			if src.alias != "" && strings.EqualFold(src.alias, rangeVar) {
				return fromSourceColumnsExposeAST(a, selID, src, name, q)
			}
		}

		return q.opaqueDefault()
	}

	if parent := a.Nodes[selID].Parent; parent != sqlir.InvalidNode && isPipeStageNode(a, parent) {
		return pipeDotStarExposesColumnAST(a, selID, parent, rangeVar, name, q)
	}

	return q.opaqueDefault()
}

func pipeDotStarExposesColumnAST(
	a *sqlir.FlatAST,
	selID, stageID uint32,
	rangeVar, name string,
	q *colBindingQuery,
) bool {
	matched := false
	for _, src := range pipeFromSources(a, stageID) {
		if src.alias == "" || !strings.EqualFold(src.alias, rangeVar) {
			continue
		}

		matched = true
		if src.hasPipeAs {
			if !pipeStageIncomingExposesAST(a, src.pipeAsNode, name, q) {
				return false
			}

			continue
		}

		if !fromSourceColumnsExposeAST(a, selID, src, name, q) {
			return false
		}
	}

	if !matched {
		return q.opaqueDefault()
	}

	return true
}

func fromSourceColumnsExposeAST(
	a *sqlir.FlatAST,
	scopeID uint32,
	src fromSourceInfo,
	name string,
	q *colBindingQuery,
) bool {
	switch src.kind {
	case fromSourceTable:
		baseExposes := q.opaqueDefault()
		if len(src.parts) == 1 {
			if cte, ok := a.Scope().LookupCTE(src.parts[0], scopeID); ok && cte.QueryNode != sqlir.InvalidNode {
				baseExposes = aliasedQueryExposesColumnAST(a, cte, name, q)
			}
		}

		return applyPostfixModifiersExposesColumnAST(a, src.nodeID, baseExposes, name, q)

	case fromSourceSubquery:
		if a.Kind(src.nodeID) == googlesql.ASTNodeKindAstPipePivot ||
			a.Kind(src.nodeID) == googlesql.ASTNodeKindAstPipeUnpivot ||
			a.Kind(src.nodeID) == googlesql.ASTNodeKindAstPipeMatchRecognize {
			prevExposes := pipeStageIncomingExposesAST(a, src.nodeID, name, q)

			return stepPipeExposesColumnAST(a, src.nodeID, prevExposes, name, q)
		}
		qID := a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstQuery)
		baseExposes := queryExposesColumnAST(a, qID, name, q)

		return applyPostfixModifiersExposesColumnAST(a, src.nodeID, baseExposes, name, q)

	case fromSourceUnnest:
		unnestExprID := src.nodeID
		if a.Kind(src.nodeID) != googlesql.ASTNodeKindAstUnnestExpression {
			unnestExprID = a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstUnnestExpression)
		}
		if unnestExprID == sqlir.InvalidNode {
			return false
		}

		return unnestExprFieldsExposeColumnAST(a, unnestExprID, name, q)

	default:
		return applyPostfixModifiersExposesColumnAST(a, src.nodeID, q.opaqueDefault(), name, q)
	}
}

func unnestExprFieldsExposeColumnAST(
	a *sqlir.FlatAST,
	unnestExprID uint32,
	name string,
	q *colBindingQuery,
) bool {
	for c := a.Nodes[unnestExprID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstExpressionWithOptAlias {
			continue
		}
		exprID := a.Nodes[c].FirstChild
		if exprID == sqlir.InvalidNode || a.Kind(exprID) == googlesql.ASTNodeKindAstAlias {
			continue
		}
		if unnestArrayExprCanExposeField(a, exprID, name, q) {
			return true
		}
	}

	return false
}

func selectColExprNode(a *sqlir.FlatAST, colID uint32) uint32 {
	for c := a.Nodes[colID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		ck := a.Kind(c)
		if ck != googlesql.ASTNodeKindAstAlias && ck != googlesql.ASTNodeKindAstGroupingItemOrder {
			return c
		}
	}

	return sqlir.InvalidNode
}

func exprImplicitAliasEquals(a *sqlir.FlatAST, exprID uint32, name string) bool {
	if exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstIdentifier:
		return strings.EqualFold(identValue(a, exprID), name)
	case googlesql.ASTNodeKindAstPathExpression:
		return strings.EqualFold(pathTail(a.PathParts(exprID)), name)
	case googlesql.ASTNodeKindAstDotIdentifier:
		return strings.EqualFold(dotIdentifierFieldName(a, exprID), name)
	default:
		return false
	}
}

func dotIdentifierFieldName(a *sqlir.FlatAST, dotID uint32) string {
	first := a.Nodes[dotID].FirstChild
	if first == sqlir.InvalidNode {
		return ""
	}
	field := a.Nodes[first].NextSibling
	if field == sqlir.InvalidNode || a.Kind(field) != googlesql.ASTNodeKindAstIdentifier {
		return ""
	}

	return identValue(a, field)
}

func unnestExposesColumnAST(a *sqlir.FlatAST, unnestNode uint32, name string, q *colBindingQuery) bool {
	if a == nil || unnestNode == sqlir.InvalidNode || name == "" {
		return false
	}

	if withOffID := a.ChildByKind(unnestNode, googlesql.ASTNodeKindAstWithOffset); withOffID != sqlir.InvalidNode {
		offAlias := extractNodeAlias(a, withOffID)
		if offAlias == "" {
			offAlias = "offset"
		}
		if strings.EqualFold(offAlias, name) {
			return true
		}
	}

	unnestExprID := unnestNode
	if a.Kind(unnestNode) != googlesql.ASTNodeKindAstUnnestExpression {
		unnestExprID = a.ChildByKind(unnestNode, googlesql.ASTNodeKindAstUnnestExpression)
	}
	if unnestExprID == sqlir.InvalidNode {
		return false
	}

	outerAlias := extractNodeAlias(a, unnestNode)

	return unnestExprChildrenExposeColumnAST(a, unnestExprID, outerAlias, name, q)
}

type unnestElemKind uint8

const (
	unnestElemUnknown unnestElemKind = iota
	unnestElemScalar
	unnestElemStruct
)

func unnestExprChildrenExposeColumnAST(
	a *sqlir.FlatAST,
	unnestExprID uint32,
	outerAlias, name string,
	q *colBindingQuery,
) bool {
	var args []uint32
	for c := a.Nodes[unnestExprID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) == googlesql.ASTNodeKindAstExpressionWithOptAlias {
			args = append(args, c)
		}
	}

	isSingleton := len(args) == 1
	for _, c := range args {
		innerAlias := extractNodeAlias(a, c)
		exprID := a.Nodes[c].FirstChild
		if exprID == sqlir.InvalidNode || a.Kind(exprID) == googlesql.ASTNodeKindAstAlias {
			continue
		}

		elemKind := unnestArrayExprIsScalarValue(a, exprID)
		var aliasMatches bool
		switch {
		case isSingleton && outerAlias != "":
			aliasMatches = strings.EqualFold(outerAlias, name)
		case innerAlias != "":
			aliasMatches = strings.EqualFold(innerAlias, name)
		default:
			aliasMatches = exprImplicitAliasEquals(a, exprID, name)
		}

		if aliasMatches && (elemKind == unnestElemScalar || (elemKind == unnestElemUnknown && q.opaqueDefault())) {
			return true
		}

		if unnestArrayExprCanExposeField(a, exprID, name, q) {
			return true
		}
	}

	return false
}

func unnestArrayExprIsScalarValue(a *sqlir.FlatAST, exprID uint32) unnestElemKind {
	if exprID == sqlir.InvalidNode {
		return unnestElemUnknown
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstArrayConstructor:
		if arrType := a.ChildByKind(exprID, googlesql.ASTNodeKindAstArrayType); arrType != sqlir.InvalidNode {
			return arrayTypeElemKind(a, arrType)
		}
		hasElem := false
		allScalar := true
		for el := a.Nodes[exprID].FirstChild; el != sqlir.InvalidNode; el = a.Nodes[el].NextSibling {
			hasElem = true
			k := exprElemKind(a, el)
			if k == unnestElemStruct {
				return unnestElemStruct
			}
			if k != unnestElemScalar {
				allScalar = false
			}
		}
		if hasElem && allScalar {
			return unnestElemScalar
		}

		return unnestElemUnknown

	case googlesql.ASTNodeKindAstCastExpression:
		if arrType := a.ChildByKind(exprID, googlesql.ASTNodeKindAstArrayType); arrType != sqlir.InvalidNode {
			return arrayTypeElemKind(a, arrType)
		}

		return unnestElemUnknown

	case googlesql.ASTNodeKindAstFunctionCall:
		fnName, _ := functionCallNameAndArgs(a, exprID)
		switch fnName {
		case "GENERATE_ARRAY",
			"GENERATE_DATE_ARRAY",
			"GENERATE_TIMESTAMP_ARRAY",
			"SPLIT",
			"REGEXP_EXTRACT_ALL":
			return unnestElemScalar
		default:
			return unnestElemUnknown
		}

	default:
		return unnestElemUnknown
	}
}

func arrayTypeElemKind(a *sqlir.FlatAST, arrTypeID uint32) unnestElemKind {
	elemType := a.Nodes[arrTypeID].FirstChild
	if elemType == sqlir.InvalidNode {
		return unnestElemUnknown
	}

	switch a.Kind(elemType) {
	case googlesql.ASTNodeKindAstStructType:
		return unnestElemStruct
	case googlesql.ASTNodeKindAstSimpleType:
		if isScalarBuiltinSimpleType(a, elemType) {
			return unnestElemScalar
		}

		return unnestElemUnknown
	case googlesql.ASTNodeKindAstArrayType,
		googlesql.ASTNodeKindAstMapType,
		googlesql.ASTNodeKindAstFunctionType,
		googlesql.ASTNodeKindAstRangeType:
		return unnestElemScalar
	default:
		return unnestElemUnknown
	}
}

func exprElemKind(a *sqlir.FlatAST, el uint32) unnestElemKind {
	switch a.Kind(el) {
	case googlesql.ASTNodeKindAstStructConstructorWithKeyword,
		googlesql.ASTNodeKindAstStructConstructorWithParens:
		return unnestElemStruct
	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBignumericLiteral,
		googlesql.ASTNodeKindAstStringLiteral,
		googlesql.ASTNodeKindAstBytesLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNullLiteral,
		googlesql.ASTNodeKindAstDateOrTimeLiteral,
		googlesql.ASTNodeKindAstRangeLiteral:
		return unnestElemScalar
	case googlesql.ASTNodeKindAstUnaryExpression:
		return exprElemKind(a, a.Nodes[el].FirstChild)
	default:
		return unnestElemUnknown
	}
}

func unnestArrayExprCanExposeField(a *sqlir.FlatAST, exprID uint32, name string, q *colBindingQuery) bool {
	if exprID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstArrayConstructor:
		arrType := a.ChildByKind(exprID, googlesql.ASTNodeKindAstArrayType)
		if arrType != sqlir.InvalidNode {
			return arrayTypeCanExposeField(a, arrType, name, q)
		}
		for el := a.Nodes[exprID].FirstChild; el != sqlir.InvalidNode; el = a.Nodes[el].NextSibling {
			if el != arrType && exprCanExposeStructField(a, el, name, q) {
				return true
			}
		}

		return false

	case googlesql.ASTNodeKindAstCastExpression:
		if arrType := a.ChildByKind(exprID, googlesql.ASTNodeKindAstArrayType); arrType != sqlir.InvalidNode {
			return arrayTypeCanExposeField(a, arrType, name, q)
		}

		return q.opaqueDefault()

	case googlesql.ASTNodeKindAstFunctionCall:
		fnName, _ := functionCallNameAndArgs(a, exprID)
		switch fnName {
		case "GENERATE_ARRAY",
			"GENERATE_DATE_ARRAY",
			"GENERATE_TIMESTAMP_ARRAY",
			"SPLIT",
			"REGEXP_EXTRACT_ALL":
			return false
		default:
			return q.opaqueDefault()
		}

	default:
		return q.opaqueDefault()
	}
}

func arrayTypeCanExposeField(a *sqlir.FlatAST, arrTypeID uint32, name string, q *colBindingQuery) bool {
	elemType := a.Nodes[arrTypeID].FirstChild
	if elemType == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(elemType) {
	case googlesql.ASTNodeKindAstStructType:
		return structTypeHasField(a, elemType, name)
	case googlesql.ASTNodeKindAstSimpleType,
		googlesql.ASTNodeKindAstArrayType,
		googlesql.ASTNodeKindAstMapType,
		googlesql.ASTNodeKindAstFunctionType,
		googlesql.ASTNodeKindAstRangeType:
		return false
	default:
		return q.opaqueDefault()
	}
}

func exprCanExposeStructField(a *sqlir.FlatAST, el uint32, name string, q *colBindingQuery) bool {
	switch a.Kind(el) {
	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBignumericLiteral,
		googlesql.ASTNodeKindAstStringLiteral,
		googlesql.ASTNodeKindAstBytesLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNullLiteral,
		googlesql.ASTNodeKindAstDateOrTimeLiteral,
		googlesql.ASTNodeKindAstJsonLiteral,
		googlesql.ASTNodeKindAstStructConstructorWithParens:
		return false

	case googlesql.ASTNodeKindAstUnaryExpression:
		return exprCanExposeStructField(a, a.Nodes[el].FirstChild, name, q)

	case googlesql.ASTNodeKindAstStructConstructorWithKeyword:
		return structConstructorHasField(a, el, name)

	default:
		return q.opaqueDefault()
	}
}

func structConstructorHasField(a *sqlir.FlatAST, scID uint32, name string) bool {
	if stID := a.ChildByKind(scID, googlesql.ASTNodeKindAstStructType); stID != sqlir.InvalidNode {
		return structTypeHasField(a, stID, name)
	}

	for arg := a.Nodes[scID].FirstChild; arg != sqlir.InvalidNode; arg = a.Nodes[arg].NextSibling {
		if a.Kind(arg) != googlesql.ASTNodeKindAstStructConstructorArg {
			continue
		}
		if alias := extractNodeAlias(a, arg); alias != "" {
			if strings.EqualFold(alias, name) {
				return true
			}

			continue
		}
		if exprImplicitAliasEquals(a, a.Nodes[arg].FirstChild, name) {
			return true
		}
	}

	return false
}

func structTypeHasField(a *sqlir.FlatAST, stID uint32, name string) bool {
	for f := a.Nodes[stID].FirstChild; f != sqlir.InvalidNode; f = a.Nodes[f].NextSibling {
		if a.Kind(f) != googlesql.ASTNodeKindAstStructField {
			continue
		}
		if idNode := a.ChildByKind(f, googlesql.ASTNodeKindAstIdentifier); idNode != sqlir.InvalidNode {
			if strings.EqualFold(identValue(a, idNode), name) {
				return true
			}
		}
	}

	return false
}

func qualBoundInQuerySubtree(a *sqlir.FlatAST, qID, refNode uint32, qual string) bool {
	return aliasBoundInAncestorChain(a, refNode, qID, refNode, sqlir.InvalidNode, false, qual)
}

func outerScopeHasTableAlias(a *sqlir.FlatAST, qID uint32, qual string) bool {
	if a == nil || qID == sqlir.InvalidNode {
		return false
	}

	return aliasBoundInAncestorChain(a, a.Nodes[qID].Parent, sqlir.InvalidNode, qID, qID, false, qual)
}

func aliasBoundInAncestorChain(
	a *sqlir.FlatAST,
	startNode, stopAnc, effectiveRef, prev uint32,
	skippingTableSubquery bool,
	qual string,
) bool {
	for cur := startNode; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstTableSubquery:
			skippingTableSubquery = true
		case googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstInExpression,
			googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
			if skippingTableSubquery && isExprSubqueryQueryChild(a, cur, prev) {
				skippingTableSubquery = false
				effectiveRef = cur
			}
		default:
			if !skippingTableSubquery && scopeNodeExposesAliasForRef(a, cur, effectiveRef, qual) {
				return true
			}
		}

		if cur == stopAnc {
			break
		}

		prev = cur
	}

	return false
}

func scopeNodeExposesAliasForRef(a *sqlir.FlatAST, cur, effectiveRef uint32, qual string) bool {
	switch a.Kind(cur) {
	case googlesql.ASTNodeKindAstSelect:
		if parent := a.Nodes[cur].Parent; parent != sqlir.InvalidNode && isPipeStageNode(a, parent) {
			return false
		}

		return fromSourcesExposeAliasForRef(a, cur, selectFromSources(a, cur), effectiveRef, qual)

	case googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(cur, googlesql.ASTNodeKindAstFromClause)

		return fromID != sqlir.InvalidNode &&
			fromSourcesExposeAliasForRef(a, cur, collectFromSources(a, fromID), effectiveRef, qual)

	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
		return pipeContainerExposesAliasForRef(a, cur, effectiveRef, qual)

	case googlesql.ASTNodeKindAstForInStatement, googlesql.ASTNodeKindAstGqlFor:
		return forLoopExposesAliasForRef(a, cur, effectiveRef, qual)

	case googlesql.ASTNodeKindAstGraphTableQuery:
		_, ok := collectGraphElementVars(a, cur)[strings.ToLower(qual)]

		return ok

	case googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstUpdateStatement,
		googlesql.ASTNodeKindAstMergeStatement:
		_, ok := a.Scope().LookupTableAlias(qual, cur)

		return ok

	default:
		return false
	}
}

func forLoopExposesAliasForRef(a *sqlir.FlatAST, cur, effectiveRef uint32, qual string) bool {
	if a.Kind(cur) == googlesql.ASTNodeKindAstForInStatement {
		bodyID := a.ChildByKind(cur, googlesql.ASTNodeKindAstStatementList)
		if bodyID == sqlir.InvalidNode || (effectiveRef != bodyID && !a.Contains(bodyID, effectiveRef)) {
			return false
		}

		varID := a.ChildByKind(cur, googlesql.ASTNodeKindAstIdentifier)

		return varID != sqlir.InvalidNode && strings.EqualFold(identValue(a, varID), qual)
	}

	varID := a.Nodes[cur].FirstChild
	if varID == sqlir.InvalidNode {
		return false
	}

	exprID := a.Nodes[varID].NextSibling
	if exprID != sqlir.InvalidNode && (effectiveRef == exprID || a.Contains(exprID, effectiveRef)) {
		return false
	}

	return strings.EqualFold(identValue(a, varID), qual)
}

func fromSourcesExposeAliasForRef(
	a *sqlir.FlatAST,
	scopeID uint32,
	sources []fromSourceInfo,
	effectiveRef uint32,
	qual string,
) bool {
	onJoin := enclosingJoinOfOnClause(a, scopeID, effectiveRef)
	for _, src := range sources {
		if effectiveRef != sqlir.InvalidNode && (src.nodeID == effectiveRef || a.Contains(src.nodeID, effectiveRef)) {
			return false
		}

		if onJoin != sqlir.InvalidNode && !a.Contains(onJoin, src.nodeID) {
			continue
		}

		if fromSourceExposesAlias(a, src, qual) {
			return true
		}
	}

	return false
}

func enclosingJoinOfOnClause(a *sqlir.FlatAST, scopeID, ref uint32) uint32 {
	for cur := ref; cur != sqlir.InvalidNode && cur != scopeID; cur = a.Nodes[cur].Parent {
		ck := a.Kind(cur)
		if ck == googlesql.ASTNodeKindAstOnClause {
			parent := a.Nodes[cur].Parent
			if parent != sqlir.InvalidNode && a.Kind(parent) == googlesql.ASTNodeKindAstJoin {
				return parent
			}

			return sqlir.InvalidNode
		}

		if ck == googlesql.ASTNodeKindAstSelect || ck == googlesql.ASTNodeKindAstFromQuery {
			return sqlir.InvalidNode
		}
	}

	return sqlir.InvalidNode
}

func fromSourceExposesAlias(a *sqlir.FlatAST, src fromSourceInfo, qual string) bool {
	if postAlias, hasModifier := postfixSchemaModifierAlias(a, src.nodeID); hasModifier {
		return postAlias != "" && strings.EqualFold(postAlias, qual)
	}

	if src.alias != "" && strings.EqualFold(src.alias, qual) {
		return true
	}

	switch src.kind {
	case fromSourceSubquery:
		if src.alias != "" {
			return false
		}

		return queryExposesAliasAST(a, a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstQuery), qual)

	case fromSourceUnnest:
		return unnestSourceExposesAlias(a, src.nodeID, qual)

	default:
		return false
	}
}

func postfixSchemaModifierAlias(a *sqlir.FlatAST, nodeID uint32) (string, bool) {
	for c := a.Nodes[nodeID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstPivotClause,
			googlesql.ASTNodeKindAstUnpivotClause,
			googlesql.ASTNodeKindAstMatchRecognizeClause:
			return extractNodeAlias(a, c), true
		default:
		}
	}

	return "", false
}

func unnestSourceExposesAlias(a *sqlir.FlatAST, unnestNode uint32, qual string) bool {
	if withOffID := a.ChildByKind(unnestNode, googlesql.ASTNodeKindAstWithOffset); withOffID != sqlir.InvalidNode {
		offAlias := extractNodeAlias(a, withOffID)
		if offAlias == "" {
			offAlias = "offset"
		}

		if strings.EqualFold(offAlias, qual) {
			return true
		}
	}

	unnestExprID := unnestNode
	if a.Kind(unnestNode) != googlesql.ASTNodeKindAstUnnestExpression {
		unnestExprID = a.ChildByKind(unnestNode, googlesql.ASTNodeKindAstUnnestExpression)
	}

	if unnestExprID == sqlir.InvalidNode {
		return false
	}

	hasOuterAlias := a.ChildByKind(unnestNode, googlesql.ASTNodeKindAstAlias) != sqlir.InvalidNode
	for c := a.Nodes[unnestExprID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstExpressionWithOptAlias {
			continue
		}

		if innerAlias := extractNodeAlias(a, c); innerAlias != "" {
			if strings.EqualFold(innerAlias, qual) {
				return true
			}

			continue
		}

		if !hasOuterAlias && exprImplicitAliasEquals(a, a.Nodes[c].FirstChild, qual) {
			return true
		}
	}

	return false
}

func queryExposesAliasAST(a *sqlir.FlatAST, qID uint32, qual string) bool {
	if a == nil || qID == sqlir.InvalidNode || qual == "" {
		return false
	}

	exposes := false
	for c := a.Nodes[qID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		exposes = stepPipeExposesAliasAST(a, c, exposes, qual)
	}

	return exposes
}

func pipeContainerExposesAliasForRef(a *sqlir.FlatAST, containerID, effectiveRef uint32, qual string) bool {
	exposes := false
	if a.Kind(containerID) == googlesql.ASTNodeKindAstSubpipeline {
		exposes = subpipelineInitialExposesAliasAST(a, containerID, qual)
	}

	prevQueryExpr := sqlir.InvalidNode
	for c := a.Nodes[containerID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if c == effectiveRef || a.Contains(c, effectiveRef) {
			return refInContainerChildAliasExposed(a, c, prevQueryExpr, effectiveRef, exposes, qual)
		}

		if isQueryExprKind(a.Kind(c)) {
			prevQueryExpr = c
		}

		exposes = stepPipeExposesAliasAST(a, c, exposes, qual)
	}

	return false
}

func refInContainerChildAliasExposed(
	a *sqlir.FlatAST,
	childID, prevQueryExpr, effectiveRef uint32,
	incomingExposes bool,
	qual string,
) bool {
	switch a.Kind(childID) {
	case googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(childID, googlesql.ASTNodeKindAstFromClause)

		return fromID != sqlir.InvalidNode &&
			fromSourcesExposeAliasForRef(a, childID, collectFromSources(a, fromID), effectiveRef, qual)

	case googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstTableClause, googlesql.ASTNodeKindAstSubpipeline:
		return false

	case googlesql.ASTNodeKindAstOrderBy:
		if incomingExposes {
			return true
		}

		if prevQueryExpr != sqlir.InvalidNode &&
			a.Kind(prevQueryExpr) == googlesql.ASTNodeKindAstSelect &&
			(a.Nodes[prevQueryExpr].Flags&sqlir.FlagDistinct) == 0 {
			return fromSourcesExposeAliasForRef(a, prevQueryExpr, selectFromSources(a, prevQueryExpr), effectiveRef, qual)
		}

		return false

	case googlesql.ASTNodeKindAstLimitOffset,
		googlesql.ASTNodeKindAstPipeLimitOffset,
		googlesql.ASTNodeKindAstPipeCall,
		googlesql.ASTNodeKindAstPipeFork,
		googlesql.ASTNodeKindAstPipeTee,
		googlesql.ASTNodeKindAstPipeLog,
		googlesql.ASTNodeKindAstPipeSetOperation,
		googlesql.ASTNodeKindAstPipeRecursiveUnion,
		googlesql.ASTNodeKindAstSetOperation,
		googlesql.ASTNodeKindAstAliasedQueryExpression:
		return false

	case googlesql.ASTNodeKindAstPipeIf:
		if pipeIfContainsInBranchSubpipeline(a, childID, effectiveRef) {
			return false
		}

		return incomingExposes

	case googlesql.ASTNodeKindAstPipeJoin:
		if incomingExposes {
			return true
		}

		joinID := a.ChildByKind(childID, googlesql.ASTNodeKindAstJoin)

		return joinID != sqlir.InvalidNode &&
			fromSourcesExposeAliasForRef(a, childID, collectFromSources(a, joinID), effectiveRef, qual)

	default:
		return incomingExposes
	}
}

func subpipelineInitialExposesAliasAST(a *sqlir.FlatAST, subID uint32, qual string) bool {
	cp := a.Nodes[subID].Parent
	if cp == sqlir.InvalidNode {
		return false
	}

	var targetStage uint32
	switch a.Kind(cp) {
	case googlesql.ASTNodeKindAstPipeFork,
		googlesql.ASTNodeKindAstPipeTee,
		googlesql.ASTNodeKindAstPipeIf,
		googlesql.ASTNodeKindAstPipeLog:
		targetStage = cp
	case googlesql.ASTNodeKindAstPipeRecursiveUnion:
		if alias := extractNodeAlias(a, cp); alias != "" {
			return strings.EqualFold(alias, qual)
		}

		targetStage = cp
	case googlesql.ASTNodeKindAstPipeIfCase:
		targetStage = a.Nodes[cp].Parent
	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
		targetStage = subID
	default:
		return false
	}

	return pipeStageIncomingExposesAliasAST(a, targetStage, qual)
}

func pipeStageIncomingExposesAliasAST(a *sqlir.FlatAST, stageID uint32, qual string) bool {
	if stageID == sqlir.InvalidNode {
		return false
	}

	container := a.Nodes[stageID].Parent
	if container == sqlir.InvalidNode {
		return false
	}

	exposes := false
	if a.Kind(container) == googlesql.ASTNodeKindAstSubpipeline {
		exposes = subpipelineInitialExposesAliasAST(a, container, qual)
	}

	for c := a.Nodes[container].FirstChild; c != sqlir.InvalidNode && c != stageID; c = a.Nodes[c].NextSibling {
		exposes = stepPipeExposesAliasAST(a, c, exposes, qual)
	}

	return exposes
}

func stepPipeExposesAliasAST(a *sqlir.FlatAST, c uint32, prevExposes bool, qual string) bool {
	ck := a.Kind(c)
	switch {
	case ck == googlesql.ASTNodeKindAstFromQuery:
		fromID := a.ChildByKind(c, googlesql.ASTNodeKindAstFromClause)

		return fromID != sqlir.InvalidNode &&
			fromSourcesExposeAliasForRef(a, c, collectFromSources(a, fromID), sqlir.InvalidNode, qual)

	case ck == googlesql.ASTNodeKindAstQuery:
		return queryExposesAliasAST(a, c, qual)

	case ck == googlesql.ASTNodeKindAstAliasedQueryExpression:
		return queryExposesAliasAST(a, a.ChildByKind(c, googlesql.ASTNodeKindAstQuery), qual)

	case ck == googlesql.ASTNodeKindAstSubpipeline:
		exposes := prevExposes
		for sc := a.Nodes[c].FirstChild; sc != sqlir.InvalidNode; sc = a.Nodes[sc].NextSibling {
			exposes = stepPipeExposesAliasAST(a, sc, exposes, qual)
		}

		return exposes

	case ck == googlesql.ASTNodeKindAstPipeJoin:
		if prevExposes {
			return true
		}

		joinID := a.ChildByKind(c, googlesql.ASTNodeKindAstJoin)

		return joinID != sqlir.InvalidNode &&
			fromSourcesExposeAliasForRef(a, c, collectFromSources(a, joinID), sqlir.InvalidNode, qual)

	case ck == googlesql.ASTNodeKindAstPipeAs:
		return strings.EqualFold(extractNodeAlias(a, c), qual)

	case ck == googlesql.ASTNodeKindAstPipeDrop:
		return prevExposes && !pipeDropDropsColumnAST(a, c, qual)

	case ck == googlesql.ASTNodeKindAstPipeSet:
		return prevExposes && !pipeSetSetsColumnAST(a, c, qual)

	case ck == googlesql.ASTNodeKindAstPipeIf:
		return stepPipeIfExposesAliasAST(a, c, prevExposes, qual)

	case pipeStageResetsAliasScope(ck):
		return pipeStageOutputAliasMatches(a, c, qual)

	default:
		return prevExposes
	}
}

func stepPipeIfExposesAliasAST(a *sqlir.FlatAST, pipeIfID uint32, prevExposes bool, qual string) bool {
	hasBranch := false
	hasElse := false

	for ch := a.Nodes[pipeIfID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstPipeIfCase:
			subID := a.ChildByKind(ch, googlesql.ASTNodeKindAstSubpipeline)
			if subID == sqlir.InvalidNode {
				continue
			}

			hasBranch = true
			if !stepPipeExposesAliasAST(a, subID, prevExposes, qual) {
				return false
			}
		case googlesql.ASTNodeKindAstSubpipeline:
			hasElse = true
			hasBranch = true
			if !stepPipeExposesAliasAST(a, ch, prevExposes, qual) {
				return false
			}
		default:
		}
	}

	if !hasBranch {
		return prevExposes
	}

	if !hasElse && !prevExposes {
		return false
	}

	return true
}

func pipeStageResetsAliasScope(ck googlesql.ASTNodeKind) bool {
	switch ck {
	case googlesql.ASTNodeKindAstSelect,
		googlesql.ASTNodeKindAstTableClause,
		googlesql.ASTNodeKindAstSetOperation,
		googlesql.ASTNodeKindAstPipeSelect,
		googlesql.ASTNodeKindAstPipeAggregate,
		googlesql.ASTNodeKindAstPipeSetOperation,
		googlesql.ASTNodeKindAstPipeRecursiveUnion,
		googlesql.ASTNodeKindAstPipeCall,
		googlesql.ASTNodeKindAstPipePivot,
		googlesql.ASTNodeKindAstPipeUnpivot,
		googlesql.ASTNodeKindAstPipeMatchRecognize:
		return true
	default:
		return false
	}
}

func pipeStageOutputAliasMatches(a *sqlir.FlatAST, stageID uint32, qual string) bool {
	var target uint32
	switch a.Kind(stageID) {
	case googlesql.ASTNodeKindAstPipeRecursiveUnion:
		target = stageID
	case googlesql.ASTNodeKindAstPipeCall:
		target = a.ChildByKind(stageID, googlesql.ASTNodeKindAstTvf)
	case googlesql.ASTNodeKindAstPipePivot:
		target = a.ChildByKind(stageID, googlesql.ASTNodeKindAstPivotClause)
	case googlesql.ASTNodeKindAstPipeUnpivot:
		target = a.ChildByKind(stageID, googlesql.ASTNodeKindAstUnpivotClause)
	case googlesql.ASTNodeKindAstPipeMatchRecognize:
		target = a.ChildByKind(stageID, googlesql.ASTNodeKindAstMatchRecognizeClause)
	default:
		return false
	}

	return target != sqlir.InvalidNode && strings.EqualFold(extractNodeAlias(a, target), qual)
}

func resolveDeleteLineOrSpan(sql string, span syntax.ByteSpan) syntax.ByteSpan {
	start := span.Start
	end := span.End

	// Consume preceding horizontal spaces/tabs up to line start.
	lineStart := start
	for lineStart > 0 && (sql[lineStart-1] == ' ' || sql[lineStart-1] == '\t') {
		lineStart--
	}

	if lineStart > 0 && sql[lineStart-1] == '\n' {
		// Check if nothing non-whitespace follows on this line up to '\n'.
		after := end
		for after < len(sql) && (sql[after] == ' ' || sql[after] == '\t') {
			after++
		}

		if after == len(sql) || sql[after] == '\n' || sql[after] == '\r' || sql[after] == ';' {
			delStart := lineStart - 1
			if delStart > 0 && sql[delStart-1] == '\r' {
				delStart--
			}

			return syntax.ByteSpan{Start: delStart, End: after}
		}
	}

	if lineStart < start {
		return syntax.ByteSpan{Start: lineStart, End: end}
	}

	return syntax.ByteSpan{Start: start, End: end}
}

func lineIndentAt(sql string, offset int) string {
	if offset < 0 || offset > len(sql) {
		return ""
	}

	ls := offset
	for ls > 0 && sql[ls-1] != '\n' {
		ls--
	}

	indEnd := ls
	for indEnd < offset && (sql[indEnd] == ' ' || sql[indEnd] == '\t') {
		indEnd++
	}

	return sql[ls:indEnd]
}

func firstNonTriviaTokenAfter(tokens []syntax.Token, sql string, offset int, want string) (syntax.Token, bool) {
	_, idx, _ := syntax.TokenAt(tokens, offset)
	for i := idx; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Start < offset || tok.Mode != syntax.ModeSQL || tok.IsTrivia() {
			continue
		}

		return tok, tok.Text(sql) == want
	}

	return syntax.Token{}, false
}
