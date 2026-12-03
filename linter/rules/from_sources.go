package rules

import (
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
)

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

// subpipelineParentTargetStage resolves the enclosing stage whose incoming
// table feeds subID, or sqlir.InvalidNode if subID is not fed by an enclosing
// pipe stage.
func subpipelineParentTargetStage(a *sqlir.FlatAST, subID uint32) uint32 {
	cp := a.Nodes[subID].Parent
	if cp == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	switch a.Kind(cp) {
	case googlesql.ASTNodeKindAstPipeFork,
		googlesql.ASTNodeKindAstPipeTee,
		googlesql.ASTNodeKindAstPipeIf,
		googlesql.ASTNodeKindAstPipeLog,
		googlesql.ASTNodeKindAstPipeRecursiveUnion:
		return cp
	case googlesql.ASTNodeKindAstPipeIfCase:
		return a.Nodes[cp].Parent
	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSubpipeline:
		return subID
	default:
		return sqlir.InvalidNode
	}
}

func subpipelineInitialSources(a *sqlir.FlatAST, subID uint32) []fromSourceInfo {
	targetStage := subpipelineParentTargetStage(a, subID)
	if targetStage == sqlir.InvalidNode {
		return nil
	}

	sources := pipeFromSources(a, targetStage)
	if cp := a.Nodes[subID].Parent; cp != sqlir.InvalidNode && a.Kind(cp) == googlesql.ASTNodeKindAstPipeRecursiveUnion {
		if alias := extractNodeAlias(a, cp); alias != "" {
			return aliasPipeSources(sources, cp, alias)
		}
	}

	return sources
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
